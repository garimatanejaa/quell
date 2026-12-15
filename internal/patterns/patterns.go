// Package patterns ties the pieces together: it masks each record, groups
// it with Drain, and keeps what Quell reports about every pattern.
package patterns

import (
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/mask"
)

// Pattern is one group of log lines that share a template.
type Pattern struct {
	ID       int            `json:"id"`
	Template string         `json:"template"`
	Count    int            `json:"count"`
	Level    string         `json:"level,omitempty"`
	Levels   map[string]int `json:"levels,omitempty"`
	IsError  bool           `json:"is_error"`
	First    int            `json:"first_line"`
	Last     int            `json:"last_line"`
	// FirstSeen and LastSeen are when the earliest and latest line of this
	// pattern happened: the time written in the line, or when Quell read
	// it if the line has none.
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Service is the service that writes this pattern, when the logs name
	// one. Each service's lines are grouped apart, so two services never
	// share a pattern.
	Service string `json:"service,omitempty"`
	// Source is where the first line came from, such as a file path.
	Source string `json:"source,omitempty"`
	// Logger is the logger that wrote the first line, when the log format
	// names one (such as a Java class). It points at the code.
	Logger string `json:"logger,omitempty"`
	Sample string `json:"sample"`
	// Slots count the values behind the pattern's placeholders.
	Slots []Slot `json:"slots,omitempty"`
	// Traces is how many distinct requests (trace IDs) this pattern was
	// seen in, for lines that carry a trace ID.
	Traces int `json:"traces,omitempty"`
	// Next counts which pattern came right after this one in the same
	// request (or, without trace IDs, the same source), by pattern ID.
	Next    map[int]int `json:"next,omitempty"`
	cluster *drain.Cluster
}

// Analyzer collects patterns from records.
type Analyzer struct {
	cfg drain.Config
	// One parser per service, sharing one ID space.
	parsers map[string]*drain.Parser
	nextID  int
	byID    map[int]*Pattern
	total   int
	// Recent requests, to count each pattern once per request and to see
	// which pattern follows which. Two generations bound the memory.
	traceCur, tracePrev map[string]*traceState
	lastBySource        map[string]int
	// Now returns the current time; tests replace it.
	Now func() time.Time
}

// New returns an empty Analyzer.
func New(cfg drain.Config) *Analyzer {
	return &Analyzer{cfg: cfg, parsers: map[string]*drain.Parser{}, byID: map[int]*Pattern{}, Now: time.Now,
		traceCur: map[string]*traceState{}, tracePrev: map[string]*traceState{}, lastBySource: map[string]int{}}
}

// parser returns the parser for a service's lines.
func (a *Analyzer) parser(service string) *drain.Parser {
	p, ok := a.parsers[service]
	if !ok {
		p = drain.New(a.cfg)
		p.ShareIDs(&a.nextID)
		a.parsers[service] = p
	}
	return p
}

type traceState struct {
	last int
	seen map[int]bool
}

// traceWindow is how many requests one generation remembers.
const traceWindow = 20000

// maxNext caps how many different followers a pattern keeps.
const maxNext = 10

func (a *Analyzer) trace(id string) *traceState {
	if t, ok := a.traceCur[id]; ok {
		return t
	}
	t, ok := a.tracePrev[id]
	if !ok {
		t = &traceState{seen: map[int]bool{}}
	}
	if len(a.traceCur) >= traceWindow {
		a.tracePrev, a.traceCur = a.traceCur, map[string]*traceState{}
	}
	a.traceCur[id] = t
	return t
}

// follow records that pattern p came after the previous line's pattern
// in the same request or source.
func (a *Analyzer) follow(p *Pattern, r ingest.Record) {
	prev := 0
	if r.TraceID != "" {
		t := a.trace(r.TraceID)
		if !t.seen[p.ID] {
			t.seen[p.ID] = true
			p.Traces++
		}
		prev, t.last = t.last, p.ID
	} else {
		key := r.Source + "\x00" + r.Service
		prev, a.lastBySource[key] = a.lastBySource[key], p.ID
	}
	if q := a.byID[prev]; q != nil {
		if q.Next == nil {
			q.Next = map[int]int{}
		}
		if _, ok := q.Next[p.ID]; ok || len(q.Next) < maxNext {
			q.Next[p.ID]++
		}
	}
}

// Restore puts back a pattern saved earlier, before any new lines are
// added, so counts and IDs carry on across restarts.
func (a *Analyzer) Restore(p Pattern) {
	c := a.parser(p.Service).Restore(p.ID, p.Template, p.Count)
	cp := p
	if cp.Levels == nil {
		cp.Levels = map[string]int{}
	}
	cp.Slots = copySlots(p.Slots)
	cp.Next = copyNext(p.Next)
	cp.cluster = c
	a.byID[p.ID] = &cp
}

var errorWords = regexp.MustCompile(`(?i)\b(error|exception|panic|fatal|failed|failure|traceback|unhandled)\b`)

// When is the time Observe gives r: the time in the line, or the current
// time when the line has none.
func (a *Analyzer) When(r ingest.Record) time.Time {
	if !r.Time.IsZero() {
		return r.Time
	}
	return a.Now()
}

// Add records one log event.
func (a *Analyzer) Add(r ingest.Record) { a.Observe(r) }

// prepared is the part of handling a record that needs no shared state,
// so it can run on many cores at once.
type prepared struct {
	masked, rest string
	values       []mask.Value
}

func prepare(r ingest.Record) prepared {
	masked := mask.Line(r.Message)
	return prepared{masked: masked, rest: stripPrefix(masked), values: mask.Values(r.Message, masked)}
}

// Observe records one log event and returns its pattern. The second
// result is true when the event started a new pattern.
func (a *Analyzer) Observe(r ingest.Record) (*Pattern, bool) {
	return a.apply(r, prepare(r))
}

// batchSize is how many records AddAll prepares at once.
const batchSize = 4096

// AddAll records many events, masking them on all CPU cores, and returns
// each one's pattern. The result is the same as calling Observe on each
// in order.
func (a *Analyzer) AddAll(rs []ingest.Record) []*Pattern {
	out := make([]*Pattern, len(rs))
	workers := runtime.GOMAXPROCS(0)
	if workers < 2 || len(rs) < 256 {
		for i, r := range rs {
			out[i], _ = a.Observe(r)
		}
		return out
	}
	prep := make([]prepared, len(rs))
	var wg sync.WaitGroup
	chunk := (len(rs) + workers - 1) / workers
	for lo := 0; lo < len(rs); lo += chunk {
		hi := min(lo+chunk, len(rs))
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				prep[i] = prepare(rs[i])
			}
		}(lo, hi)
	}
	wg.Wait()
	for i, r := range rs {
		out[i], _ = a.apply(r, prep[i])
	}
	return out
}

// Batch collects records and adds them in batches with AddAll. Call
// Flush at the end.
type Batch struct {
	a   *Analyzer
	buf []ingest.Record
}

// NewBatch returns a Batch adding to a.
func (a *Analyzer) NewBatch() *Batch { return &Batch{a: a} }

// Add queues a record.
func (b *Batch) Add(r ingest.Record) {
	b.buf = append(b.buf, r)
	if len(b.buf) >= batchSize {
		b.Flush()
	}
}

// Flush adds the queued records.
func (b *Batch) Flush() {
	b.a.AddAll(b.buf)
	b.buf = b.buf[:0]
}

func (a *Analyzer) apply(r ingest.Record, pr prepared) (*Pattern, bool) {
	a.total++
	now := a.When(r)
	c, _ := a.parser(r.Service).Add(pr.rest)
	p, ok := a.byID[c.ID]
	if !ok {
		p = &Pattern{ID: c.ID, Levels: map[string]int{}, First: r.Line, FirstSeen: now, Service: r.Service,
			Source: r.Source, Logger: r.Logger, Sample: mask.Secrets(r.Raw), cluster: c}
		a.byID[c.ID] = p
	}
	p.Count = c.Count
	p.Last = r.Line
	if now.After(p.LastSeen) {
		p.LastSeen = now
	}
	if now.Before(p.FirstSeen) {
		p.FirstSeen = now
	}
	p.observeValues(pr.values, pr.masked, pr.rest)
	a.follow(p, r)
	if r.Level != "" {
		p.Levels[r.Level]++
	}
	if r.Level == "ERROR" || r.Level == "FATAL" || (r.Level == "" && errorWords.MatchString(r.Message)) {
		p.IsError = true
	}
	if !ok {
		p.sync()
	}
	return p, !ok
}

// sync fills in the fields worked out from the counts.
func (p *Pattern) sync() {
	p.Template = p.cluster.Template()
	p.Level = mostCommon(p.Levels)
}

// Snapshot returns an up-to-date copy of p, safe to keep or save.
func (a *Analyzer) Snapshot(p *Pattern) Pattern {
	p.sync()
	cp := *p
	cp.Levels = make(map[string]int, len(p.Levels))
	for k, v := range p.Levels {
		cp.Levels[k] = v
	}
	cp.Slots = copySlots(p.Slots)
	cp.Next = copyNext(p.Next)
	cp.cluster = nil
	return cp
}

// Total is the number of records added.
func (a *Analyzer) Total() int { return a.total }

// Patterns returns every pattern, largest first, with templates and
// levels filled in.
func (a *Analyzer) Patterns() []*Pattern {
	out := make([]*Pattern, 0, len(a.byID))
	for _, p := range a.byID {
		p.sync()
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// stripPrefix drops what most log lines start with: timestamps, process
// and thread IDs, and a level word. Quell shows the level in its own
// column, so templates read better without them. A thread ID left in
// front would also cost Drain one of the two tokens it routes on, so
// different messages from the same logger would merge.
func stripPrefix(s string) string {
	rest := strings.TrimLeft(s, " \t")
	sawHeader, sawLevel := false, false
	for {
		tok, after, _ := strings.Cut(rest, " ")
		t := strings.Trim(tok, "[]():,")
		switch {
		case t == "<time>":
			sawHeader = true
		case sawHeader && (t == "-" || isThread(tok)) || sawHeader && !sawLevel && t == "<num>":
			// A separator or bracketed thread ID after the timestamp or
			// level, or a bare process ID between timestamp and level (a
			// bare number after the level starts the message).
		case !sawLevel && levelWords[strings.ToUpper(t)] && t == strings.ToUpper(t):
			sawHeader, sawLevel = true, true
		default:
			if rest == "" {
				return s
			}
			return rest
		}
		rest = strings.TrimLeft(after, " \t")
	}
}

// isThread reports whether tok is a bracketed thread name with a number
// in it, such as [12], [worker-3] or [http-nio-8080-exec-1] once masked.
func isThread(tok string) bool {
	return len(tok) > 2 && tok[0] == '[' && tok[len(tok)-1] == ']' && strings.Contains(tok, "<num>")
}

var levelWords = map[string]bool{"FATAL": true, "PANIC": true, "CRITICAL": true, "CRIT": true,
	"ERROR": true, "ERR": true, "WARNING": true, "WARN": true, "INFO": true, "DEBUG": true, "TRACE": true}

func copyNext(m map[int]int) map[int]int {
	if m == nil {
		return nil
	}
	out := make(map[int]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// severity orders levels so ties pick the more severe one.
var severity = map[string]int{"TRACE": 0, "DEBUG": 1, "INFO": 2, "WARN": 3, "ERROR": 4, "FATAL": 5}

func mostCommon(m map[string]int) string {
	best, bestN := "", 0
	for l, n := range m {
		if n > bestN || (n == bestN && severity[l] > severity[best]) {
			best, bestN = l, n
		}
	}
	return best
}
