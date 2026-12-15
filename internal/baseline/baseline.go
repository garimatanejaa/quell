// Package baseline catches noisy log lines before they ship. It saves the
// log patterns of a known-good run (such as the test suite on main) to a
// small JSON file that lives in the repository, and compares a later run
// (a pull request's tests) with it: a quiet line that is new and written
// many times, or that repeats or loops, or a known line now written far
// more often, is reported.
package baseline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// DefaultPath is where quell check keeps the baseline, relative to the
// folder it runs in (usually the repository root).
const DefaultPath = "quell-baseline.json"

// formatVersion is written into every baseline, so a later Quell can tell
// an older file apart.
const formatVersion = 1

// Entry is one pattern of the baseline run.
type Entry struct {
	Service  string `json:"service,omitempty"`
	Level    string `json:"level,omitempty"`
	Count    int    `json:"count"`
	Template string `json:"template"`
}

// File is a saved baseline.
type File struct {
	Version  int     `json:"quell_baseline"`
	Lines    int     `json:"lines"`
	Patterns []Entry `json:"patterns"`
}

// FromPatterns makes a baseline from a run's patterns, in a stable order
// (by service, then most lines first), so the file diffs cleanly when it
// is updated.
func FromPatterns(ps []*patterns.Pattern) File {
	f := File{Version: formatVersion, Patterns: make([]Entry, 0, len(ps))}
	for _, p := range ps {
		f.Lines += p.Count
		f.Patterns = append(f.Patterns, Entry{Service: p.Service, Level: p.Level, Count: p.Count, Template: p.Template})
	}
	sort.SliceStable(f.Patterns, func(i, j int) bool {
		a, b := f.Patterns[i], f.Patterns[j]
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Template < b.Template
	})
	return f
}

// Load reads a baseline saved by Save.
func Load(path string) (File, error) {
	var f File
	data, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, fmt.Errorf("%s is not a quell baseline: %w", path, err)
	}
	if f.Version == 0 {
		return f, fmt.Errorf("%s is not a quell baseline (no quell_baseline field)", path)
	}
	if f.Version > formatVersion {
		return f, fmt.Errorf("%s was written by a newer quell (format %d); upgrade quell", path, f.Version)
	}
	return f, nil
}

// Save writes the baseline as indented JSON, replacing the file in one
// step so a reader never sees half of it.
func (f File) Save(path string) error {
	// Templates hold <num> and the like, so keep < and > readable.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		return err
	}
	data := buf.Bytes()
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Options sets what counts as noisy. Use DefaultOptions and change what
// you need.
type Options struct {
	// MaxAdded is the most lines one log line may add to the run: a new
	// line written more often than this, or a known line written this
	// many more times than in the baseline (and Growth times as often),
	// is reported.
	MaxAdded int
	// Growth is how many times as often as in the baseline a known line
	// must be written to be reported. Zero turns the growth check off.
	Growth float64
	// SimThreshold is the share of tokens (0 to 1) two patterns must
	// share to be the same line. Use the threshold the run was grouped
	// with.
	SimThreshold float64
	// Ignore skips patterns whose template matches any of these, such as
	// a test runner's own lines.
	Ignore []*regexp.Regexp
}

// GoTestLines matches what `go test -v` prints around tests (=== RUN,
// --- PASS, ok <package>), which grows with every test added.
var GoTestLines = regexp.MustCompile(`^(=== (RUN|PAUSE|CONT|NAME)\b|--- (PASS|FAIL|SKIP): |PASS$|FAIL$|ok |FAIL |\? )`)

// DefaultOptions reports a new line written more than 20 times, a known
// line written twice as often and 20 more times, and skips go test's own
// lines.
func DefaultOptions() Options {
	return Options{MaxAdded: 20, Growth: 2, SimThreshold: drain.DefaultConfig().SimThreshold, Ignore: []*regexp.Regexp{GoTestLines}}
}

// Kind names what changed about a line.
type Kind string

const (
	// New: the line isn't in the baseline.
	New Kind = "new"
	// Grown: the line is in the baseline, but is now written far more often.
	Grown Kind = "grown"
)

// Change is one log line that makes the run noisier than its baseline.
type Change struct {
	Kind    Kind              `json:"kind"`
	Pattern *patterns.Pattern `json:"-"`
	// Template and Count describe the line in this run.
	Service  string `json:"service,omitempty"`
	Level    string `json:"level,omitempty"`
	Template string `json:"template"`
	Count    int    `json:"count"`
	// Was is how many times the baseline wrote it (zero for a new line).
	Was int `json:"was"`
	// Added is how many more lines this run has because of it.
	Added int `json:"added"`
	// Why says what makes it noisy; Fix what to do about it.
	Why string `json:"why"`
	Fix string `json:"fix"`
}

// Result compares one run with its baseline.
type Result struct {
	Lines        int `json:"lines"`
	Patterns     int `json:"patterns"`
	BaseLines    int `json:"baseline_lines"`
	BasePatterns int `json:"baseline_patterns"`
	// Changes are the noisy lines, most lines added first. The check
	// fails when there are any.
	Changes []Change `json:"changes"`
	// NewQuiet counts new lines written MaxAdded times or fewer, which
	// pass; NewLoud counts new warning and error lines, which aren't
	// judged (tests log errors on purpose).
	NewQuiet int `json:"new_ok"`
	NewLoud  int `json:"new_warnings_errors"`
	// Ignored counts lines skipped by Options.Ignore.
	Ignored int `json:"ignored_lines"`
}

// Failed reports whether the run is noisier than the baseline allows.
func (r Result) Failed() bool { return len(r.Changes) > 0 }

// Compare checks a run's patterns against a baseline.
func Compare(run []*patterns.Pattern, base File, opt Options) Result {
	res := Result{BaseLines: base.Lines, BasePatterns: len(base.Patterns)}
	if opt.SimThreshold <= 0 {
		opt.SimThreshold = drain.DefaultConfig().SimThreshold
	}
	ix := newIndex(base.Patterns, opt.Ignore, opt.SimThreshold)

	var kept []*patterns.Pattern
	for _, p := range run {
		if Ignored(p.Template, opt.Ignore) {
			res.Ignored += p.Count
			continue
		}
		kept = append(kept, p)
		res.Lines += p.Count
	}
	res.Patterns = len(kept)

	// What noise analysis says about each line of this run, for the lines
	// that repeat the line before them or loop within a request.
	found := map[int]noise.Finding{}
	for _, f := range noise.Analyze(kept, noise.Options{}).Findings {
		if f.Kind == noise.ConstantField {
			continue
		}
		for _, p := range f.Patterns {
			if _, ok := found[p.ID]; !ok {
				found[p.ID] = f
			}
		}
	}

	// Several patterns of this run can fall under one baseline pattern
	// (Drain splits lines a little differently from run to run), so known
	// lines are added up per baseline pattern before comparing counts.
	type known struct {
		entry *Entry
		count int
		top   *patterns.Pattern
	}
	byEntry := map[*Entry]*known{}
	var order []*Entry
	for _, p := range kept {
		if e := ix.match(p); e != nil {
			k := byEntry[e]
			if k == nil {
				k = &known{entry: e}
				byEntry[e] = k
				order = append(order, e)
			}
			k.count += p.Count
			if k.top == nil || p.Count > k.top.Count {
				k.top = p
			}
			continue
		}
		if !quiet(p) {
			res.NewLoud++
			continue
		}
		f, noisy := found[p.ID]
		loops := noisy && (f.Kind == noise.Duplicate || f.Kind == noise.PerRequestLoop)
		if p.Count <= opt.MaxAdded && !loops {
			res.NewQuiet++
			continue
		}
		c := Change{Kind: New, Pattern: p, Service: p.Service, Level: p.Level, Template: p.Template, Count: p.Count, Added: p.Count,
			Why: fmt.Sprintf("It isn't in the baseline and was written %s times (the limit for a new line is %d).", commas(p.Count), opt.MaxAdded),
			Fix: "Remove it if nobody needs it, log once per request instead of once per item, or lower it to DEBUG."}
		if debug(p) {
			c.Fix = "Remove it if nobody needs it, or log once per request instead of once per item."
		}
		if noisy {
			if loops {
				c.Why = "It isn't in the baseline. " + f.Why
			} else {
				c.Why += " " + f.Why
			}
			if useFix(f, p) {
				c.Fix = f.Fix
			}
		}
		res.Changes = append(res.Changes, c)
	}

	if opt.Growth > 0 {
		for _, e := range order {
			k := byEntry[e]
			added := k.count - e.Count
			if added <= opt.MaxAdded || float64(k.count) < opt.Growth*float64(e.Count) || !quiet(k.top) {
				continue
			}
			c := Change{Kind: Grown, Pattern: k.top, Service: e.Service, Level: k.top.Level, Template: k.top.Template, Count: k.count, Was: e.Count, Added: added,
				Why: fmt.Sprintf("Written %s times, %.1f× the %s times in the baseline.", commas(k.count), float64(k.count)/float64(max(e.Count, 1)), commas(e.Count)),
				Fix: "Check whether a change now writes it inside a loop or on every call; if more tests explain it, update the baseline."}
			if f, ok := found[k.top.ID]; ok {
				c.Why += " " + f.Why
				if useFix(f, k.top) {
					c.Fix = f.Fix
				}
			}
			res.Changes = append(res.Changes, c)
		}
	}

	sort.SliceStable(res.Changes, func(i, j int) bool {
		if res.Changes[i].Added != res.Changes[j].Added {
			return res.Changes[i].Added > res.Changes[j].Added
		}
		return res.Changes[i].Template < res.Changes[j].Template
	})
	return res
}

// quiet reports whether a pattern is a plain (not warning or error) line,
// the only kind the check judges.
func quiet(p *patterns.Pattern) bool {
	if p.IsError || p.Level == "WARN" {
		return false
	}
	for lvl, n := range p.Levels {
		if n > 0 && (lvl == "WARN" || lvl == "ERROR" || lvl == "FATAL") {
			return false
		}
	}
	return true
}

func debug(p *patterns.Pattern) bool { return p.Level == "DEBUG" || p.Level == "TRACE" }

// useFix reports whether noise analysis's advice fits: telling a line
// that is already at DEBUG to move to DEBUG doesn't.
func useFix(f noise.Finding, p *patterns.Pattern) bool {
	return f.Kind != noise.HighVolume || !debug(p)
}

// Ignored reports whether a template matches any of the expressions.
func Ignored(template string, res []*regexp.Regexp) bool {
	for _, re := range res {
		if re.MatchString(template) {
			return true
		}
	}
	return false
}

// index finds the baseline pattern a run's pattern belongs to.
type index struct {
	threshold float64
	// By service and token count.
	groups map[string][]indexed
}

type indexed struct {
	entry  *Entry
	tokens []string
}

func key(service string, n int) string { return fmt.Sprintf("%s\x00%d", service, n) }

func newIndex(es []Entry, ignore []*regexp.Regexp, threshold float64) *index {
	ix := &index{threshold: threshold, groups: map[string][]indexed{}}
	for i := range es {
		e := &es[i]
		if Ignored(e.Template, ignore) {
			continue
		}
		t := tokens(e.Template)
		k := key(e.Service, len(t))
		ix.groups[k] = append(ix.groups[k], indexed{e, t})
	}
	return ix
}

// match returns the baseline pattern most like p, the way Drain would
// group them: the same service and number of tokens, the same first two
// words (where they aren't values), and at least the similarity threshold
// of tokens in common. It returns nil for a new line.
func (ix *index) match(p *patterns.Pattern) *Entry {
	t := tokens(p.Template)
	var best *Entry
	bestSim, bestWild := -1.0, 0
	for _, c := range ix.groups[key(p.Service, len(t))] {
		if !samePrefix(c.tokens, t) {
			continue
		}
		same, wild := 0, 0
		for i, tok := range c.tokens {
			if tok == drain.Wildcard {
				wild++
			}
			if tok == t[i] {
				same++
			}
		}
		sim := float64(same) / float64(len(t))
		if sim > bestSim || (sim == bestSim && wild < bestWild) {
			best, bestSim, bestWild = c.entry, sim, wild
		}
	}
	if best == nil || bestSim < ix.threshold {
		return nil
	}
	return best
}

func tokens(template string) []string {
	t := strings.Fields(template)
	if len(t) == 0 {
		return []string{""}
	}
	return t
}

// samePrefix mirrors how Drain routes a line by its first two tokens:
// tokens that hold values (digits, placeholders, <*>) route together.
func samePrefix(a, b []string) bool {
	for i := 0; i < 2 && i < len(a); i++ {
		ka, kb := routeKey(a[i]), routeKey(b[i])
		if ka != kb && ka != drain.Wildcard && kb != drain.Wildcard {
			return false
		}
	}
	return true
}

func routeKey(tok string) string {
	if strings.ContainsAny(tok, "0123456789") || (strings.HasPrefix(tok, "<") && strings.Contains(tok, ">")) {
		return drain.Wildcard
	}
	return tok
}

func commas(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
