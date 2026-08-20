package decode

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"
)

// jpeg2000_fixture_test.go extracts the raw JPEG-2000 codestream from the
// ICON-D2 GRIB2 fixture so the decode tests can drive the codec directly.
//
// The section walk is written out here rather than reusing the repository's
// indexer because the root package imports this one; a test in package decode
// cannot import it back. The walk is deliberately minimal — it serves one known
// fixture, not arbitrary GRIB.

const iconFixtureName = "icon-d2_t_2m_jpeg.grib2"

// iconJ2KFixture returns the Section 7 codestream of the fixture's single
// JPEG-2000 message and the number of samples it encodes. It fails the test if
// the fixture is missing or is not shaped as expected.
func iconJ2KFixture(t testing.TB) (stream []byte, numPoints int) {
	t.Helper()
	stream, numPoints, err := loadGRIBJ2K("../testdata/" + iconFixtureName)
	if err != nil {
		t.Fatalf("load %s: %v", iconFixtureName, err)
	}
	return stream, numPoints
}

// iconJ2KFixtureF is the fuzz-seed variant: a missing fixture yields no seed
// rather than a failure, since seeding is best-effort.
func iconJ2KFixtureF(f *testing.F) ([]byte, int) {
	f.Helper()
	stream, numPoints, err := loadGRIBJ2K("../testdata/" + iconFixtureName)
	if err != nil {
		return nil, 0
	}
	return stream, numPoints
}

// loadGRIBJ2K walks the sections of a single-message GRIB2 file and returns the
// Section 7 payload together with the sample count Section 5 declares.
//
// The sample count is the number of *encoded* values, which is the count of
// bits set in the Section 6 bitmap when one is present (the ICON-D2 field has
// one: sea points are masked out), not the grid size. Section 5's
// numberOfValues field carries exactly that, so it is read straight off.
func loadGRIBJ2K(path string) (stream []byte, numPoints int, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	if len(data) < 16 || string(data[:4]) != "GRIB" {
		return nil, 0, fmt.Errorf("not a GRIB file")
	}
	if data[7] != 2 {
		return nil, 0, fmt.Errorf("GRIB edition %d, want 2", data[7])
	}

	// Sections 1..7 follow the 16-byte Section 0, each prefixed with a 4-byte
	// length and a 1-byte section number.
	off := 16
	for off+5 <= len(data) {
		if string(data[off:min(off+4, len(data))]) == "7777" {
			break
		}
		secLen := int(binary.BigEndian.Uint32(data[off : off+4]))
		if secLen < 5 || off+secLen > len(data) {
			return nil, 0, fmt.Errorf("bad section length %d at offset %d", secLen, off)
		}
		body := data[off : off+secLen]
		switch body[4] {
		case 5:
			// Section 5: bytes 5-8 numberOfValues, 9-10 template number.
			if secLen < 11 {
				return nil, 0, fmt.Errorf("section 5 too short")
			}
			numPoints = int(binary.BigEndian.Uint32(body[5:9]))
			if tmpl := binary.BigEndian.Uint16(body[9:11]); tmpl != 40 {
				return nil, 0, fmt.Errorf("data template %d, want 40 (JPEG2000)", tmpl)
			}
		case 7:
			stream = body[5:]
		}
		off += secLen
	}
	if stream == nil {
		return nil, 0, fmt.Errorf("no section 7 found")
	}
	if numPoints <= 0 {
		return nil, 0, fmt.Errorf("no usable sample count in section 5")
	}
	return stream, numPoints, nil
}

// TestICONFixtureShape pins what the fixture is, so that a swapped or
// re-encoded testdata file shows up as an explicit failure here rather than as
// a confusing digest mismatch in the frozen-vector test.
func TestICONFixtureShape(t *testing.T) {
	stream, numPoints := iconJ2KFixture(t)
	if numPoints != 754862 {
		t.Errorf("numPoints = %d, want 754862", numPoints)
	}
	if len(stream) != 1257755 {
		t.Errorf("codestream length = %d, want 1257755", len(stream))
	}
	if len(stream) < 2 || stream[0] != 0xff || stream[1] != 0x4f {
		t.Fatalf("payload does not start with the SOC marker")
	}
}

// j2kUsesFloatPath reports whether a codestream's main header selects the
// irreversible 9/7 wavelet, whose inverse transform is floating point.
//
// It walks the main-header markers to the COD segment and reads its transform
// byte (0 = irreversible 9/7, 1 = reversible 5/3). Anything it cannot parse is
// reported as false, i.e. as the reversible path: that is the conservative
// answer, because callers use this to decide whether to demand bit-exact
// agreement with the C oracle, and a wrong "true" would silently relax the
// gate. Fuzzed and mutated inputs land here too, so it must not panic on any
// byte sequence.
//
// COD segment layout, from the marker: marker(2) Lcod(2) Scod(1)
// SGcod{prog(1) layers(2) MCT(1)} SPcod{levels(1) cbw(1) cbh(1) style(1)
// transform(1)} — the transform byte is at offset 13.
func j2kUsesFloatPath(stream []byte) bool {
	const (
		socMarker = 0xFF4F
		codMarker = 0xFF52
		sotMarker = 0xFF90
		sodMarker = 0xFF93
	)
	if len(stream) < 4 || uint16(stream[0])<<8|uint16(stream[1]) != socMarker {
		return false
	}
	for off := 2; off+4 <= len(stream); {
		marker := uint16(stream[off])<<8 | uint16(stream[off+1])
		if marker == sotMarker || marker == sodMarker {
			return false // reached the tile data without finding a COD
		}
		if marker < 0xFF00 {
			return false // not a marker: malformed, treat as reversible
		}
		segLen := int(uint16(stream[off+2])<<8 | uint16(stream[off+3]))
		if segLen < 2 || off+2+segLen > len(stream) {
			return false
		}
		if marker == codMarker {
			if off+13 >= len(stream) || segLen < 12 {
				return false
			}
			return stream[off+13] == 0
		}
		off += 2 + segLen
	}
	return false
}

// compareSamples checks decoded samples against the oracle's, applying the
// right contract for the codestream's wavelet.
//
// Reversible (5/3) codestreams must match bit for bit: the transform is
// integer and exact, so any difference is a defect.
//
// Irreversible (9/7) codestreams are compared within a tolerance. Their inverse
// transform is floating point, and the standard does not define conformance
// there as exact output: ISO/IEC 15444-4 grades the irreversible path by
// maximum-error thresholds, precisely because differently-rounded float
// intermediates are permitted. Exact equality on that path is a property of one
// specific build, not of a correct decoder.
//
// The measurement behind this (gopenjpeg issue #14): the pure-Go decoder is
// bit-identical to libopenjp2 2.5.0 and to a from-source 2.5.4 on linux/amd64,
// while a darwin/arm64 build of 2.5.4 differs from both by exactly one unit on
// roughly 1% of samples. The variation is on the C side — the same frozen
// digests, recorded from libopenjp2 on amd64, are satisfied by the pure-Go
// decoder on arm64 too.
//
// The tolerance is deliberately tight, so a real defect still fails: no sample
// may differ by more than one, and the mean absolute error must stay far below
// a least-significant bit. A decoder that was genuinely wrong would breach one
// or both — rounding noise touches a few samples by one, a bug shifts many or
// shifts them further.
func compareSamples(t testing.TB, what string, got, want []int32, floatPath bool) {
	t.Helper()
	d, err := checkSamples(got, want, floatPath)
	if d.differing > 0 && floatPath {
		t.Logf("%s: irreversible 9/7: %d of %d samples differ from the oracle "+
			"(%.2f%%, max %d, mean abs err %.5f)",
			what, d.differing, len(got), 100*float64(d.differing)/float64(len(got)), d.worst, d.mae)
	}
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// sampleDelta summarises how far a decode is from the oracle's.
type sampleDelta struct {
	differing int
	worst     int32
	worstIdx  int
	mae       float64
}

// Tolerances for the irreversible path.
//
// maxFloatPathAbsDiff is the substantive gate: no sample may be more than one
// unit from the oracle's. A decoder that was actually wrong — a mis-scaled
// dequantization, a wrong lifting step, a broken level shift — moves samples
// by far more than a least-significant bit, so this alone rules out every
// defect that matters for a physical field.
//
// maxFloatPathDiffFraction bounds how many samples may sit at that one-unit
// distance. It exists to catch a *systematic* off-by-one — a wrong rounding
// mode or a missing half-unit, which shows up across most of the image — while
// tolerating the scattered disagreement two float implementations legitimately
// produce on samples that land near a rounding boundary.
//
// The fraction is calibrated from measurement, not taste. On linux/amd64
// against libopenjp2 2.5.0 the two decoders are bit-identical (0%). On
// macOS/arm64 against 2.5.4 the worst corpus case differs on 1.23% of samples,
// all by exactly one. 5% leaves four times that headroom while staying an
// order of magnitude below what a systematic error looks like, which is most
// of the image rather than a hundredth of it.
//
// Note where the divergence is not: the frozen vectors, which pin libopenjp2
// 2.5.0's samples recorded on linux/amd64, are satisfied by the pure-Go
// decoder on darwin/arm64 too. The port agrees with 2.5.0 across
// architectures; it is the newer C library that rounds differently.
const (
	maxFloatPathAbsDiff      = 1
	maxFloatPathDiffFraction = 0.05
)

// checkSamples applies the comparison policy and reports the delta. It returns
// an error rather than failing a test so the policy itself can be tested — see
// TestSampleComparisonPolicy.
func checkSamples(got, want []int32, floatPath bool) (sampleDelta, error) {
	var d sampleDelta
	d.worstIdx = -1
	if len(got) != len(want) {
		return d, fmt.Errorf("length mismatch: got %d samples, oracle %d", len(got), len(want))
	}
	var sumAbs float64
	for i := range got {
		diff := got[i] - want[i]
		if diff == 0 {
			continue
		}
		if diff < 0 {
			diff = -diff
		}
		d.differing++
		sumAbs += float64(diff)
		if diff > d.worst {
			d.worst, d.worstIdx = diff, i
		}
	}
	if len(got) > 0 {
		d.mae = sumAbs / float64(len(got))
	}
	if d.differing == 0 {
		return d, nil
	}
	if !floatPath {
		return d, fmt.Errorf("sample %d: got %d, oracle %d (of %d samples; reversible "+
			"codestream, so this must be bit-exact)",
			d.worstIdx, got[d.worstIdx], want[d.worstIdx], len(got))
	}
	if d.worst > maxFloatPathAbsDiff {
		return d, fmt.Errorf("sample %d differs from the oracle by %d, tolerance is %d",
			d.worstIdx, d.worst, maxFloatPathAbsDiff)
	}
	if frac := float64(d.differing) / float64(len(got)); frac > maxFloatPathDiffFraction {
		return d, fmt.Errorf("%d of %d samples (%.2f%%) differ by one unit, above the %.0f%% "+
			"ceiling — too many for floating-point rounding to explain",
			d.differing, len(got), frac*100, maxFloatPathDiffFraction*100)
	}
	return d, nil
}

// TestSampleComparisonPolicy tests the comparison itself. A tolerance that
// cannot fail is worse than no tolerance, so this pins both directions: what
// the irreversible path is allowed to shrug off, and what it must still catch.
func TestSampleComparisonPolicy(t *testing.T) {
	base := make([]int32, 16384)
	for i := range base {
		base[i] = int32(i % 4096)
	}
	perturb := func(n int, by int32) []int32 {
		out := append([]int32(nil), base...)
		for i := 0; i < n && i < len(out); i++ {
			out[i*7%len(out)] += by
		}
		return out
	}

	for _, tc := range []struct {
		name      string
		got       []int32
		floatPath bool
		wantErr   bool
	}{
		{"reversible/identical", append([]int32(nil), base...), false, false},
		{"reversible/one sample off by one", perturb(1, 1), false, true},
		{"float/identical", append([]int32(nil), base...), true, false},
		{"float/a few off by one", perturb(20, 1), true, false},
		{"float/a few off by minus one", perturb(20, -1), true, false},
		// 1.2% off by one is what macOS/arm64 vs libopenjp2 2.5.4 actually
		// produces; it must pass, or CI fails on legitimate rounding.
		{"float/observed cross-platform spread", perturb(len(base)*12/1000, 1), true, false},
		{"float/one sample off by two", perturb(1, 2), true, true},
		{"float/every sample off by one", perturb(len(base), 1), true, true},
		{"float/a third off by one", perturb(len(base)/3, 1), true, true},
		{"float/a tenth off by one", perturb(len(base)/10, 1), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := checkSamples(tc.got, base, tc.floatPath)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkSamples err = %v, want error: %v", err, tc.wantErr)
			}
		})
	}

	// The tolerance must not paper over a length mismatch.
	if _, err := checkSamples(base[:10], base, true); err == nil {
		t.Fatal("length mismatch accepted")
	}
}

// TestJ2KUsesFloatPath checks the header inspector against the corpus, whose
// cases were built with a known wavelet, and on inputs designed to break it.
func TestJ2KUsesFloatPath(t *testing.T) {
	var irreversible, reversible int
	for _, c := range buildJ2KCorpus(t) {
		// The corpus names the irreversible cases; the inspector must agree.
		wantFloat := strings.HasPrefix(c.name, "lossy/97/") || c.name == "lossy/layers"
		if got := j2kUsesFloatPath(c.stream); got != wantFloat {
			t.Errorf("%s: j2kUsesFloatPath = %v, want %v", c.name, got, wantFloat)
		}
		if wantFloat {
			irreversible++
		} else {
			reversible++
		}
	}
	if irreversible == 0 || reversible == 0 {
		t.Fatalf("corpus must contain both wavelets: %d irreversible, %d reversible",
			irreversible, reversible)
	}

	// The real fixture is reversible 5/3, as ecCodes writes.
	stream, _ := iconJ2KFixture(t)
	if j2kUsesFloatPath(stream) {
		t.Error("ICON-D2 fixture reported as irreversible")
	}

	// Malformed input must be reported as reversible (the strict answer) and
	// must not panic. Truncations of a real stream cover the ragged cases.
	for _, bad := range [][]byte{
		nil, {}, {0xFF}, {0xFF, 0x4F}, {0x00, 0x00, 0x00, 0x00},
		{0xFF, 0x4F, 0xFF, 0x52, 0x00, 0x01}, // COD with an impossible length
		{0xFF, 0x4F, 0xFF, 0x52, 0xFF, 0xFF}, // COD longer than the input
	} {
		if j2kUsesFloatPath(bad) {
			t.Errorf("malformed input %x reported as irreversible", bad)
		}
	}
	for i := 0; i < len(stream) && i < 200; i++ {
		_ = j2kUsesFloatPath(stream[:i])
	}
}
