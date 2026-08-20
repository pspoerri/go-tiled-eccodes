package decode

import (
	"bytes"
	"fmt"

	"github.com/mgilbir/gopenjpeg"
)

// jpeg2000Decode runs the JPEG-2000 codestream in `input` through the pure-Go
// gopenjpeg decoder and returns numPoints int32 samples from component 0.
//
// This is a drop-in replacement for the former CGo binding to libopenjp2. The
// two are held to bit-exact sample parity and to matching accept/reject
// behaviour by the differential oracle tests in jpeg2000_oracle_test.go
// (build with -tags libopenjp2), and to frozen oracle digests by
// jpeg2000_vectors_test.go on every build.
//
// Three decoder settings are pinned deliberately, to match what the CGo path
// asked libopenjp2 for:
//
//   - FormatJ2K. Template 5.40's Section 7 payload is a raw codestream, never a
//     JP2 container; the CGo path hard-coded OPJ_CODEC_J2K. Forcing it keeps
//     parity and keeps the JP2 box, palette and ICC parsing surface out of
//     reach of GRIB input.
//   - Strict mode. libopenjp2 rejects truncated codestreams by default (this is
//     opj_setup_decoder's default, not opj_decompress's relaxed CLI setting),
//     so a corrupt Section 7 fails closed rather than yielding a partially
//     decoded field that would be indistinguishable from real weather data.
//   - Sequential decode. Decoding one message stays on one goroutine; callers
//     of this package parallelise across messages and tiles. gopenjpeg's output
//     is invariant to the worker count, so this is a scheduling choice only.
//
// Diagnostics are dropped, as the CGo path did: some GRIB2 producers emit
// codestreams libopenjp2 warns about while still decoding correct samples, and
// failures are reported through the error return instead.
func jpeg2000Decode(input []byte, numPoints int) ([]int32, error) {
	if len(input) == 0 {
		return nil, fmt.Errorf("decode: empty JPEG-2000 input")
	}

	// bytes.Reader is an io.ReadSeeker, so gopenjpeg reads the payload on
	// demand and never copies it. input aliases the mmapped Section 7 bytes.
	img, err := gopenjpeg.Decode(bytes.NewReader(input),
		gopenjpeg.WithFormat(gopenjpeg.FormatJ2K),
		gopenjpeg.WithStrictMode(true),
	)
	if err != nil {
		return nil, fmt.Errorf("decode: J2K: %w", err)
	}

	// GRIB2 always uses single-component codestreams (pixel = scalar physical
	// value). Extra components, were any to appear, are ignored as before.
	if img.NumComponents() < 1 {
		return nil, fmt.Errorf("decode: J2K image has no components")
	}
	comp := img.Component(0)
	total := int(comp.W) * int(comp.H)
	if total < numPoints || len(comp.Data) < numPoints {
		return nil, fmt.Errorf("decode: J2K image has %d samples, GRIB expects %d",
			min(total, len(comp.Data)), numPoints)
	}
	out := make([]int32, numPoints)
	copy(out, comp.Data[:numPoints])
	return out, nil
}
