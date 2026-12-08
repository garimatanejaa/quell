// Package mask replaces variable parts of a log line (IDs, numbers, IPs,
// emails, secrets) with named placeholders, so lines that differ only in
// those values group into the same pattern.
//
// Secrets are masked first and always, so they never reach storage or an
// AI agent.
//
// Speed matters here: every log line passes through Line. Each regex rule
// has a cheap pre-check, so it only runs on lines that could match, and
// the two rules that touch almost every line (hex IDs and numbers) are
// hand-written scanners instead of regexes.
package mask

import (
	"regexp"
	"strings"
)

type rule struct {
	re   *regexp.Regexp
	repl string
	// pre is a cheap test; when it returns false the regex is skipped.
	// It gets the line and its lowercase form.
	pre func(s, lower string) bool
	// valid, when set, is checked on each match; matches it rejects are
	// left as they are.
	valid func(match string) bool
}

func has(sub string) func(s, lower string) bool {
	return func(s, _ string) bool { return strings.Contains(s, sub) }
}

func hasLower(subs ...string) func(s, lower string) bool {
	return func(_, lower string) bool {
		for _, sub := range subs {
			if strings.Contains(lower, sub) {
				return true
			}
		}
		return false
	}
}

func atLeast(c byte, n int) func(s, lower string) bool {
	return func(s, _ string) bool { return strings.Count(s, string(c)) >= n }
}

// digitRun reports whether s holds n or more digits in a row, allowing a
// single space or hyphen between them (as in card numbers).
func digitRun(n int) func(s, lower string) bool {
	return func(s, _ string) bool {
		d := 0
		for i := 0; i < len(s); i++ {
			switch c := s[i]; {
			case isDigit(c):
				if d++; d >= n {
					return true
				}
			case (c == ' ' || c == '-') && i > 0 && isDigit(s[i-1]):
			default:
				d = 0
			}
		}
		return false
	}
}

// Secret rules. These run on everything Quell stores or shows.
var secretRules = []rule{
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9\-._~+/]+=*`), "$1 <secret>", hasLower("bearer", "basic"), nil},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`), "<secret>", has("eyJ"), nil}, // JWT
	{regexp.MustCompile(`\b(?:sk|pk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`), "<secret>", hasLower("_live_", "_test_"), nil},
	{regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|github_pat)_[A-Za-z0-9_]{20,}`), "<secret>", hasLower("gh"), nil},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), "<secret>", has("AKIA"), nil},
	{regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|api[_-]?key|apikey|access[_-]?key)(["']?\s*[:=]\s*["']?)[^\s"',;&]+`), "$1$2<secret>",
		hasLower("pass", "pwd", "secret", "token", "key"), nil},
	// Card numbers: 13-19 digits that pass the Luhn checksum, so long
	// numeric IDs (order numbers, snowflake IDs) stay searchable.
	{regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`), "<card>", digitRun(13), luhn},
}

// Value rules, most specific shapes first. Hex IDs and numbers come after
// these, in Line.
var valueRules = []rule{
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), "<email>", has("@"), nil},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`), "<uuid>", atLeast('-', 4), nil},
	{regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`), "<ip>", atLeast('.', 3), nil},
	{regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`), "<hex>", has("0x"), nil},
	// Dates and minute-precision times that maskTimes leaves (it needs
	// seconds): 2026-12-07T06:00 and 2026-12-07.
	{regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}T\d{2}:\d{2}\b`), "<time>", atLeast('-', 2), nil},
	{regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`), "<date>", atLeast('-', 2), nil},
}

// apply runs rules whose pre-check passes. Only secret rules need the
// lowercase line, so value rules skip building it.
func apply(s string, rs []rule, needLower bool) string {
	lower := ""
	if needLower {
		lower = strings.ToLower(s)
	}
	for _, r := range rs {
		if !r.pre(s, lower) {
			continue
		}
		var out string
		if r.valid == nil {
			out = r.re.ReplaceAllString(s, r.repl)
		} else {
			out = r.re.ReplaceAllStringFunc(s, func(m string) string {
				if r.valid(m) {
					return r.repl
				}
				return m
			})
		}
		if out != s {
			s = out
			if needLower {
				lower = strings.ToLower(s)
			}
		}
	}
	return s
}

// luhn reports whether the digits in s (spaces and hyphens ignored) pass
// the Luhn checksum that every real card number passes.
func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c == ' ' || c == '-' {
			continue
		}
		d := int(c - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return n >= 13 && sum%10 == 0
}

// Line masks secrets and variable values in one log line.
func Line(s string) string {
	s = apply(s, secretRules, true)
	s = maskTimes(s)
	s = apply(s, valueRules, false)
	s = maskHexIDs(s)
	return maskNumbers(s)
}

// Secrets masks only secrets. Use it on raw sample lines kept for display,
// so they stay readable but never leak credentials.
func Secrets(s string) string {
	return apply(s, secretRules, true)
}

// maskTimes replaces clock times (10:15:30, with optional fraction and
// zone) with <time>, together with a date right before them
// (2026-12-08T or 2026-12-08 or 2026/12/08 ).
func maskTimes(s string) string {
	if strings.Count(s, ":") < 2 {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i+8 <= len(s); i++ {
		if !isClock(s, i) || (i > 0 && isDigit(s[i-1]) && !isDateEnd(s, i)) {
			continue
		}
		start := i
		if isDateEnd(s, i) {
			start = i - 11
		}
		j := clockEnd(s, i)
		if start < last {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString("<time>")
		last = j
		i = j - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// clockEnd returns where a clock time starting at i ends, including a
// fraction of a second and a zone.
func clockEnd(s string, i int) int {
	j := i + 8
	if j+1 < len(s) && (s[j] == '.' || s[j] == ',') && isDigit(s[j+1]) {
		j++
		for j < len(s) && isDigit(s[j]) {
			j++
		}
	}
	switch {
	case j < len(s) && s[j] == 'Z':
		j++
	case j+5 <= len(s) && (s[j] == '+' || s[j] == '-') && isDigit(s[j+1]) && isDigit(s[j+2]):
		k := j + 3
		if k < len(s) && s[k] == ':' {
			k++
		}
		if k+2 <= len(s) && isDigit(s[k]) && isDigit(s[k+1]) {
			j = k + 2
		}
	}
	return j
}

// isClock reports whether s[i:] starts with HH:MM:SS.
func isClock(s string, i int) bool {
	return isDigit(s[i]) && isDigit(s[i+1]) && s[i+2] == ':' &&
		isDigit(s[i+3]) && isDigit(s[i+4]) && s[i+5] == ':' &&
		isDigit(s[i+6]) && isDigit(s[i+7])
}

// isDateEnd reports whether the 11 bytes before i are a date like
// "2026-12-08T", "2026-12-08 " or "2026/12/08 ".
func isDateEnd(s string, i int) bool {
	if i < 11 {
		return false
	}
	d := s[i-11 : i]
	sep := d[4]
	return (sep == '-' || sep == '/') && d[7] == sep && (d[10] == 'T' || d[10] == ' ') &&
		isDigit(d[0]) && isDigit(d[1]) && isDigit(d[2]) && isDigit(d[3]) &&
		isDigit(d[5]) && isDigit(d[6]) && isDigit(d[8]) && isDigit(d[9]) &&
		(i-11 == 0 || !isWord(s[i-12]))
}

// minHexLen keeps short words like "added" or "decade" from being treated
// as hex IDs.
const minHexLen = 8

// maskHexIDs replaces whole words made only of hex digits, at least
// minHexLen long and holding both a digit and a letter, with <hex>.
func maskHexIDs(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); {
		if !isWord(s[i]) {
			i++
			continue
		}
		j := i
		allHex, digit, letter := true, false, false
		for j < len(s) && isWord(s[j]) {
			c := s[j]
			switch {
			case isDigit(c):
				digit = true
			case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
				letter = true
			default:
				allHex = false
			}
			j++
		}
		if allHex && digit && letter && j-i >= minHexLen {
			if b.Len() == 0 {
				b.Grow(len(s))
			}
			b.WriteString(s[last:i])
			b.WriteString("<hex>")
			last = j
		}
		i = j
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// maskNumbers replaces numbers that start a word (like "42", "3.14" or the
// "11" in "11ms") with <num>. Digits inside a word, like the 1 in "v1",
// stay.
func maskNumbers(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) || (i > 0 && isWord(s[i-1])) {
			continue
		}
		j := i
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		if j+1 < len(s) && s[j] == '.' && isDigit(s[j+1]) {
			j++
			for j < len(s) && isDigit(s[j]) {
				j++
			}
		}
		if b.Len() == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:i])
		b.WriteString("<num>")
		last = j
		i = j - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWord(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}
