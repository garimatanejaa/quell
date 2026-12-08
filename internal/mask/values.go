package mask

import (
	"regexp"
	"strings"
)

// Value is the real text a placeholder stands for in one line.
type Value struct {
	// Kind is the placeholder without brackets: num, hex, uuid, ip,
	// email, time, secret or card.
	Kind string
	// Text is the original text. It is empty for secret and card, which
	// are never kept.
	Text string
	// At is the placeholder's byte offset in the masked line.
	At int
}

// Placeholders Line can produce, by kind.
var kinds = []string{"num", "hex", "uuid", "ip", "email", "time", "date", "secret", "card"}

// Anchored patterns that match a value of each kind at the start of the
// remaining original text.
var valueAt = map[string]*regexp.Regexp{
	"uuid":  regexp.MustCompile(`^(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`),
	"ip":    regexp.MustCompile(`^(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?`),
	"email": regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`),
	"date":  regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`),
}

var minuteTimeRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}`)

// numLen and hexLen measure the two commonest kinds without a regex.
func numLen(s string) int {
	n := 0
	for n < len(s) && isDigit(s[n]) {
		n++
	}
	if n > 0 && n+1 < len(s) && s[n] == '.' && isDigit(s[n+1]) {
		n++
		for n < len(s) && isDigit(s[n]) {
			n++
		}
	}
	return n
}

// timeLen measures a time as maskTimes finds it: an optional date, then
// a clock time.
func timeLen(s string) int {
	i := 0
	if len(s) >= 19 && isDateEnd(s, 11) {
		i = 11
	}
	if i+8 > len(s) || !isClock(s, i) {
		return 0
	}
	return clockEnd(s, i)
}

func hexLen(s string) int {
	n := 0
	if len(s) > 2 && s[0] == '0' && s[1] == 'x' {
		n = 2
	}
	for n < len(s) && (isDigit(s[n]) || (s[n] >= 'a' && s[n] <= 'f') || (s[n] >= 'A' && s[n] <= 'F')) {
		n++
	}
	return n
}

// Values recovers what each placeholder in masked stands for, by walking
// original and masked side by side: everything outside placeholders is
// the same in both. It returns nil if the two don't line up.
func Values(original, masked string) []Value {
	if strings.IndexByte(masked, '<') < 0 {
		return nil
	}
	var out []Value
	o := 0 // position in original
	for m := 0; m < len(masked); {
		kind, n := placeholderAt(masked, m)
		if n == 0 {
			if o >= len(original) || original[o] != masked[m] {
				return nil
			}
			o++
			m++
			continue
		}
		length := valueLen(kind, original[o:], masked[m+n:])
		if length <= 0 {
			return nil
		}
		v := Value{Kind: kind, At: m}
		if kind != "secret" && kind != "card" {
			v.Text = original[o : o+length]
		}
		out = append(out, v)
		o += length
		m += n
	}
	if o != len(original) {
		return nil
	}
	return out
}

// valueLen measures the value of a kind at the start of rest; maskedAfter
// is the masked text after the placeholder. It returns 0 or less when no
// value of that kind is there.
func valueLen(kind, rest, maskedAfter string) int {
	switch kind {
	case "num":
		return numLen(rest)
	case "hex":
		return hexLen(rest)
	case "time":
		if n := timeLen(rest); n > 0 {
			return n
		}
		return len(minuteTimeRe.FindString(rest))
	case "secret", "card":
		// Any shape: up to the text that follows the placeholder.
		return untilNext(rest, maskedAfter)
	}
	loc := valueAt[kind].FindStringIndex(rest)
	if loc == nil {
		return 0
	}
	return loc[1]
}

// placeholderAt reports the placeholder starting at masked[i], if any.
func placeholderAt(masked string, i int) (string, int) {
	if masked[i] != '<' {
		return "", 0
	}
	for _, k := range kinds {
		if strings.HasPrefix(masked[i+1:], k+">") {
			return k, len(k) + 2
		}
	}
	return "", 0
}

// untilNext returns how much of rest comes before the literal text that
// follows a placeholder in the masked line, or -1.
func untilNext(rest, maskedAfter string) int {
	lit := maskedAfter
	if i := strings.IndexByte(lit, '<'); i >= 0 {
		lit = lit[:i]
	}
	if lit == "" {
		if maskedAfter == "" {
			return len(rest)
		}
		return -1
	}
	return strings.Index(rest, lit)
}
