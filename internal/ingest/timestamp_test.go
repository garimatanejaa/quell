package ingest

import (
	"strings"
	"testing"
	"time"
)

func TestRecordTime(t *testing.T) {
	utc := func(y int, mo time.Month, d, h, mi, s, ns int) time.Time {
		return time.Date(y, mo, d, h, mi, s, ns, time.UTC)
	}
	cases := []struct {
		name string
		line string
		want time.Time // zero: no time expected
	}{
		{"iso z", "2026-12-08T10:00:03Z ERROR boom", utc(2026, 12, 8, 10, 0, 3, 0)},
		{"iso offset", "2026-12-08T10:00:03.250+05:30 INFO x", time.Date(2026, 12, 8, 10, 0, 3, 250e6, time.FixedZone("", 5*3600+1800))},
		{"comma fraction", "2026-12-08 10:00:03,123Z INFO x", utc(2026, 12, 8, 10, 0, 3, 123e6)},
		{"slashes local", "2026/12/08 10:00:03 INFO x", time.Date(2026, 12, 8, 10, 0, 3, 0, time.Local)},
		{"bracketed", "[2026-12-08 10:00:03Z] WARN x", utc(2026, 12, 8, 10, 0, 3, 0)},
		{"json string", `{"time":"2026-12-08T10:00:03Z","msg":"x"}`, utc(2026, 12, 8, 10, 0, 3, 0)},
		{"json seconds", `{"ts":1796724003,"msg":"x"}`, time.Unix(1796724003, 0)},
		{"json millis", `{"time":1796724003123,"msg":"x"}`, time.UnixMilli(1796724003123)},
		{"no time", "ERROR payment failed for order 77", time.Time{}},
		{"clock only", "10:00:03 INFO x", time.Time{}},
		{"bad date", "2026-02-31T10:00:03Z INFO x", time.Time{}},
		{"small number", `{"ts":42,"msg":"x"}`, time.Time{}},
		{"late in line", strings.Repeat("x", 80) + " 2026-12-08T10:00:03Z", time.Time{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parse(c.line).Time
			if c.want.IsZero() != got.IsZero() || (!got.IsZero() && !got.Equal(c.want)) {
				t.Errorf("Time = %v, want %v", got, c.want)
			}
		})
	}
}
