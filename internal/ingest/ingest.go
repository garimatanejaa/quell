// Package ingest turns a stream of raw log lines into records: one record
// per log event, with multi-line stack traces joined, JSON lines unpacked
// and the level detected.
package ingest

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"strings"
)

// Record is one log event.
type Record struct {
	// Message is the text Quell groups on. For JSON lines it is the
	// message field; otherwise the whole first line.
	Message string
	// Raw is the full event as read, continuation lines included.
	Raw string
	// Level is ERROR, WARN, INFO, DEBUG, TRACE, FATAL, or "" when unknown.
	Level string
	// Line is the 1-based line number where the event starts.
	Line int
}

// MaxLineBytes is the longest single line Quell reads; longer lines are cut.
const MaxLineBytes = 1 << 20

var messageKeys = []string{"msg", "message", "log", "event", "text"}
var levelKeys = []string{"level", "lvl", "severity", "log.level", "levelname"}

// Continuation lines belong to the event above them: indented lines and
// common stack-trace lines in Java, Python, Go, Node and Rust.
var continuationRe = regexp.MustCompile(`^(?:\s+\S|Caused by:|\.\.\. \d+ more|Traceback \(most recent call last\):|stack backtrace:|(?:[a-z][\w$]*\.)+[A-Z][\w$]*(?:Exception|Error|Throwable)\b)`)

// isContinuation checks cheap signs first, so the regex only runs on
// lines that could be part of a stack trace.
func isContinuation(line string) bool {
	if line == "" {
		return false
	}
	switch c := line[0]; {
	case c == ' ' || c == '\t':
		return continuationRe.MatchString(line)
	case c == 'C' || c == '.' || c == 'T':
		return continuationRe.MatchString(line)
	case c >= 'a' && c <= 'z':
		if strings.Contains(line, "Exception") || strings.Contains(line, "Error") || strings.Contains(line, "Throwable") {
			return continuationRe.MatchString(line)
		}
	}
	return false
}

// The last line of a Python traceback names the exception without
// indentation, e.g. "ValueError: bad input".
// Go panics: "panic: ..." or "fatal error: ...", a blank line, then
// goroutine headers and unindented function lines.
var (
	goTraceStartRe = regexp.MustCompile(`^(?:panic: |fatal error: |goroutine \d+ \[)`)
	goTraceLineRe  = regexp.MustCompile(`^(?:goroutine \d+ \[|created by |[\w./*()\[\]-]+\(.*\)$)`)
)

var pythonExceptionRe = regexp.MustCompile(`^[A-Za-z_][\w.]*(?:Error|Exception|Interrupt|Exit|Warning)\b`)

// Read calls fn for each record in r, in order. It stops at the first
// error from r and returns it; io.EOF is not an error.
func Read(r io.Reader, fn func(Record)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), MaxLineBytes)

	var cur *Record
	var raw strings.Builder
	inPyTrace, inGoTrace := false, false
	flush := func() {
		if cur == nil {
			return
		}
		cur.Raw = raw.String()
		fn(*cur)
		cur = nil
		raw.Reset()
	}

	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		if cur != nil && inGoTrace && (strings.TrimSpace(line) == "" || goTraceLineRe.MatchString(line)) {
			if strings.TrimSpace(line) != "" {
				raw.WriteByte('\n')
				raw.WriteString(line)
			}
			continue
		}
		if cur != nil && isContinuation(line) {
			if strings.HasPrefix(line, "Traceback (most recent call last):") {
				inPyTrace = true
			}
			raw.WriteByte('\n')
			raw.WriteString(line)
			continue
		}
		if cur != nil && inPyTrace && pythonExceptionRe.MatchString(line) {
			raw.WriteByte('\n')
			raw.WriteString(line)
			inPyTrace = false
			continue
		}
		inPyTrace = strings.HasPrefix(line, "Traceback (most recent call last):")
		inGoTrace = goTraceStartRe.MatchString(line)
		flush()
		if strings.TrimSpace(line) == "" {
			continue
		}
		rec := parse(line)
		rec.Line = n
		cur = &rec
		raw.WriteString(line)
	}
	flush()
	return sc.Err()
}

// parse reads one first line: a JSON object or plain text.
func parse(line string) Record {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(t), &obj); err == nil {
			msg := firstString(obj, messageKeys)
			if msg == "" {
				msg = t
			}
			lvl := levelField(obj)
			if lvl == "" {
				lvl = detectLevel(msg)
			}
			return Record{Message: msg, Level: lvl}
		}
	}
	return Record{Message: line, Level: detectLevel(line)}
}

func firstString(obj map[string]any, keys []string) string {
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// levelField reads the level from a JSON object, as a word or as a
// number (pino and bunyan: 10 trace ... 60 fatal).
func levelField(obj map[string]any) string {
	for _, k := range levelKeys {
		switch v := obj[k].(type) {
		case string:
			if l := normLevel(v); l != "" {
				return l
			}
		case float64:
			if l := numericLevel(v); l != "" {
				return l
			}
		}
	}
	return ""
}

func numericLevel(n float64) string {
	switch {
	case n >= 60:
		return "FATAL"
	case n >= 50:
		return "ERROR"
	case n >= 40:
		return "WARN"
	case n >= 30:
		return "INFO"
	case n >= 20:
		return "DEBUG"
	case n >= 10:
		return "TRACE"
	}
	return ""
}

// levelScanBytes is how far into a plain-text line Quell looks for a level.
const levelScanBytes = 160

// detectLevel finds a level word near the start of a plain-text line.
// Upper-case words count anywhere in that span ("ERROR", "[WARN]");
// other cases only inside brackets or after "level=" ("[info]",
// "level=debug"), so ordinary words like "error" in a message don't.
func detectLevel(s string) string {
	if len(s) > levelScanBytes {
		s = s[:levelScanBytes]
	}
	for i := 0; i < len(s); {
		if !isLetter(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isLetter(s[j]) {
			j++
		}
		w := s[i:j]
		if len(w) >= 3 && len(w) <= 8 && boundary(s, i-1) && boundary(s, j) {
			if l := normLevel(w); l != "" {
				if isUpper(w) || (i > 0 && s[i-1] == '[') || strings.HasSuffix(strings.ToLower(s[:i]), "level=") {
					return l
				}
			}
		}
		i = j
	}
	return ""
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func isUpper(w string) bool {
	for i := 0; i < len(w); i++ {
		if w[i] < 'A' || w[i] > 'Z' {
			return false
		}
	}
	return true
}

// boundary reports whether position i (which may be out of range) is the
// edge of a level word.
func boundary(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return true
	}
	switch s[i] {
	case ' ', '\t', '[', ']', '(', ')', '|', ':', '=', '"', ',':
		return true
	}
	return false
}

func normLevel(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "FATAL", "PANIC", "CRITICAL", "CRIT":
		return "FATAL"
	case "ERROR", "ERR":
		return "ERROR"
	case "WARNING", "WARN":
		return "WARN"
	case "INFO":
		return "INFO"
	case "DEBUG":
		return "DEBUG"
	case "TRACE":
		return "TRACE"
	}
	return ""
}
