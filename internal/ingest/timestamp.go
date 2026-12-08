package ingest

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// timeKeys are the JSON fields that hold when an event happened.
var timeKeys = []string{"time", "timestamp", "@timestamp", "ts", "t", "datetime", "date"}

// timeScanBytes is how far into a plain-text line Quell looks for a
// timestamp. Timestamps come first in nearly every log format.
const timeScanBytes = 64

// minYear and maxYear reject numbers that only look like dates.
const (
	minYear = 2000
	maxYear = 2200
)

// tsRe matches "2026-12-08T10:00:03Z", "2026-12-08 10:00:03,123",
// "2026/12/08 10:00:03" and "2026-12-08T10:00:03.123456+05:30".
var tsRe = regexp.MustCompile(`(\d{4})[-/](\d\d)[-/](\d\d)[T ](\d\d):(\d\d):(\d\d)(?:[.,](\d{1,9}))?[ ]?(Z|[+-]\d\d(?::?\d\d)?)?`)

// findTime reads the first timestamp near the start of s. A timestamp
// with no zone is taken as local time. It returns the zero Time when s
// has none.
func findTime(s string) time.Time {
	if len(s) > timeScanBytes {
		s = s[:timeScanBytes]
	}
	if len(s) < 19 || strings.Count(s, ":") < 2 {
		return time.Time{}
	}
	m := tsRe.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}
	}
	n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
	nsec := 0
	if m[7] != "" {
		nsec, _ = strconv.Atoi((m[7] + "000000000")[:9])
	}
	loc := time.Local
	switch z := m[8]; {
	case z == "Z":
		loc = time.UTC
	case z != "":
		z = strings.ReplaceAll(z, ":", "")
		secs := 0
		h, _ := strconv.Atoi(z[1:3])
		secs = h * 3600
		if len(z) >= 5 {
			mi, _ := strconv.Atoi(z[3:5])
			secs += mi * 60
		}
		if z[0] == '-' {
			secs = -secs
		}
		loc = time.FixedZone("", secs)
	}
	year, mon, day, hh, mm, ss := n(1), n(2), n(3), n(4), n(5), n(6)
	if year < minYear || year > maxYear || mon < 1 || mon > 12 || day < 1 || day > 31 || hh > 23 || mm > 59 || ss > 60 {
		return time.Time{}
	}
	t := time.Date(year, time.Month(mon), day, hh, mm, ss, nsec, loc)
	if t.Day() != day { // 31 February and the like
		return time.Time{}
	}
	return t
}

// jsonTime reads the time of a JSON log line: a timestamp string, or a
// number of seconds, milliseconds, microseconds or nanoseconds since 1970.
func jsonTime(obj map[string]any) time.Time {
	for _, k := range timeKeys {
		switch v := obj[k].(type) {
		case string:
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil && plausible(t) {
				return t
			}
			if t := findTime(v); !t.IsZero() {
				return t
			}
		case float64:
			if t := epoch(v); !t.IsZero() {
				return t
			}
		}
	}
	return time.Time{}
}

// epoch guesses the unit of a Unix timestamp from its size.
func epoch(f float64) time.Time {
	var t time.Time
	switch {
	case f >= 1e17:
		t = time.Unix(0, int64(f))
	case f >= 1e14:
		t = time.UnixMicro(int64(f))
	case f >= 1e11:
		t = time.UnixMilli(int64(f))
	case f >= 1e9:
		t = time.Unix(int64(f), int64((f-float64(int64(f)))*1e9))
	default:
		return time.Time{}
	}
	if !plausible(t) {
		return time.Time{}
	}
	return t
}

func plausible(t time.Time) bool { return t.Year() >= minYear && t.Year() <= maxYear }
