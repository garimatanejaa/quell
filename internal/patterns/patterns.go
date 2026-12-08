// Package patterns ties the pieces together: it masks each record, groups
// it with Drain, and keeps what Quell reports about every pattern.
package patterns

import (
	"regexp"
	"sort"
	"strings"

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
	Sample   string         `json:"sample"`
	cluster  *drain.Cluster
}

// Analyzer collects patterns from records.
type Analyzer struct {
	parser *drain.Parser
	byID   map[int]*Pattern
	total  int
}

// New returns an empty Analyzer.
func New(cfg drain.Config) *Analyzer {
	return &Analyzer{parser: drain.New(cfg), byID: map[int]*Pattern{}}
}

var errorWords = regexp.MustCompile(`(?i)\b(error|exception|panic|fatal|failed|failure|traceback|unhandled)\b`)

// Add records one log event.
func (a *Analyzer) Add(r ingest.Record) {
	a.total++
	c, _ := a.parser.Add(stripPrefix(mask.Line(r.Message)))
	p, ok := a.byID[c.ID]
	if !ok {
		p = &Pattern{ID: c.ID, Levels: map[string]int{}, First: r.Line, Sample: mask.Secrets(r.Raw), cluster: c}
		a.byID[c.ID] = p
	}
	p.Count = c.Count
	p.Last = r.Line
	if r.Level != "" {
		p.Levels[r.Level]++
	}
	if r.Level == "ERROR" || r.Level == "FATAL" || (r.Level == "" && errorWords.MatchString(r.Message)) {
		p.IsError = true
	}
}

// Total is the number of records added.
func (a *Analyzer) Total() int { return a.total }

// Patterns returns every pattern, largest first, with templates and
// levels filled in.
func (a *Analyzer) Patterns() []*Pattern {
	out := make([]*Pattern, 0, len(a.byID))
	for _, p := range a.byID {
		p.Template = p.cluster.Template()
		p.Level = mostCommon(p.Levels)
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
// IDs and a level word. Quell shows the level in its own column, so
// templates read better without them.
func stripPrefix(s string) string {
	rest := strings.TrimLeft(s, " \t")
	sawTime := false
	for {
		tok, after, _ := strings.Cut(rest, " ")
		t := strings.Trim(tok, "[]():,")
		switch {
		case t == "<time>":
			sawTime = true
			rest = strings.TrimLeft(after, " \t")
			continue
		case sawTime && (t == "<num>" || t == "-"):
			// A process ID or separator after the timestamp.
			rest = strings.TrimLeft(after, " \t")
			continue
		case levelWords[strings.ToUpper(t)] && t == strings.ToUpper(t):
			rest = strings.TrimLeft(after, " \t")
		}
		break
	}
	if rest == "" {
		return s
	}
	return rest
}

var levelWords = map[string]bool{"FATAL": true, "PANIC": true, "CRITICAL": true, "CRIT": true,
	"ERROR": true, "ERR": true, "WARNING": true, "WARN": true, "INFO": true, "DEBUG": true, "TRACE": true}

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
