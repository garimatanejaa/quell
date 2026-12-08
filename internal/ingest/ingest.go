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
	"time"
)

// Record is one log event.
type Record struct {
	// Message is the text Quell groups on: the first line's message,
	// without color codes, container prefix or log-format header. For
	// JSON lines it is the message field.
	Message string
	// Logger is the logger name from the line's header, such as
	// "booking.service.SlotAdapter", when the line has one.
	Logger string
	// TraceID ties together the lines of one request, when the line
	// carries one (trace_id=..., or a JSON trace field).
	TraceID string
	// Raw is the full event, continuation lines included, without color
	// codes. For JSON lines it holds the message fields.
	Raw string
	// Level is ERROR, WARN, INFO, DEBUG, TRACE, FATAL, or "" when unknown.
	Level string
	// Line is the 1-based line number where the event starts.
	Line int
	// Source is where the event came from, such as a file path. Read
	// leaves it empty; callers that read several sources set it.
	Source string
	// Time is when the event happened, read from the line itself (a
	// timestamp at the start, or a JSON field such as time or ts). It is
	// the zero Time when the line has none.
	Time time.Time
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

// Go panics: "panic: ..." or "fatal error: ...", a blank line, then
// goroutine headers and unindented function lines.
var (
	goTraceStartRe = regexp.MustCompile(`^(?:panic: |fatal error: |goroutine \d+ \[)`)
	goTraceLineRe  = regexp.MustCompile(`^(?:goroutine \d+ \[|created by |[\w./*()\[\]-]+\(.*\)$)`)
)

// The last line of a Python traceback names the exception without
// indentation, e.g. "ValueError: bad input".
var pythonExceptionRe = regexp.MustCompile(`^[A-Za-z_][\w.]*(?:Error|Exception|Interrupt|Exit|Warning)\b`)

// Joiner turns lines into records one line at a time. It holds the
// current record until a line arrives that starts the next one, so a
// stack trace stays attached to its log line. Call Flush when no more
// lines are coming soon (end of input, or the file went quiet).
type Joiner struct {
	emit                 func(Record)
	cur                  *Record
	raw                  strings.Builder
	inPyTrace, inGoTrace bool
	n                    int
}

// NewJoiner returns a Joiner that passes each finished record to emit.
func NewJoiner(emit func(Record)) *Joiner { return &Joiner{emit: emit} }

// SkipLines tells the Joiner that n lines came before the first one it
// will be given, so line numbers stay right when reading resumes.
func (j *Joiner) SkipLines(n int) { j.n += n }

// Lines is the number of lines pushed so far, skipped ones included.
func (j *Joiner) Lines() int { return j.n }

// Push adds the next line, without its line ending.
func (j *Joiner) Push(line string) {
	j.n++
	u := unwrap(strings.TrimRight(line, "\r"))
	text := u.text
	if j.cur != nil {
		blank := strings.TrimSpace(text) == ""
		switch {
		case j.inGoTrace && (blank || goTraceLineRe.MatchString(text)):
			if !blank {
				j.add(text)
			}
			return
		case isContinuation(text):
			if strings.HasPrefix(text, "Traceback (most recent call last):") {
				j.inPyTrace = true
			}
			j.add(text)
			return
		case j.inPyTrace && pythonExceptionRe.MatchString(text):
			j.add(text)
			j.inPyTrace = false
			return
		}
	}
	j.Flush()
	if strings.TrimSpace(text) == "" {
		return
	}
	j.inPyTrace = strings.HasPrefix(text, "Traceback (most recent call last):")
	j.inGoTrace = goTraceStartRe.MatchString(text)
	rec := u.record()
	rec.Line = j.n
	j.cur = &rec
	j.raw.WriteString(text)
}

func (j *Joiner) add(line string) {
	j.raw.WriteByte('\n')
	j.raw.WriteString(line)
}

// Flush emits the record being held, if any.
func (j *Joiner) Flush() {
	if j.cur == nil {
		return
	}
	j.cur.Raw = j.raw.String()
	j.emit(*j.cur)
	j.cur = nil
	j.raw.Reset()
	j.inPyTrace, j.inGoTrace = false, false
}

// Pending reports whether a record is being held.
func (j *Joiner) Pending() bool { return j.cur != nil }

// Read calls fn for each record in r, in order. It stops at the first
// error from r and returns it; io.EOF is not an error.
func Read(r io.Reader, fn func(Record)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), MaxLineBytes)
	j := NewJoiner(fn)
	for sc.Scan() {
		j.Push(sc.Text())
	}
	j.Flush()
	return sc.Err()
}

// unwrapped is one line with its wrappers taken off.
type unwrapped struct {
	// text is the line's text: for a JSON line its message field;
	// without color codes or container-runtime prefix either way.
	text string
	// obj is the parsed JSON object, for JSON lines.
	obj map[string]any
	// stamp is the container runtime's timestamp, if there was one.
	stamp string
}

func unwrap(line string) unwrapped {
	var u unwrapped
	text := line
	if t := strings.TrimSpace(line); strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(t), &obj); err == nil {
			u.obj = obj
			if text = firstString(obj, messageKeys); text == "" {
				text = t
			}
		}
	}
	u.text, u.stamp = stripCRI(stripANSI(text))
	return u
}

// record builds the record for a line that starts an event.
func (u unwrapped) record() Record {
	r := Record{Message: u.text}
	if u.obj != nil {
		r.Level = levelField(u.obj)
		r.Time = jsonTime(u.obj)
		r.Logger = firstString(u.obj, loggerKeys)
		r.TraceID = firstString(u.obj, traceKeys)
	}
	if r.TraceID == "" {
		r.TraceID = findTraceID(u.text)
	}
	if r.Level == "" {
		r.Level = detectLevel(u.text)
	}
	if r.Time.IsZero() && u.stamp != "" {
		r.Time = findTime(u.stamp)
	}
	if r.Time.IsZero() {
		r.Time = findTime(u.text)
	}
	if logger, msg, ok := splitHeader(u.text); ok {
		r.Message = msg
		if r.Logger == "" {
			r.Logger = logger
		}
	}
	return r
}

// parse reads one line that starts an event.
func parse(line string) Record { return unwrap(line).record() }

var loggerKeys = []string{"logger", "logger_name", "loggerName", "name", "module"}

var traceKeys = []string{"trace_id", "traceId", "traceID", "trace.id", "dd.trace_id", "request_id", "requestId"}

// traceRe finds a trace or request ID written into the text, such as
// "trace_id=22161c31..." or "traceId: 4bf92f35...".
var traceRe = regexp.MustCompile(`(?i)\b(?:trace[_.-]?id|request[_.-]?id|x-request-id)["']?\s*[=:]\s*["']?([0-9A-Za-z-]{8,64})`)

func findTraceID(s string) string {
	if !strings.Contains(s, "race") && !strings.Contains(s, "equest") && !strings.Contains(s, "RACE") && !strings.Contains(s, "EQUEST") {
		return ""
	}
	if m := traceRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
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
const levelScanBytes = 320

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
