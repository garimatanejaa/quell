// Package noise finds log patterns that cost lines without telling anyone
// anything new, and says what to change: delete a duplicate, log once per
// request instead of in a loop, lower a chatty line to DEBUG, or drop a
// field that never changes.
//
// It works from pattern statistics only (counts, levels, values, which
// pattern follows which), so it runs on a log file or on what quell watch
// saved. Each finding estimates how many lines the change would save.
package noise

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/garimatanejaa/quell/internal/patterns"
)

// Kind names a type of noise.
type Kind string

const (
	// Duplicate: two patterns that always appear together, one right after
	// the other, saying the same thing twice.
	Duplicate Kind = "duplicate"
	// PerRequestLoop: a pattern written many times within one request,
	// usually from inside a loop.
	PerRequestLoop Kind = "loop"
	// HighVolume: one pattern makes up a large share of all lines.
	HighVolume Kind = "volume"
	// ConstantField: a field whose value never changes.
	ConstantField Kind = "constant"
)

// Finding is one suggested change.
type Finding struct {
	Kind Kind `json:"kind"`
	// Patterns are the patterns involved; the one to change comes first.
	Patterns []*patterns.Pattern `json:"-"`
	IDs      []int               `json:"pattern_ids"`
	// Service is the service whose code to change: the first pattern's.
	Service string `json:"service,omitempty"`
	// Save is how many lines (in the analysed logs) the change removes.
	Save int `json:"save_lines"`
	// SampleOneIn, on a high-volume line that carries values worth
	// keeping (IDs, amounts), suggests logging 1 in this many instead of
	// moving it to DEBUG. Save then counts the lines sampling drops.
	SampleOneIn int `json:"sample_one_in,omitempty"`
	// Why explains the finding in one sentence; Fix says what to do.
	Why string `json:"why"`
	Fix string `json:"fix"`
}

// Options tunes the thresholds. The zero value means the defaults.
type Options struct {
	// MinCount ignores patterns seen fewer times than this. Default 10.
	MinCount int
	// VolumeShare is the share of all lines above which a pattern counts
	// as high volume. Default 0.05 (5%).
	VolumeShare float64
	// SampleShare is the share of its service's lines a sampled pattern
	// is brought down to. Zero means 1%.
	SampleShare float64
	// LoopPerRequest is how many times per request a pattern must appear
	// to count as a loop. Default 3.
	LoopPerRequest float64
}

func (o Options) withDefaults() Options {
	if o.MinCount <= 0 {
		o.MinCount = 10
	}
	if o.SampleShare <= 0 {
		o.SampleShare = 0.01
	}
	if o.VolumeShare <= 0 {
		o.VolumeShare = 0.05
	}
	if o.LoopPerRequest <= 0 {
		o.LoopPerRequest = 3
	}
	return o
}

// Report is the result of an analysis.
type Report struct {
	Lines    int       `json:"lines"`
	Findings []Finding `json:"findings"`
	// Save is the total lines the findings would remove; each pattern's
	// lines are counted once even when several findings name it.
	Save int `json:"save_lines"`
	// Cut is the part of Save from removing duplicates and loop lines,
	// which loses no information; Demote is the part from moving
	// high-volume lines to DEBUG, which hides them in production.
	Cut    int `json:"cut_lines"`
	Demote int `json:"demote_lines"`
	// Services breaks the totals down by service, largest first, when the
	// logs come from more than one.
	Services []ServiceTotal `json:"services,omitempty"`
}

// ServiceTotal is one service's share of a report.
type ServiceTotal struct {
	Service string `json:"service"`
	Lines   int    `json:"lines"`
	Save    int    `json:"save_lines"`
	Cut     int    `json:"cut_lines"`
	Demote  int    `json:"demote_lines"`
}

// Analyze finds noise among ps. Each service is judged on its own lines,
// so a small service's chatty line isn't hidden by a big service's volume.
func Analyze(ps []*patterns.Pattern, opt Options) Report {
	opt = opt.withDefaults()
	total := 0
	byID := map[int]*patterns.Pattern{}
	perService := map[string]int{}
	for _, p := range ps {
		total += p.Count
		byID[p.ID] = p
		perService[p.Service] += p.Count
	}
	rep := Report{Lines: total}
	if total == 0 {
		return rep
	}

	// Only quiet lines are touched: a pattern with any warning or error
	// among its lines (a 502 grouped with the 201s) is left alone.
	quiet := func(p *patterns.Pattern) bool {
		if p.IsError || p.Level == "WARN" || p.Count < opt.MinCount {
			return false
		}
		for lvl, n := range p.Levels {
			if n > 0 && (lvl == "WARN" || lvl == "ERROR" || lvl == "FATAL") {
				return false
			}
		}
		return true
	}

	var fs []Finding
	paired := map[int]bool{}

	// Duplicates: A is followed by B nearly every time, and they occur
	// about equally often.
	for _, a := range ps {
		if !quiet(a) {
			continue
		}
		for bid, n := range a.Next {
			b := byID[bid]
			if b == nil || b == a || !quiet(b) || paired[a.ID] || paired[b.ID] {
				continue
			}
			lo, hi := minmax(a.Count, b.Count)
			// Same count, back to back, and mostly the same words: one
			// event said twice. (A request line and its response line
			// pair up too, but say different things.)
			if float64(n) >= 0.8*float64(lo) && float64(lo) >= 0.9*float64(hi) && overlap(a.Template, b.Template) >= 0.35 {
				paired[a.ID], paired[b.ID] = true, true
				// Suggest removing the later line; the first one usually
				// carries the context.
				f := Finding{
					Kind: Duplicate, Patterns: []*patterns.Pattern{b, a}, Save: b.Count,
					Why: fmt.Sprintf("These two lines appear together %d times, one right after the other.", n),
					Fix: "Keep one of them; move anything the second adds into the first.",
				}
				if a.Service != b.Service {
					// One request, two services: the caller logs it and
					// so does the service it called.
					f.Why = fmt.Sprintf("The same event is logged by %s and then by %s, in the same request, %d times.", name(a.Service), name(b.Service), n)
					f.Fix = fmt.Sprintf("Log it in one service only; usually keep it in %s, which did the work.", name(b.Service))
					f.Patterns = []*patterns.Pattern{a, b}
					f.Save = a.Count
				}
				fs = append(fs, f)
			}
		}
	}

	for _, p := range ps {
		if !quiet(p) {
			continue
		}
		// Loops: many lines per request.
		if p.Traces >= 5 {
			per := float64(p.Count) / float64(p.Traces)
			if per >= opt.LoopPerRequest {
				fs = append(fs, Finding{
					Kind: PerRequestLoop, Patterns: []*patterns.Pattern{p}, Save: p.Count - p.Traces,
					Why: fmt.Sprintf("Written %.1f times per request on average (%d lines across %d requests), likely inside a loop.", per, p.Count, p.Traces),
					Fix: "Log one summary line per request (counts, totals) and move the per-item line to DEBUG.",
				})
				continue
			}
		}
		// Volume: a big share of all lines at INFO or below.
		if share := float64(p.Count) / float64(perService[p.Service]); share >= opt.VolumeShare && !paired[p.ID] {
			of := "all lines"
			if len(perService) > 1 {
				of = "the lines from " + name(p.Service)
			}
			f := Finding{
				Kind: HighVolume, Patterns: []*patterns.Pattern{p}, Save: p.Count,
				Why: fmt.Sprintf("%.1f%% of %s come from this one pattern.", 100*share, of),
				Fix: "Its fields take only a few different values, so the lines say little one by one: log it at DEBUG.",
			}
			if field := varyingField(p); field != "" {
				// It records something per event (an ID, an amount): a
				// sample keeps examples to debug with at a fraction of
				// the volume.
				n := sampleRate(p.Count, perService[p.Service], opt.SampleShare)
				f.SampleOneIn = n
				f.Save = p.Count - p.Count/n
				f.Fix = fmt.Sprintf("It records %s per event, so keep examples: log 1 in %d (about %s lines instead of %s), or move it to DEBUG if nobody reads it.",
					field, n, commas(p.Count/n), commas(p.Count))
			}
			fs = append(fs, f)
		}
	}

	// Constant fields: a value that is the same on every line.
	for _, p := range ps {
		if !quiet(p) {
			continue
		}
		var parts []string
		for _, s := range p.Slots {
			if s.Seen >= opt.MinCount && s.Other == 0 && len(s.Values) == 1 {
				for v := range s.Values {
					parts = append(parts, fmt.Sprintf("%s is always %s", s.Name, v))
				}
			}
		}
		if len(parts) > 0 {
			fs = append(fs, Finding{
				Kind: ConstantField, Patterns: []*patterns.Pattern{p},
				Why: strings.Join(parts, "; ") + fmt.Sprintf(" (%d lines).", p.Count),
				Fix: "Drop the field, or check why it never changes.",
			})
		}
	}

	// Count each pattern's lines once in the totals.
	type saving struct {
		n       int
		demote  bool
		service string
	}
	saved := map[int]saving{}
	for i := range fs {
		f := &fs[i]
		for _, p := range f.Patterns {
			f.IDs = append(f.IDs, p.ID)
		}
		f.Service = f.Patterns[0].Service
		id := f.Patterns[0].ID
		if f.Save > saved[id].n {
			saved[id] = saving{f.Save, f.Kind == HighVolume, f.Service}
		}
	}
	bySvc := map[string]*ServiceTotal{}
	for svc, n := range perService {
		bySvc[svc] = &ServiceTotal{Service: svc, Lines: n}
	}
	for _, s := range saved {
		st := bySvc[s.service]
		rep.Save += s.n
		st.Save += s.n
		if s.demote {
			rep.Demote += s.n
			st.Demote += s.n
		} else {
			rep.Cut += s.n
			st.Cut += s.n
		}
	}
	if len(bySvc) > 1 {
		for _, st := range bySvc {
			rep.Services = append(rep.Services, *st)
		}
		sort.Slice(rep.Services, func(i, j int) bool {
			if rep.Services[i].Lines != rep.Services[j].Lines {
				return rep.Services[i].Lines > rep.Services[j].Lines
			}
			return rep.Services[i].Service < rep.Services[j].Service
		})
	}
	sort.SliceStable(fs, func(i, j int) bool {
		if fs[i].Save != fs[j].Save {
			return fs[i].Save > fs[j].Save
		}
		return fs[i].Patterns[0].Count > fs[j].Patterns[0].Count
	})
	rep.Findings = fs
	return rep
}

var wordRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]+`)

// overlap is the share of distinct words two templates have in common
// (Jaccard index, case-insensitive, placeholders ignored).
func overlap(a, b string) float64 {
	wa, wb := wordSet(a), wordSet(b)
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	union := len(wa) + len(wb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range wordRe.FindAllString(s, -1) {
		switch w {
		case "num", "hex", "uuid", "ip", "email", "time", "date", "secret", "card":
			continue // placeholder names
		}
		out[strings.ToLower(w)] = true
	}
	return out
}

func minmax(a, b int) (int, int) {
	if a < b {
		return a, b
	}
	return b, a
}

func name(service string) string {
	if service == "" {
		return "an unnamed service"
	}
	return service
}

// Only returns the patterns of one service.
func Only(ps []*patterns.Pattern, service string) []*patterns.Pattern {
	var out []*patterns.Pattern
	for _, p := range ps {
		if p.Service == service {
			out = append(out, p)
		}
	}
	return out
}

// varyingField names a field of p whose values keep changing (such as an
// ID), or "" when every field takes only a few values.
func varyingField(p *patterns.Pattern) string {
	for _, sl := range p.Slots {
		if sl.Seen >= 20 && (sl.Other > 0 || len(sl.Values) >= 20) {
			if sl.Name != "" && sl.Name != sl.Kind {
				return sl.Name
			}
			return "a value"
		}
	}
	return ""
}

// sampleRate picks a round "1 in N" that brings a pattern down to about
// share of its service's lines.
func sampleRate(count, total int, share float64) int {
	want := float64(count) / (share * float64(total))
	for _, n := range []int{2, 5, 10, 20, 50, 100, 200, 500, 1000} {
		if float64(n) >= want {
			return n
		}
	}
	return 1000
}

func commas(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Title is a short heading for a finding.
func (f Finding) Title() string {
	switch f.Kind {
	case Duplicate:
		if len(f.Patterns) == 2 && f.Patterns[0].Service != f.Patterns[1].Service {
			return "Logged by both caller and callee"
		}
		return "Logged twice for one event"
	case PerRequestLoop:
		return "Logged many times per request"
	case HighVolume:
		if f.SampleOneIn > 0 {
			return "High-volume line: sample it"
		}
		return "High-volume line"
	case ConstantField:
		return "Field that never changes"
	}
	return string(f.Kind)
}
