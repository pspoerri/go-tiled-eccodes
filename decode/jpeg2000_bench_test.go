package decode

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/mgilbir/gopenjpeg"
)

// jpeg2000_bench_test.go times the pure-Go JPEG-2000 decoder. The matching
// libopenjp2 benchmarks live in jpeg2000_bench_oracle_test.go and build only
// with -tags libopenjp2, so a like-for-like comparison is:
//
//	go test -tags libopenjp2 ./decode/ -run xxx -bench JPEG2000 -benchtime 10x
//
// Every benchmark decodes the same bytes with the same requested sample count,
// so the only difference measured is the codec itself. Throughput is reported
// against the compressed codestream size (SetBytes), which is the quantity that
// scales with the work a GRIB reader actually does.

// benchStreams returns the inputs the benchmarks share: the real ICON-D2
// codestream, plus two synthetic shapes that stress different parts of the
// codec — a wide 2-D field with a full wavelet decomposition, and the
// single-row, no-decomposition geometry eccodes emits.
func benchStreams(b *testing.B) []j2kCase {
	b.Helper()
	stream, numPoints := iconJ2KFixture(b)
	icon := j2kCase{name: "icon-d2/16bit/754862pts", w: numPoints, h: 1, prec: 16, stream: stream}

	var picked []j2kCase
	for _, c := range buildJ2KCorpus(b) {
		switch c.name {
		case "res5/field", "eccodes/1d/prec16/field":
			picked = append(picked, c)
		}
	}
	return append([]j2kCase{icon}, picked...)
}

// BenchmarkJPEG2000PureGo measures the decoder exactly as production calls it:
// one goroutine, strict mode, via the same wrapper the GRIB path uses.
func BenchmarkJPEG2000PureGo(b *testing.B) {
	for _, c := range benchStreams(b) {
		b.Run(c.name, func(b *testing.B) {
			n := c.numPoints()
			b.SetBytes(int64(len(c.stream)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := jpeg2000Decode(c.stream, n); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkJPEG2000PureGoConcurrent measures the headroom gopenjpeg's optional
// worker fan-out offers on a single codestream. Production does not enable it —
// callers of this package parallelise across messages and tiles instead — so
// this exists to quantify the choice, not to describe the shipped path. The
// decoded output is identical at any worker count; TestJPEG2000ConcurrencyIsExact
// checks that rather than taking it on faith.
func BenchmarkJPEG2000PureGoConcurrent(b *testing.B) {
	threads := runtime.NumCPU()
	for _, c := range benchStreams(b) {
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(c.stream)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := gopenjpeg.Decode(bytes.NewReader(c.stream),
					gopenjpeg.WithFormat(gopenjpeg.FormatJ2K),
					gopenjpeg.WithStrictMode(true),
					gopenjpeg.WithConcurrency(threads))
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestJPEG2000ConcurrencyIsExact verifies the claim the concurrent benchmark
// rests on: worker count changes scheduling, never output. If this ever failed,
// the fan-out would be unusable regardless of how fast it was.
func TestJPEG2000ConcurrencyIsExact(t *testing.T) {
	stream, numPoints := iconJ2KFixture(t)
	want, err := jpeg2000Decode(stream, numPoints)
	if err != nil {
		t.Fatalf("sequential decode: %v", err)
	}
	for _, threads := range []int{2, 4, runtime.NumCPU()} {
		if threads < 2 {
			continue
		}
		img, err := gopenjpeg.Decode(bytes.NewReader(stream),
			gopenjpeg.WithFormat(gopenjpeg.FormatJ2K),
			gopenjpeg.WithStrictMode(true),
			gopenjpeg.WithConcurrency(threads))
		if err != nil {
			t.Fatalf("%d workers: %v", threads, err)
		}
		got := img.Component(0).Data
		if len(got) < numPoints {
			t.Fatalf("%d workers: %d samples, want %d", threads, len(got), numPoints)
		}
		for i := 0; i < numPoints; i++ {
			if got[i] != want[i] {
				t.Fatalf("%d workers: sample %d = %d, sequential %d",
					threads, i, got[i], want[i])
			}
		}
	}
}
