package decode

import (
	"encoding/binary"
	"fmt"
	"os"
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
