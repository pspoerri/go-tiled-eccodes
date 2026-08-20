package decode

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/mgilbir/gopenjpeg"
)

// jpeg2000_corpus_test.go builds the shared JPEG-2000 test corpus. It is used
// by three consumers:
//
//   - jpeg2000_oracle_test.go (-tags libopenjp2) decodes every case with both
//     the pure-Go decoder and the C libopenjp2 and demands bit-exact equality;
//   - jpeg2000_vectors_test.go replays the same cases against frozen oracle
//     digests on every build, so CI without libopenjp2 is still gated by the C
//     reference;
//   - jpeg2000_bench_test.go times the two decoders against each other.
//
// The corpus is generated rather than checked in: every case is derived from a
// fixed seed through the deterministic PRNG below and encoded by gopenjpeg's
// encoder, so the bytes are reproducible on any machine and any Go version.
// The frozen vectors file records each case's codestream digest alongside the
// oracle's sample digest, so a change in generation is distinguishable from a
// change in decoding.
//
// Coverage is aimed at what GRIB2 template 5.40 actually carries in the wild,
// then widened well past it:
//
//   - the exact eccodes/OpenJPEG configuration (single tile, one resolution
//     level, reversible 5/3, one layer, 64x64 code-blocks, no quantization,
//     N x 1 geometry) that the ICON-D2 fixture in testdata was written with;
//   - the 2-D geometries and multi-resolution configurations older ECMWF
//     archives were written with by Jasper;
//   - and a sweep over the coding tools a conforming decoder must handle:
//     precisions 1..31, signed samples, tiling, quality layers, lossy 9/7,
//     every progression order, precincts, SOP/EPH markers, the arithmetic
//     coder's mode switches, and degenerate 1-sample geometries.
//
// Sample patterns vary entropy on purpose: constant data exercises the
// all-zero bit-plane paths, ramps the sign-propagation pass, uniform noise the
// MQ coder's full state machine, and sparse spikes the significance
// propagation pass.

// splitmix64 is the corpus PRNG. The generated corpus must be stable forever —
// a frozen oracle digest is only meaningful if the bytes it describes can be
// regenerated exactly — so this deliberately does not use math/rand, whose
// value stream carries no cross-version guarantee.
type splitmix64 uint64

func (s *splitmix64) next() uint64 {
	*s += 0x9E3779B97F4A7C15
	z := uint64(*s)
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// pattern names the sample-data shapes the corpus draws from.
type pattern int

const (
	patConst   pattern = iota // every sample identical: all-zero bit planes
	patRamp                   // monotone ramp: highly predictable, long runs
	patRandom                 // uniform over the full precision range
	patSpikes                 // mostly one value, rare full-scale outliers
	patField                  // smooth 2-D gradient plus noise: weather-like
	patExtreme                // alternating min/max: worst-case bit planes
)

func (p pattern) String() string {
	switch p {
	case patConst:
		return "const"
	case patRamp:
		return "ramp"
	case patRandom:
		return "random"
	case patSpikes:
		return "spikes"
	case patField:
		return "field"
	case patExtreme:
		return "extreme"
	}
	return "?"
}

// makeSamples fills w*h samples of the given pattern, clamped to what prec and
// sgnd can represent. seed keeps each case's data distinct but reproducible.
func makeSamples(p pattern, w, h, prec int, sgnd bool, seed uint64) []int32 {
	var lo, hi int64
	if sgnd {
		hi = int64(1)<<(prec-1) - 1
		lo = -(int64(1) << (prec - 1))
	} else {
		hi = int64(1)<<prec - 1
		lo = 0
	}
	span := hi - lo + 1

	rng := splitmix64(seed)
	out := make([]int32, w*h)
	switch p {
	case patConst:
		v := int32(lo + span/3)
		for i := range out {
			out[i] = v
		}
	case patRamp:
		for i := range out {
			out[i] = int32(lo + int64(i)%span)
		}
	case patRandom:
		for i := range out {
			out[i] = int32(lo + int64(rng.next()%uint64(span)))
		}
	case patSpikes:
		base := int32(lo)
		for i := range out {
			out[i] = base
		}
		for i := 0; i < len(out)/64+1; i++ {
			out[rng.next()%uint64(len(out))] = int32(hi)
		}
	case patField:
		// A smooth bivariate gradient with a little noise — the closest the
		// corpus gets to a real meteorological field, which is what the
		// wavelet transform is actually tuned for.
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				f := (int64(x)*7 + int64(y)*13) % span
				n := int64(rng.next() % 5)
				v := lo + (f+n)%span
				out[y*w+x] = int32(v)
			}
		}
	case patExtreme:
		for i := range out {
			if i%2 == 0 {
				out[i] = int32(lo)
			} else {
				out[i] = int32(hi)
			}
		}
	}
	return out
}

// j2kCase is one corpus entry: the codestream plus the geometry it decodes to.
type j2kCase struct {
	name    string
	w, h    int
	prec    int
	sgnd    bool
	samples []int32 // what was encoded; equals the decode only when lossless
	stream  []byte  // the raw J2K codestream, as a Section 7 payload would be
	// lossy marks a case whose decode is not expected to equal the samples
	// that were encoded — either because the coding is irreversible or rate
	// limited, or because the precision exceeds what the reversible transform
	// can carry. Only cases without it are round-trip checked.
	lossy bool

	// floatPath marks a case coded with the irreversible 9/7 wavelet, whose
	// inverse transform is floating point. Two conforming decoders may differ
	// by a least-significant bit there — JPEG 2000 requires exact
	// reconstruction only of the reversible 5/3 path — so these cases are
	// compared against the oracle within a tolerance rather than bit for bit.
	// See compareSamples.
	floatPath bool
}

// numPoints is how many samples a GRIB message with this codestream would ask
// the decoder for.
func (c j2kCase) numPoints() int { return c.w * c.h }

// encodeCase builds a codestream from sample data. It mirrors how a GRIB
// producer drives an encoder: one unsigned component, no colour transform, the
// reference grid anchored at the origin.
func encodeCase(t testing.TB, name string, w, h, prec int, sgnd bool, p pattern,
	seed uint64, lossy bool, opts ...gopenjpeg.EncodeOption,
) j2kCase {
	// floatPath is derived from the encoded bytes rather than from the option
	// list, so a case can never claim reversibility the codestream does not
	// have.
	t.Helper()
	samples := makeSamples(p, w, h, prec, sgnd, seed)
	img := gopenjpeg.NewImage(gopenjpeg.ColorSpaceGray, 0, 0, uint32(w), uint32(h),
		[]gopenjpeg.Component{{
			Dx: 1, Dy: 1, W: uint32(w), H: uint32(h),
			Prec: uint32(prec), Sgnd: sgnd,
			// Encode reads the samples and does not consume them, but the
			// corpus keeps its own copy regardless so a case's expected data
			// can never be perturbed by the encoder.
			Data: append([]int32(nil), samples...),
		}})

	all := append([]gopenjpeg.EncodeOption{
		gopenjpeg.WithEncodeFormat(gopenjpeg.FormatJ2K),
	}, opts...)

	var buf bytes.Buffer
	if err := gopenjpeg.Encode(img, &buf, all...); err != nil {
		t.Fatalf("corpus %q: encode: %v", name, err)
	}
	stream := buf.Bytes()
	return j2kCase{
		name: name, w: w, h: h, prec: prec, sgnd: sgnd,
		samples: samples, stream: stream, lossy: lossy,
		floatPath: j2kUsesFloatPath(stream),
	}
}

// eccodesOpts is the encoder configuration read back out of the ICON-D2
// fixture's codestream markers: single tile covering the image, one resolution
// level (no wavelet decomposition), 64x64 code-blocks, reversible 5/3, one
// layer, LRCP, no quantization. This is what eccodes' grid_jpeg packing emits.
func eccodesOpts() []gopenjpeg.EncodeOption {
	return []gopenjpeg.EncodeOption{
		gopenjpeg.WithLossless(),
		gopenjpeg.WithResolutions(1),
		gopenjpeg.WithCodeBlockSize(64, 64),
		gopenjpeg.WithProgressionOrder(gopenjpeg.ProgLRCP),
	}
}

// buildJ2KCorpus assembles the full corpus. Order is fixed: the frozen vectors
// file is keyed by case name, but a stable order keeps test output readable and
// the vectors file diffable.
func buildJ2KCorpus(t testing.TB) []j2kCase {
	t.Helper()
	var cs []j2kCase
	add := func(c j2kCase) { cs = append(cs, c) }

	var seed uint64 = 0x5EED

	// 1. The production configuration: exactly what eccodes writes, over the
	//    precisions GRIB2 fields actually use, in the N x 1 geometry the
	//    ICON-D2 fixture uses.
	for _, prec := range []int{8, 12, 16, 24} {
		for _, p := range []pattern{patConst, patRamp, patRandom, patField} {
			seed++
			add(encodeCase(t, fmt.Sprintf("eccodes/1d/prec%d/%s", prec, p),
				1499, 1, prec, false, p, seed, false, eccodesOpts()...))
		}
	}

	// 2. The same configuration in 2-D, with odd dimensions so the wavelet and
	//    code-block partitions land on ragged boundaries.
	for _, prec := range []int{8, 16} {
		for _, p := range []pattern{patField, patRandom, patExtreme} {
			seed++
			add(encodeCase(t, fmt.Sprintf("eccodes/2d/prec%d/%s", prec, p),
				97, 73, prec, false, p, seed, false, eccodesOpts()...))
		}
	}

	// 3. Multi-resolution: the wavelet decomposition depths other producers
	//    (notably Jasper-era ECMWF archives) write.
	for _, res := range []int{2, 3, 5, 6} {
		seed++
		add(encodeCase(t, fmt.Sprintf("res%d/field", res), 129, 101, 16, false,
			patField, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(res)))
	}

	// 4. Precision sweep across the representable range, both signednesses.
	//    GRIB carries unsigned; signed is included because the codestream can
	//    express it and the decoder must not mis-handle the DC level shift.
	//
	//    Above 24 bits the reversible 5/3 path stops being reversible: the
	//    transform's intermediate coefficients no longer fit the 32-bit lane
	//    with the guard bits the standard allocates, so the *codestream* has
	//    already lost data before any decoder sees it. Both implementations
	//    lose it identically — which is exactly what the differential check
	//    verifies — so these cases stay in the corpus but are flagged as not
	//    round-tripping. Measured thresholds on this corpus: exact through 26
	//    bits with one resolution level, through 24 with three. Real GRIB2
	//    fields use 24 bits or fewer (the ICON-D2 fixture uses 16).
	for _, prec := range []int{1, 2, 4, 7, 8, 13, 16, 20, 24, 27, 31} {
		exact := prec <= 24
		seed++
		add(encodeCase(t, fmt.Sprintf("prec%d/unsigned", prec), 64, 64, prec,
			false, patRandom, seed, !exact,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3)))
		seed++
		add(encodeCase(t, fmt.Sprintf("prec%d/signed", prec), 64, 64, prec,
			true, patRandom, seed, !exact,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3)))
	}

	// 5. Tiling, including a tile grid that does not divide the image evenly.
	for _, tile := range [][2]int{{64, 64}, {32, 128}, {50, 50}} {
		seed++
		add(encodeCase(t, fmt.Sprintf("tile%dx%d", tile[0], tile[1]), 150, 130, 16,
			false, patField, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
			gopenjpeg.WithTileSize(tile[0], tile[1])))
	}

	// 6. Code-block sizes across the legal range (w*h <= 4096, each 4..1024).
	for _, cb := range [][2]int{{4, 4}, {16, 16}, {32, 32}, {64, 64}, {1024, 4}} {
		seed++
		add(encodeCase(t, fmt.Sprintf("cb%dx%d", cb[0], cb[1]), 128, 96, 16,
			false, patRandom, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
			gopenjpeg.WithCodeBlockSize(cb[0], cb[1])))
	}

	// 7. Every progression order. Ordered explicitly, not ranged over a map:
	//    each case draws the next seed, so map iteration order would make the
	//    corpus differ run to run and its frozen digests meaningless.
	for _, po := range []struct {
		name  string
		order gopenjpeg.ProgressionOrder
	}{
		{"LRCP", gopenjpeg.ProgLRCP},
		{"RLCP", gopenjpeg.ProgRLCP},
		{"RPCL", gopenjpeg.ProgRPCL},
		{"PCRL", gopenjpeg.ProgPCRL},
		{"CPRL", gopenjpeg.ProgCPRL},
	} {
		seed++
		add(encodeCase(t, "prog/"+po.name, 128, 128, 16, false, patField, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(4),
			gopenjpeg.WithProgressionOrder(po.order)))
	}

	// 8. Mode switches: the arithmetic coder variants a conforming decoder has
	//    to recognise. 1 BYPASS, 2 RESET, 4 TERMALL, 8 VSC, 16 PTERM, 32 SEGSYM.
	for _, m := range []int{1, 2, 4, 8, 16, 32, 1 | 2 | 4, 1 | 32, 63} {
		seed++
		add(encodeCase(t, fmt.Sprintf("mode%d", m), 96, 96, 16, false,
			patRandom, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
			gopenjpeg.WithModeSwitches(m)))
	}

	// 9. Packet-header markers and precincts — the packet parser's edge cases.
	seed++
	add(encodeCase(t, "markers/sop_eph", 128, 100, 16, false, patField, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
		gopenjpeg.WithSOP(), gopenjpeg.WithEPH()))
	seed++
	add(encodeCase(t, "markers/precincts", 128, 100, 16, false, patField, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
		gopenjpeg.WithPrecincts([2]int{128, 128}, [2]int{64, 64}, [2]int{32, 32})))
	seed++
	add(encodeCase(t, "markers/plt_tlm", 128, 100, 16, false, patField, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
		gopenjpeg.WithPLT(), gopenjpeg.WithTLM()))
	seed++
	add(encodeCase(t, "markers/tileparts", 128, 100, 16, false, patField, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
		gopenjpeg.WithTileSize(64, 64), gopenjpeg.WithTileParts('R')))

	// 10. Guard bits, which shift the quantization exponent range.
	for _, g := range []int{0, 1, 3, 7} {
		seed++
		add(encodeCase(t, fmt.Sprintf("guard%d", g), 64, 64, 16, false,
			patField, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3),
			gopenjpeg.WithGuardBits(g)))
	}

	// 11. Lossy paths. GRIB2's template 5.40 has a lossy mode (compression
	//     type 1) and ECMWF has shipped lossy fields, so the irreversible 9/7
	//     transform and multi-layer rate allocation must decode identically
	//     too — the decoders have to agree bit for bit even where neither
	//     agrees with the input samples.
	for _, rate := range []float32{2, 8, 40} {
		seed++
		add(encodeCase(t, fmt.Sprintf("lossy/97/rate%g", rate), 128, 128, 16,
			false, patField, seed, true,
			gopenjpeg.WithIrreversible(), gopenjpeg.WithResolutions(5),
			gopenjpeg.WithRates(rate)))
	}
	seed++
	add(encodeCase(t, "lossy/layers", 128, 128, 16, false, patField, seed, true,
		gopenjpeg.WithIrreversible(), gopenjpeg.WithResolutions(5),
		gopenjpeg.WithRates(40, 10, 2)))
	seed++
	add(encodeCase(t, "lossy/53_rate", 128, 128, 16, false, patField, seed, true,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(5),
		gopenjpeg.WithRates(6)))

	// 12. Degenerate geometries: single samples, single rows and columns, and
	//     dimensions of 1 in each axis with several resolution levels — the
	//     shapes where wavelet band sizes collapse to zero.
	for _, dim := range [][2]int{{1, 1}, {3, 1}, {1, 5}, {2, 2}, {7, 1}, {5, 3}} {
		seed++
		add(encodeCase(t, fmt.Sprintf("tiny/%dx%d", dim[0], dim[1]),
			dim[0], dim[1], 16, false, patRamp, seed, false,
			gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(1)))
	}
	// Narrow strips with real decomposition: a dimension of 1 cannot be
	// decomposed at all (the encoder requires each axis to be at least
	// 2^(resolutions-1)), so these are the narrowest shapes that still drive
	// the wavelet, and the ones where band widths collapse to a sample or two.
	seed++
	add(encodeCase(t, "narrow/2x64/res2", 2, 64, 16, false, patRamp, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(2)))
	seed++
	add(encodeCase(t, "narrow/4x64/res3", 4, 64, 16, false, patRamp, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3)))
	seed++
	add(encodeCase(t, "narrow/64x4/res3", 64, 4, 16, false, patRamp, seed, false,
		gopenjpeg.WithLossless(), gopenjpeg.WithResolutions(3)))

	return cs
}
