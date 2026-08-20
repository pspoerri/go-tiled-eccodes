package decode

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"testing"
)

// jpeg2000_vectors_test.go carries the libopenjp2 oracle into builds that do
// not have libopenjp2. testdata/j2k_vectors.json holds, for every corpus case,
// the codestream and the digest of the samples the *C* decoder produced from
// it; this file replays them through the pure-Go decoder and demands a match.
//
// It is what keeps the port honest in ordinary CI, on machines with no C
// toolchain, and in the CGO_ENABLED=0 build. Regenerate the file with:
//
//	go test -tags libopenjp2 ./decode/ -run TestGenerateJPEG2000Vectors
//
// The digests are never regenerated from the pure-Go decoder: doing so would
// turn this into a test of self-consistency, which proves nothing.

const j2kVectorsPath = "testdata/j2k_vectors.json"

type j2kVector struct {
	Name          string `json:"name"`
	W             int    `json:"w"`
	H             int    `json:"h"`
	Prec          int    `json:"prec"`
	Sgnd          bool   `json:"sgnd"`
	Lossy         bool   `json:"lossy"`
	FloatPath     bool   `json:"floatPath"`      // irreversible 9/7: compared with tolerance
	StreamGzB64   string `json:"streamGzBase64"` // the J2K codestream, gzipped
	StreamSHA256  string `json:"streamSha256"`   // digest of the raw codestream
	SamplesSHA256 string `json:"samplesSha256"`  // digest of libopenjp2's output
	// SamplesGzB64 carries libopenjp2's actual samples, and is set only for
	// FloatPath cases: their contract is a tolerance rather than equality, and
	// a digest cannot express one.
	SamplesGzB64 string `json:"samplesGzBase64,omitempty"`
	NumSamples   int    `json:"numSamples"`
}

// j2kFixtureVector is the digest for the one codestream written by a real
// producer, which lives in the repository as a GRIB file rather than inline.
type j2kFixtureVector struct {
	File          string `json:"file"`
	NumPoints     int    `json:"numPoints"`
	StreamSHA256  string `json:"streamSha256"`
	SamplesSHA256 string `json:"samplesSha256"`
}

type j2kVectorFile struct {
	Comment       string           `json:"comment"`
	OracleVersion string           `json:"oracleVersion"`
	Vectors       []j2kVector      `json:"vectors"`
	Fixture       j2kFixtureVector `json:"fixture"`
}

func loadJ2KVectors(t testing.TB) j2kVectorFile {
	t.Helper()
	raw, err := os.ReadFile(j2kVectorsPath)
	if err != nil {
		t.Fatalf("read frozen vectors: %v\n"+
			"regenerate with: go test -tags libopenjp2 ./decode/ -run TestGenerateJPEG2000Vectors", err)
	}
	var vf j2kVectorFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatalf("parse frozen vectors: %v", err)
	}
	if len(vf.Vectors) == 0 {
		t.Fatal("frozen vectors file has no vectors")
	}
	return vf
}

func (v j2kVector) codestream(t testing.TB) []byte {
	t.Helper()
	gz, err := base64.StdEncoding.DecodeString(v.StreamGzB64)
	if err != nil {
		t.Fatalf("%s: base64: %v", v.Name, err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("%s: gzip: %v", v.Name, err)
	}
	defer zr.Close()
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("%s: gunzip: %v", v.Name, err)
	}
	if got := hex.EncodeToString(sha256OfBytes(raw)); got != v.StreamSHA256 {
		t.Fatalf("%s: stored codestream digest mismatch: %s != %s", v.Name, got, v.StreamSHA256)
	}
	return raw
}

// TestJPEG2000FrozenVectors is the oracle gate for builds without libopenjp2:
// decode each frozen codestream and compare against the digest of what the C
// library produced from those same bytes.
func TestJPEG2000FrozenVectors(t *testing.T) {
	vf := loadJ2KVectors(t)
	for _, v := range vf.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			stream := v.codestream(t)
			got, err := jpeg2000Decode(stream, v.NumSamples)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(got) != v.NumSamples {
				t.Fatalf("got %d samples, want %d", len(got), v.NumSamples)
			}
			if v.FloatPath {
				// Irreversible 9/7: compare against the oracle's recorded
				// samples within the floating-point tolerance, since a digest
				// would demand an equality the standard does not guarantee.
				if v.SamplesGzB64 == "" {
					t.Fatalf("float-path vector has no recorded samples (regenerate them)")
				}
				compareSamples(t, v.Name, got, v.oracleSamples(t), true)
				return
			}
			if d := hex.EncodeToString(sha256OfSamples(got)); d != v.SamplesSHA256 {
				t.Fatalf("sample digest %s does not match libopenjp2's %s", d, v.SamplesSHA256)
			}
		})
	}
	t.Logf("replayed %d codestreams against frozen libopenjp2 %s digests",
		len(vf.Vectors), vf.OracleVersion)
}

// TestJPEG2000FrozenFixture is the same gate for the real ICON-D2 codestream.
func TestJPEG2000FrozenFixture(t *testing.T) {
	vf := loadJ2KVectors(t)
	stream, numPoints := iconJ2KFixture(t)
	if numPoints != vf.Fixture.NumPoints {
		t.Fatalf("fixture numPoints = %d, frozen %d", numPoints, vf.Fixture.NumPoints)
	}
	if d := hex.EncodeToString(sha256OfBytes(stream)); d != vf.Fixture.StreamSHA256 {
		t.Fatalf("fixture codestream changed: %s != %s", d, vf.Fixture.StreamSHA256)
	}
	got, err := jpeg2000Decode(stream, numPoints)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d := hex.EncodeToString(sha256OfSamples(got)); d != vf.Fixture.SamplesSHA256 {
		t.Fatalf("sample digest %s does not match libopenjp2's %s", d, vf.Fixture.SamplesSHA256)
	}
}

// TestJPEG2000CorpusIsReproducible checks that regenerating the corpus from
// source still yields the codestreams the frozen vectors were taken from. It
// separates the two ways the frozen test can fail: a decoder regression (that
// test fails, this one passes) from corpus drift after a generator or encoder
// change (both fail, and the vectors need regenerating against the C library).
func TestJPEG2000CorpusIsReproducible(t *testing.T) {
	vf := loadJ2KVectors(t)
	frozen := make(map[string]j2kVector, len(vf.Vectors))
	for _, v := range vf.Vectors {
		frozen[v.Name] = v
	}
	corpus := buildJ2KCorpus(t)
	if len(corpus) != len(vf.Vectors) {
		t.Errorf("corpus has %d cases, frozen vectors %d", len(corpus), len(vf.Vectors))
	}
	for _, c := range corpus {
		v, ok := frozen[c.name]
		if !ok {
			t.Errorf("%s: no frozen vector (regenerate them)", c.name)
			continue
		}
		if d := hex.EncodeToString(sha256OfBytes(c.stream)); d != v.StreamSHA256 {
			t.Errorf("%s: regenerated codestream differs from the frozen one (%s != %s)",
				c.name, d, v.StreamSHA256)
		}
	}
}

// TestJPEG2000LosslessRoundTrip decodes every lossless corpus case and requires
// the samples that went in to come back out. The frozen digests prove the port
// agrees with libopenjp2; this proves that what they agree on is the original
// data, which no comparison between two decoders can establish on its own.
func TestJPEG2000LosslessRoundTrip(t *testing.T) {
	for _, c := range buildJ2KCorpus(t) {
		if c.lossy {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			got, err := jpeg2000Decode(c.stream, c.numPoints())
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			for i := range got {
				if got[i] != c.samples[i] {
					t.Fatalf("sample %d = %d, encoded %d", i, got[i], c.samples[i])
				}
			}
		})
	}
}

// TestJPEG2000RejectsShortStream covers the wrapper's own guard: a codestream
// that decodes fewer samples than the GRIB message declares must be an error,
// never a short or zero-padded field.
func TestJPEG2000RejectsShortStream(t *testing.T) {
	corpus := buildJ2KCorpus(t)
	c := corpus[0]
	n := c.numPoints()
	if _, err := jpeg2000Decode(c.stream, n+1); err == nil {
		t.Fatalf("decoding %d samples from a %d-sample codestream succeeded, want an error", n+1, n)
	}
	if _, err := jpeg2000Decode(nil, n); err == nil {
		t.Fatal("empty input accepted, want an error")
	}
	got, err := jpeg2000Decode(c.stream, n-1)
	if err != nil {
		t.Fatalf("requesting fewer samples than encoded: %v", err)
	}
	if len(got) != n-1 {
		t.Fatalf("got %d samples, want %d", len(got), n-1)
	}
}

// TestJPEG2000FailsClosedOnTruncation pins the fail-closed contract in builds
// without the C library. libopenjp2 rejects truncated codestreams by default
// and the pure-Go decoder is configured to match (WithStrictMode(true)); if that
// setting were ever dropped, a truncated Section 7 would decode to a
// partially-reconstructed field that looks like real data. The oracle tests
// verify this parity against C directly, but they only run under
// -tags libopenjp2 — this keeps the property gated everywhere.
func TestJPEG2000FailsClosedOnTruncation(t *testing.T) {
	stream, numPoints := iconJ2KFixture(t)
	for _, frac := range []float64{0.999, 0.9, 0.5, 0.25, 0.01} {
		cut := stream[:int(float64(len(stream))*frac)]
		out, err := jpeg2000Decode(cut, numPoints)
		if err == nil {
			t.Errorf("truncated to %.3f: decoded %d samples, want an error", frac, len(out))
		}
	}
	// The intact stream must still decode, or the check above would pass for
	// the wrong reason.
	if _, err := jpeg2000Decode(stream, numPoints); err != nil {
		t.Fatalf("intact stream: %v", err)
	}
}

// FuzzJPEG2000 runs without the C library: it asserts the properties the
// decoder must hold for any input at all — no panic, and no successful decode
// that returns fewer samples than promised. A panic here would be a denial of
// service for any caller decoding untrusted GRIB.
//
//	go test ./decode/ -run xxx -fuzz FuzzJPEG2000
func FuzzJPEG2000(f *testing.F) {
	for _, c := range buildJ2KCorpus(f) {
		f.Add(c.stream, c.numPoints())
	}
	if stream, n := iconJ2KFixtureF(f); stream != nil {
		f.Add(stream, n)
	}
	f.Fuzz(func(t *testing.T, input []byte, numPoints int) {
		if numPoints < 0 || numPoints > 1<<20 || len(input) > 1<<20 {
			t.Skip()
		}
		out, err := jpeg2000Decode(input, numPoints)
		if err != nil {
			if out != nil {
				t.Fatalf("error return also produced %d samples", len(out))
			}
			return
		}
		if len(out) != numPoints {
			t.Fatalf("success returned %d samples, want exactly %d", len(out), numPoints)
		}
	})
}

func sha256OfSamples(s []int32) []byte {
	h := sha256.New()
	var b [4]byte
	for _, v := range s {
		binary.LittleEndian.PutUint32(b[:], uint32(v))
		h.Write(b[:])
	}
	return h.Sum(nil)
}

func sha256OfBytes(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// gzipInt32s encodes samples as little-endian int32 and gzips them, for the
// float-path vectors that are compared by value rather than by digest.
func gzipInt32s(t testing.TB, s []int32) string {
	t.Helper()
	var raw bytes.Buffer
	var b [4]byte
	for _, v := range s {
		binary.LittleEndian.PutUint32(b[:], uint32(v))
		raw.Write(b[:])
	}
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	if _, err := zw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(gz.Bytes())
}

// oracleSamples decodes the recorded libopenjp2 samples of a float-path vector.
func (v j2kVector) oracleSamples(t testing.TB) []int32 {
	t.Helper()
	gz, err := base64.StdEncoding.DecodeString(v.SamplesGzB64)
	if err != nil {
		t.Fatalf("%s: samples base64: %v", v.Name, err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("%s: samples gzip: %v", v.Name, err)
	}
	defer zr.Close()
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("%s: samples gunzip: %v", v.Name, err)
	}
	if len(raw)%4 != 0 {
		t.Fatalf("%s: recorded samples are %d bytes, not a multiple of 4", v.Name, len(raw))
	}
	out := make([]int32, len(raw)/4)
	for i := range out {
		out[i] = int32(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return out
}
