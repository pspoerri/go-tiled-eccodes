//go:build libopenjp2

// jpeg2000_oracle_test.go is the differential gate between the pure-Go
// JPEG-2000 decoder and the C libopenjp2 it replaced. It builds only with
// -tags libopenjp2 (which also needs CGo and the system library), mirroring the
// -tags libaec oracle that gates the CCSDS port:
//
//	go test -tags libopenjp2 ./decode/
//
// The contract being enforced is equality of behaviour, not merely of happy
// paths: for every input the two decoders must either both succeed and produce
// identical samples, or both fail. A pure-Go decoder that accepted a
// codestream the C one rejects would be a correctness and security regression,
// since it would turn malformed Section 7 bytes into plausible-looking
// physical values.
//
// TestGenerateJPEG2000Vectors regenerates the frozen digests that carry this
// gate into builds without the C library.
package decode

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// decodeBoth runs one codestream through both decoders and reports what each
// did. numPoints is what a GRIB message would request.
func decodeBoth(input []byte, numPoints int) (goOut, cOut []int32, goErr, cErr error) {
	goOut, goErr = jpeg2000Decode(input, numPoints)
	cOut, cErr = libopenjp2Decode(input, numPoints)
	return
}

// requireSameOutcome asserts full behavioural parity for one input: the two
// decoders must agree on acceptance, and on samples to the precision the
// codestream's wavelet guarantees (see compareSamples).
func requireSameOutcome(t *testing.T, what string, input []byte, numPoints int) {
	t.Helper()
	goOut, cOut, goErr, cErr := decodeBoth(input, numPoints)

	if (goErr == nil) != (cErr == nil) {
		t.Fatalf("%s: acceptance mismatch: pure-Go err=%v, libopenjp2 err=%v", what, goErr, cErr)
	}
	if goErr != nil {
		return // both rejected; the messages need not match, only the verdict
	}
	compareSamples(t, what, goOut, cOut, j2kUsesFloatPath(input))
}

// TestJPEG2000OracleCorpus is the primary gate: every corpus case, decoded by
// both, bit for bit.
func TestJPEG2000OracleCorpus(t *testing.T) {
	corpus := buildJ2KCorpus(t)
	if len(corpus) == 0 {
		t.Fatal("empty corpus")
	}
	for _, c := range corpus {
		t.Run(c.name, func(t *testing.T) {
			requireSameOutcome(t, c.name, c.stream, c.numPoints())

			// Lossless cases must additionally round-trip to the samples that
			// were encoded. Without this, both decoders agreeing on the same
			// wrong answer would pass unnoticed.
			if !c.lossy {
				got, err := jpeg2000Decode(c.stream, c.numPoints())
				if err != nil {
					t.Fatalf("decode: %v", err)
				}
				for i := range got {
					if got[i] != c.samples[i] {
						t.Fatalf("lossless round-trip: sample %d = %d, encoded %d",
							i, got[i], c.samples[i])
					}
				}
			}
		})
	}
	t.Logf("verified %d codestreams against libopenjp2", len(corpus))
}

// TestJPEG2000OracleICONFixture runs the one codestream in this repository that
// a real producer wrote: the 754,862-sample ICON-D2 2 m temperature field, as
// emitted by ecCodes' grid_jpeg packing through OpenJPEG 2.5. Generated corpora
// cannot substitute for it — it is the only input here whose bytes no part of
// the Go stack produced.
func TestJPEG2000OracleICONFixture(t *testing.T) {
	stream, numPoints := iconJ2KFixture(t)
	requireSameOutcome(t, "icon-d2_t_2m_jpeg", stream, numPoints)

	// Truncation must fail closed in both. libopenjp2 rejects truncated
	// codestreams by default and the pure-Go decoder is configured to match;
	// a half-decoded temperature field is indistinguishable from a real one.
	for _, frac := range []float64{0.999, 0.9, 0.5, 0.25, 0.01} {
		cut := stream[:int(float64(len(stream))*frac)]
		goOut, _, goErr, cErr := decodeBoth(cut, numPoints)
		if goErr == nil {
			t.Errorf("truncated to %.3f: pure-Go accepted (%d samples), want rejection",
				frac, len(goOut))
		}
		if cErr == nil {
			t.Errorf("truncated to %.3f: libopenjp2 accepted, oracle assumption broken", frac)
		}
	}
}

// TestJPEG2000OracleMutations is the adversarial half of the gate. It corrupts
// a real codestream in ways a damaged transfer or a hostile producer would, and
// requires the two decoders to reach the same verdict on every one. This is
// where an implementation difference is most likely to surface: parsers
// disagree at the edges long before they disagree on valid input.
func TestJPEG2000OracleMutations(t *testing.T) {
	stream, numPoints := iconJ2KFixture(t)

	// Keep the mutation budget modest but the positions spread across the
	// whole stream: markers live in the first few hundred bytes, packet
	// headers and code-block data across the rest.
	rng := splitmix64(0xC0FFEE)
	// Each mutation costs two full decodes of a 1.2 MB codestream, so the
	// budget is trimmed under -short. The seed is fixed either way: a failure
	// must be reproducible by rerunning, not just observable once.
	mutations := 400
	if testing.Short() {
		mutations = 60
	}
	agreed, bothOK, bothFail := 0, 0, 0

	for i := 0; i < mutations; i++ {
		mutated := append([]byte(nil), stream...)
		switch i % 4 {
		case 0: // single-byte flip anywhere
			pos := int(rng.next() % uint64(len(mutated)))
			mutated[pos] ^= byte(1 << (rng.next() % 8))
		case 1: // corrupt the header region, where the markers are
			pos := int(rng.next() % 200)
			mutated[pos] = byte(rng.next())
		case 2: // splice out a run of bytes
			pos := int(rng.next() % uint64(len(mutated)-64))
			n := 1 + int(rng.next()%63)
			mutated = append(mutated[:pos], mutated[pos+n:]...)
		case 3: // truncate at an arbitrary point
			mutated = mutated[:1+int(rng.next()%uint64(len(mutated)-1))]
		}

		goOut, cOut, goErr, cErr := decodeBoth(mutated, numPoints)
		if (goErr == nil) != (cErr == nil) {
			t.Fatalf("mutation %d (kind %d): acceptance mismatch: pure-Go err=%v, libopenjp2 err=%v",
				i, i%4, goErr, cErr)
		}
		agreed++
		if goErr != nil {
			bothFail++
			continue
		}
		bothOK++
		// A mutation can flip the COD transform bit, so the wavelet is read
		// back off the mutated bytes rather than assumed from the original.
		compareSamples(t, fmt.Sprintf("mutation %d", i), goOut, cOut, j2kUsesFloatPath(mutated))
	}
	// A run where every mutation was rejected would prove nothing about
	// sample-level agreement, so surface the split rather than hide it.
	t.Logf("%d mutations agreed (%d decoded by both, %d rejected by both)",
		agreed, bothOK, bothFail)
	if bothOK == 0 {
		t.Error("no mutation was accepted by either decoder: the sample-comparison path never ran")
	}
}

// FuzzJPEG2000Oracle is the continuous form of the mutation test: go-fuzz
// drives the corpus and both decoders must keep agreeing.
//
//	go test -tags libopenjp2 ./decode/ -run xxx -fuzz FuzzJPEG2000Oracle
func FuzzJPEG2000Oracle(f *testing.F) {
	for _, c := range buildJ2KCorpus(f) {
		f.Add(c.stream, c.numPoints())
	}
	if stream, n := iconJ2KFixtureF(f); stream != nil {
		f.Add(stream, n)
	}
	f.Fuzz(func(t *testing.T, input []byte, numPoints int) {
		// Bound the work: the fuzzer will otherwise spend its time on
		// codestreams claiming enormous geometries, and both decoders would
		// simply be slow in the same way.
		if numPoints < 0 || numPoints > 1<<20 || len(input) > 1<<20 {
			t.Skip()
		}
		goOut, cOut, goErr, cErr := decodeBoth(input, numPoints)
		if (goErr == nil) != (cErr == nil) {
			t.Fatalf("acceptance mismatch: pure-Go err=%v, libopenjp2 err=%v", goErr, cErr)
		}
		if goErr != nil {
			return
		}
		compareSamples(t, "fuzz", goOut, cOut, j2kUsesFloatPath(input))
	})
}

// TestGenerateJPEG2000Vectors freezes the oracle's verdict on the corpus so
// that builds without libopenjp2 stay gated by the C reference. Run it
// explicitly after changing the corpus:
//
//	J2K_REGEN_VECTORS=1 go test -tags libopenjp2 ./decode/ -run TestGenerateJPEG2000Vectors
//
// The recorded digests are libopenjp2's output, never the pure-Go decoder's —
// recording the port's own output would make the frozen test self-affirming.
//
// It is gated behind an environment variable because it WRITES testdata: left
// to run with the rest of the suite it would rewrite the committed vectors
// with whatever libopenjp2 the current machine happens to have, so the frozen
// test would compare against digests produced moments earlier in the same run
// instead of the reviewed ones, and CI would silently dirty the tree.
func TestGenerateJPEG2000Vectors(t *testing.T) {
	if os.Getenv("J2K_REGEN_VECTORS") == "" {
		t.Skip("set J2K_REGEN_VECTORS=1 to regenerate testdata/j2k_vectors.json")
	}
	corpus := buildJ2KCorpus(t)
	vs := make([]j2kVector, 0, len(corpus))
	for _, c := range corpus {
		samples, err := libopenjp2Decode(c.stream, c.numPoints())
		if err != nil {
			t.Fatalf("%s: oracle decode: %v", c.name, err)
		}
		var gz bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		if _, err := zw.Write(c.stream); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		v := j2kVector{
			Name:          c.name,
			W:             c.w,
			H:             c.h,
			Prec:          c.prec,
			Sgnd:          c.sgnd,
			Lossy:         c.lossy,
			FloatPath:     c.floatPath,
			StreamGzB64:   base64.StdEncoding.EncodeToString(gz.Bytes()),
			StreamSHA256:  hex.EncodeToString(sha256OfBytes(c.stream)),
			SamplesSHA256: hex.EncodeToString(sha256OfSamples(samples)),
			NumSamples:    len(samples),
		}
		if c.floatPath {
			// A digest cannot express a tolerance, and the irreversible path
			// is only guaranteed to a least-significant bit, so these cases
			// carry the oracle's samples themselves to compare against.
			v.SamplesGzB64 = gzipInt32s(t, samples)
		}
		vs = append(vs, v)
	}

	// The ICON-D2 fixture is recorded too, referenced by name rather than
	// inlined: the GRIB file is already in testdata.
	stream, numPoints := iconJ2KFixture(t)
	samples, err := libopenjp2Decode(stream, numPoints)
	if err != nil {
		t.Fatalf("icon fixture: oracle decode: %v", err)
	}
	fx := j2kFixtureVector{
		File:          iconFixtureName,
		NumPoints:     numPoints,
		StreamSHA256:  hex.EncodeToString(sha256OfBytes(stream)),
		SamplesSHA256: hex.EncodeToString(sha256OfSamples(samples)),
	}

	out := j2kVectorFile{
		Comment: "Frozen libopenjp2 (OpenJPEG 2.x) decode results for the JPEG-2000 corpus. " +
			"Regenerate with: go test -tags libopenjp2 ./decode/ -run TestGenerateJPEG2000Vectors",
		OracleVersion: libopenjp2Version(),
		Vectors:       vs,
		Fixture:       fx,
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("testdata", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j2kVectorsPath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d vectors + 1 fixture digest from libopenjp2 %s to %s",
		len(vs), libopenjp2Version(), j2kVectorsPath)
}
