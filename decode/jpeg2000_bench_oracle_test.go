//go:build libopenjp2

package decode

import "testing"

// jpeg2000_bench_oracle_test.go is the C half of the decoder benchmark. It
// builds only with -tags libopenjp2 and feeds libopenjp2 exactly the inputs
// BenchmarkJPEG2000PureGo feeds the pure-Go decoder, through the same wrapper
// shape (decode, then copy numPoints samples out), so the numbers are directly
// comparable:
//
//	go test -tags libopenjp2 ./decode/ -run xxx -bench JPEG2000 -benchtime 10x
//
// libopenjp2 is single-threaded here, matching how this package called it
// before the port: the CGo path never set up a thread pool.
func BenchmarkJPEG2000Libopenjp2(b *testing.B) {
	for _, c := range benchStreams(b) {
		b.Run(c.name, func(b *testing.B) {
			n := c.numPoints()
			b.SetBytes(int64(len(c.stream)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := libopenjp2Decode(c.stream, n); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
