package ingest

import (
	"regexp"
	"strings"
)

// Real log lines often arrive wrapped: color codes from the logging
// library, a container-runtime prefix from Kubernetes, and a header from
// the app's log format (time, thread, logger, trace IDs, level). Quell
// groups on the message itself, so it peels those layers off first.

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// stripANSI removes terminal color codes such as "\x1b[32mINFO\x1b[m".
func stripANSI(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 {
		return s
	}
	return ansiRe.ReplaceAllString(s, "")
}

// criRe matches the prefix the Kubernetes container runtime (CRI) adds to
// every line: "2026-12-06T23:59:59.201681404Z stdout F ".
var criRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}) (?:stdout|stderr) [FP] `)

// stripCRI removes the container-runtime prefix, if there is one, and
// returns the line without it and the prefix's timestamp text.
func stripCRI(s string) (rest, stamp string) {
	if len(s) < 30 || !isDigit(s[0]) {
		return s, ""
	}
	loc := criRe.FindStringIndex(s)
	if loc == nil {
		return s, ""
	}
	stamp, _, _ = strings.Cut(s[:loc[1]], " ")
	return s[loc[1]:], stamp
}

// headerMaxTokens is how many tokens may sit between the level and the
// separator, as in Spring Boot's "INFO 1234 --- [main] c.e.App : msg".
const headerMaxTokens = 5

// splitHeader finds a log-format header that ends in a level, a logger
// name and a separator, as in
//
//	... trace_id=ab12 INFO booking.service.SlotAdapter - Fetched 12 slots
//	... INFO 1234 --- [main] com.example.App : Started in 2.1s
//
// and returns the logger name and the message after the separator. ok is
// false when the line has no such header; the line is then left whole.
func splitHeader(s string) (logger, msg string, ok bool) {
	lvlEnd := levelEnd(s)
	if lvlEnd < 0 {
		return "", s, false
	}
	window := s[lvlEnd:]
	if len(window) > 200 {
		window = window[:200]
	}
	sep := -1
	for _, cand := range []string{" - ", " : "} {
		if i := strings.Index(window, cand); i >= 0 && (sep < 0 || i < sep) {
			sep = i
		}
	}
	if sep < 0 {
		return "", s, false
	}
	between := strings.Fields(window[:sep])
	if len(between) == 0 || len(between) > headerMaxTokens {
		return "", s, false
	}
	last := between[len(between)-1]
	if !strings.ContainsAny(last, "./]") && !strings.Contains(window[:sep], "---") {
		return "", s, false // "ERROR payment failed - retrying" is a message, not a header
	}
	return strings.Trim(last, "[]"), s[lvlEnd+sep+3:], true
}

// levelEnd returns the index just after an upper-case level word near the
// start of s, or -1.
func levelEnd(s string) int {
	limit := len(s)
	if limit > levelScanBytes {
		limit = levelScanBytes
	}
	for i := 0; i < limit; {
		if !isLetter(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isLetter(s[j]) {
			j++
		}
		w := s[i:j]
		if len(w) >= 3 && len(w) <= 8 && isUpper(w) && normLevel(w) != "" && boundary(s, i-1) && boundary(s, j) {
			if j < len(s) && s[j] == ']' {
				j++
			}
			return j
		}
		i = j
	}
	return -1
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
