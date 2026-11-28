package schedule

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func fixedZoneTZIF(t *testing.T, offsetSeconds int32, abbreviation string) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("TZif")
	out.WriteByte(0) // version 1
	out.Write(make([]byte, 15))
	for _, value := range []uint32{0, 0, 0, 0, 1, uint32(len(abbreviation) + 1)} {
		if err := binary.Write(&out, binary.BigEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := binary.Write(&out, binary.BigEndian, offsetSeconds); err != nil {
		t.Fatal(err)
	}
	out.WriteByte(0) // not DST
	out.WriteByte(0) // abbreviation index
	out.WriteString(abbreviation)
	out.WriteByte(0)
	return out.Bytes()
}

func TestCompileTimezoneData(t *testing.T) {
	data := fixedZoneTZIF(t, 3600, "XST")
	spec := cronOnly("0 0 * * *") // midnight in the calendar time zone
	spec.TimezoneName = "UTC"     // must be ignored because timezone_data is present
	spec.TimezoneData = data
	compiled := mustCompile(t, spec)

	// Midnight at +0100 is 23:00 UTC on the previous day.
	requireNext(t, compiled, mustTime(t, "2026-01-01T12:00:00Z"), "2026-01-01T23:00:00Z")

	// Confirm that the same nominal wall-clock day handling still uses whole
	// seconds and strict ordering.
	requireNext(t, compiled, mustTime(t, "2026-01-01T23:00:00Z"), "2026-01-02T23:00:00Z")
}

func TestTimezoneDataLocationName(t *testing.T) {
	data := fixedZoneTZIF(t, -5*3600, "XST")
	spec := cronOnly("0 0 * * *")
	spec.TimezoneName = "Custom/Name"
	spec.TimezoneData = data
	compiled := mustCompile(t, spec)
	requireNext(t, compiled, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), "2026-01-02T05:00:00Z")
}
