// Package query answers questions about saved patterns in short plain
// text, written to be read by coding agents (through the MCP server) as
// well as people. Short matters: every line costs an agent tokens.
package query

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/store"
)

// Source is the saved data Quell answers from; *store.Store implements it.
type Source interface {
	Patterns(ctx context.Context) ([]patterns.Pattern, error)
	Lines(ctx context.Context, patternID, limit int) ([]store.Line, error)
	SearchLines(ctx context.Context, text string, skip []int, limit int) ([]store.Line, error)
	Trace(ctx context.Context, traceID string, limit int) ([]store.Line, error)
}

var _ Source = (*store.Store)(nil)

// Service answers queries.
type Service struct {
	Src Source
	// Code is a local checkout to search for the code behind a pattern;
	// nil when there is none.
	Code *codemap.Index
	// Now returns the current time; tests replace it.
	Now func() time.Time
}

// New returns a Service reading from src.
func New(src Source) *Service { return &Service{Src: src, Now: time.Now} }

// MaxRawBytes caps each raw line shown, so one huge line can't flood an
// agent's context.
const MaxRawBytes = 2000

// noisyCount is how many of the largest patterns Search skips when asked
// to hide noise.
const noisyCount = 5

// patterns returns the saved patterns, only one service's when service is
// set.
func (s *Service) patterns(ctx context.Context, service string) ([]patterns.Pattern, error) {
	ps, err := s.Src.Patterns(ctx)
	if err != nil || service == "" {
		return ps, err
	}
	var out []patterns.Pattern
	have := map[string]bool{}
	for _, p := range ps {
		have[p.Service] = true
		if p.Service == service {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no service %q in the saved logs; services: %s", service, joinKeys(have))
	}
	return out, nil
}

// Overview lists the error patterns, then the top patterns by volume.
// With service set, only that service's.
func (s *Service) Overview(ctx context.Context, top int, service string) (string, error) {
	ps, err := s.patterns(ctx, service)
	if err != nil {
		return "", err
	}
	if len(ps) == 0 {
		return "Quell has no saved logs yet. Start it with: quell watch <log file>", nil
	}
	if top <= 0 {
		top = 10
	}
	total, sources := 0, map[string]bool{}
	type svcTotal struct{ lines, errs int }
	services := map[string]*svcTotal{}
	var errs []patterns.Pattern
	for _, p := range ps {
		total += p.Count
		if p.Source != "" {
			sources[filepath.Base(p.Source)] = true
		}
		st := services[p.Service]
		if st == nil {
			st = &svcTotal{}
			services[p.Service] = st
		}
		st.lines += p.Count
		if p.IsError {
			errs = append(errs, p)
			st.errs++
		}
	}

	var b strings.Builder
	if len(sources) > 5 {
		fmt.Fprintf(&b, "%s log lines in %d patterns, from %d files.\n", commas(total), len(ps), len(sources))
	} else {
		fmt.Fprintf(&b, "%s log lines in %d patterns, from %s.\n", commas(total), len(ps), joinKeys(sources))
	}
	if len(services) > 1 {
		names := make([]string, 0, len(services))
		for n := range services {
			names = append(names, n)
		}
		sort.Slice(names, func(i, j int) bool { return services[names[i]].lines > services[names[j]].lines })
		b.WriteString("Services:")
		for i, n := range names {
			if i > 0 {
				b.WriteString(",")
			}
			label := n
			if label == "" {
				label = "(unnamed)"
			}
			fmt.Fprintf(&b, " %s %s lines", label, commas(services[n].lines))
			if e := services[n].errs; e > 0 {
				fmt.Fprintf(&b, " (%d error patterns)", e)
			}
		}
		b.WriteString(". Pass service to narrow any tool to one.\n")
	}
	sortByLastSeen(errs)
	if len(errs) == 0 {
		b.WriteString("\nNo error patterns.\n")
	} else {
		fmt.Fprintf(&b, "\nError patterns (%d), most recent first:\n", len(errs))
		for _, p := range errs {
			s.writePattern(&b, p, total)
			writeBreakdown(&b, p)
		}
	}
	fmt.Fprintf(&b, "\nTop patterns by volume:\n")
	for i, p := range ps {
		if i == top {
			fmt.Fprintf(&b, "  ... %d more\n", len(ps)-top)
			break
		}
		s.writePattern(&b, p, total)
	}
	b.WriteString("\nUse quell_pattern_lines with a pattern id (#) to see its raw lines.\n")
	return b.String(), nil
}

// Errors lists error patterns seen since the given time ("" for all).
// With service set, only that service's.
func (s *Service) Errors(ctx context.Context, since, service string) (string, error) {
	from, err := ParseSince(since, s.Now())
	if err != nil {
		return "", err
	}
	ps, err := s.patterns(ctx, service)
	if err != nil {
		return "", err
	}
	total := 0
	var errs []patterns.Pattern
	for _, p := range ps {
		total += p.Count
		if p.IsError && !p.LastSeen.Before(from) {
			errs = append(errs, p)
		}
	}
	sortByLastSeen(errs)
	var b strings.Builder
	if len(errs) == 0 {
		fmt.Fprintf(&b, "No error patterns%s.\n", sinceText(from))
		return b.String(), nil
	}
	fmt.Fprintf(&b, "%d error pattern(s)%s, most recent first:\n", len(errs), sinceText(from))
	for _, p := range errs {
		s.writePattern(&b, p, total)
		writeBreakdown(&b, p)
		if p.Sample != "" {
			fmt.Fprintf(&b, "      example: %s\n", indent(clip(p.Sample), "      "))
		}
	}
	return b.String(), nil
}

// NewPatterns lists patterns that first appeared since the given time,
// such as since a deploy.
func (s *Service) NewPatterns(ctx context.Context, since string) (string, error) {
	if strings.TrimSpace(since) == "" {
		return "", errors.New("say since when, for example 30m, 2h, 14:05 or 2026-12-09T14:05:00+05:30")
	}
	from, err := ParseSince(since, s.Now())
	if err != nil {
		return "", err
	}
	ps, err := s.Src.Patterns(ctx)
	if err != nil {
		return "", err
	}
	total := 0
	var fresh []patterns.Pattern
	for _, p := range ps {
		total += p.Count
		if !p.FirstSeen.Before(from) {
			fresh = append(fresh, p)
		}
	}
	sort.SliceStable(fresh, func(i, j int) bool {
		if fresh[i].IsError != fresh[j].IsError {
			return fresh[i].IsError
		}
		return fresh[i].FirstSeen.Before(fresh[j].FirstSeen)
	})
	var b strings.Builder
	if len(fresh) == 0 {
		fmt.Fprintf(&b, "No new patterns%s.\n", sinceText(from))
		return b.String(), nil
	}
	fmt.Fprintf(&b, "%d new pattern(s)%s, errors first:\n", len(fresh), sinceText(from))
	for _, p := range fresh {
		s.writePattern(&b, p, total)
		writeBreakdown(&b, p)
	}
	return b.String(), nil
}

// PatternLines shows the latest raw lines of one pattern.
func (s *Service) PatternLines(ctx context.Context, id, limit int) (string, error) {
	if limit <= 0 {
		limit = 5
	}
	ps, err := s.Src.Patterns(ctx)
	if err != nil {
		return "", err
	}
	var p *patterns.Pattern
	for i := range ps {
		if ps[i].ID == id {
			p = &ps[i]
		}
	}
	if p == nil {
		return "", fmt.Errorf("no pattern #%d; quell_overview lists the patterns and their ids", id)
	}
	lines, err := s.Src.Lines(ctx, id, limit)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	s.writePattern(&b, *p, 0)
	writeBreakdown(&b, *p)
	if len(lines) == 0 {
		fmt.Fprintf(&b, "\nNo raw lines kept (they are kept for 7 days). First example:\n  %s\n", indent(clip(p.Sample), "  "))
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\nLatest %d raw line(s), newest first:\n", len(lines))
	writeLines(&b, lines, s.Now())
	return b.String(), nil
}

// Search finds raw lines containing text, such as a request ID or an
// order number. With hideNoisy, lines of the largest patterns are skipped.
func (s *Service) Search(ctx context.Context, text string, limit int, hideNoisy bool) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("give some text to search for, such as a request ID")
	}
	if limit <= 0 {
		limit = 20
	}
	var skip []int
	if hideNoisy {
		ps, err := s.Src.Patterns(ctx)
		if err != nil {
			return "", err
		}
		for i := 0; i < len(ps) && i < noisyCount; i++ {
			if !ps[i].IsError {
				skip = append(skip, ps[i].ID)
			}
		}
	}
	lines, err := s.Src.SearchLines(ctx, text, skip, limit)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if len(lines) == 0 {
		fmt.Fprintf(&b, "No kept lines contain %q.\n", text)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "%d line(s) containing %q, newest first:\n", len(lines), text)
	writeLines(&b, lines, s.Now())
	return b.String(), nil
}

// writePattern writes one pattern as a single line. total is the number
// of lines across all patterns, for the share; 0 leaves the share out.
func (s *Service) writePattern(b *strings.Builder, p patterns.Pattern, total int) {
	level := p.Level
	if level == "" {
		level = "-"
	}
	share := ""
	if total > 0 {
		share = fmt.Sprintf(" %.1f%%", 100*float64(p.Count)/float64(total))
	}
	svc := ""
	if p.Service != "" {
		svc = "[" + p.Service + "] "
	}
	where := ""
	if p.Source != "" {
		where = fmt.Sprintf(", first at %s:%d", filepath.Base(p.Source), p.First)
	}
	if p.Logger != "" {
		where += ", logger " + p.Logger
	}
	now := s.Now()
	fmt.Fprintf(b, "  #%d %s%s×%s %s  %s  (last %s%s)\n", p.ID, svc, commas(p.Count), share, level, p.Template,
		when(p.LastSeen, now), where)
}

// writeBreakdown adds the pattern's top values, one slot per line.
func writeBreakdown(b *strings.Builder, p patterns.Pattern) {
	for _, line := range p.Breakdown() {
		fmt.Fprintf(b, "      %s\n", line)
	}
}

func writeLines(b *strings.Builder, lines []store.Line, now time.Time) {
	for _, l := range lines {
		svc := ""
		if l.Service != "" {
			svc = l.Service + " "
		}
		fmt.Fprintf(b, "- %s %s%s:%d (pattern #%d)\n  %s\n", when(l.Seen, now), svc, filepath.Base(l.Source), l.Line,
			l.PatternID, indent(clip(l.Raw), "  "))
	}
}

// MaxTraceLines caps the lines Trace returns.
const MaxTraceLines = 500

// Trace returns every kept line of one request (trace ID), from every
// service, oldest first, with the time since the request's first line,
// so an agent can follow a failing request end to end.
func (s *Service) Trace(ctx context.Context, traceID string, limit int) (string, error) {
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return "", errors.New("give a trace ID, such as one from quell_search or an error line")
	}
	if limit <= 0 || limit > MaxTraceLines {
		limit = 200
	}
	lines, err := s.Src.Trace(ctx, traceID, limit+1)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if len(lines) == 0 {
		fmt.Fprintf(&b, "No kept lines carry trace ID %q. Lines without trace IDs can still be found with quell_search.\n", traceID)
		return b.String(), nil
	}
	more := len(lines) > limit
	if more {
		lines = lines[:limit]
	}
	var order []string
	seen := map[string]bool{}
	for _, l := range lines {
		if !seen[l.Service] {
			seen[l.Service] = true
			name := l.Service
			if name == "" {
				name = "(unnamed)"
			}
			order = append(order, name)
		}
	}
	start, end := lines[0].Seen, lines[len(lines)-1].Seen
	fmt.Fprintf(&b, "Trace %s: %d line(s) from %s, %s to %s (%s). Oldest first:\n", traceID, len(lines),
		strings.Join(order, " → "), when(start, s.Now()), end.Local().Format("15:04:05.000"), end.Sub(start).Round(time.Millisecond))
	for _, l := range lines {
		svc := l.Service
		if svc == "" {
			svc = "-"
		}
		fmt.Fprintf(&b, "+%-8s %s #%d  %s\n", offset(l.Seen.Sub(start)), svc, l.PatternID, indent(clip(l.Raw), "           "))
	}
	if more {
		fmt.Fprintf(&b, "... more lines; ask with a higher limit (up to %d)\n", MaxTraceLines)
	}
	return b.String(), nil
}

func offset(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	return d.Round(time.Second).String()
}

// ParseSince reads "since" values: "" (the beginning), a duration back
// from now ("30m", "2h", "1d"), a clock time today ("14:05"), or an RFC
// 3339 timestamp.
func ParseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d), nil
	}
	if strings.HasSuffix(s, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && n >= 0 {
			return now.AddDate(0, 0, -n), nil
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"15:04", "15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			y, m, d := now.Date()
			return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, now.Location()), nil
		}
	}
	return time.Time{}, fmt.Errorf("can't read %q as a time: use 30m, 2h, 1d, 14:05 or an RFC 3339 timestamp", s)
}

func sinceText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return " since " + t.Local().Format("2006-01-02 15:04:05")
}

// when shows a time compactly: clock only for today, date and clock
// otherwise.
func when(t, now time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	t, now = t.Local(), now.Local()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04:05")
	}
	return t.Format("2006-01-02 15:04:05")
}

func clip(s string) string {
	if len(s) <= MaxRawBytes {
		return s
	}
	return s[:MaxRawBytes] + " …(cut)"
}

func indent(s, pad string) string { return strings.ReplaceAll(s, "\n", "\n"+pad) }

func sortByLastSeen(ps []patterns.Pattern) {
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].LastSeen.After(ps[j].LastSeen) })
}

func joinKeys(m map[string]bool) string {
	if len(m) == 0 {
		return "unknown sources"
	}
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ", ")
}

func commas(n int) string {
	s := strconv.Itoa(n)
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return string(out)
}
