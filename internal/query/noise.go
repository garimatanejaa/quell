package query

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/fix"
	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// noCodeNote tells the agent how to find the code when Quell has no local
// checkout to search, and what each way costs.
const noCodeNote = `To find the code behind a finding: run its code query with a code-search MCP tool you have
(any code index), then pass the hits to quell_match_code with the pattern id to get the exact
file and line. With no code-search tool connected, restart Quell with --repo <checkout> so it
searches locally (no extra tokens, but the checkout may differ from production). Without
either, finding the code means searching repos by hand: slower, and many more tokens.`

// Noise lists log patterns worth removing, biggest savings first, each
// with where its code is (when a local checkout is set) or a query to
// find it with a code-search tool.
func (s *Service) Noise(ctx context.Context, top int, service string) (string, error) {
	saved, err := s.patterns(ctx, service)
	if err != nil {
		return "", err
	}
	if len(saved) == 0 {
		return "Quell has no saved logs yet. Start it with: quell watch <log file>", nil
	}
	if top <= 0 {
		top = 10
	}
	ps := make([]*patterns.Pattern, len(saved))
	for i := range saved {
		ps[i] = &saved[i]
	}
	rep := noise.Analyze(ps, noise.Options{})

	var b strings.Builder
	pct := func(n int) float64 { return 100 * float64(n) / float64(rep.Lines) }
	fmt.Fprintf(&b, "%s log lines in %d patterns.\n", commas(rep.Lines), len(ps))
	for _, st := range rep.Services {
		fmt.Fprintf(&b, "  %s: %s lines, cut %s, demote %s\n", st.Service, commas(st.Lines), commas(st.Cut), commas(st.Demote))
	}
	if len(rep.Findings) == 0 {
		b.WriteString("No noise found: no duplicates, loops or high-volume lines.\n")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "Removing duplicates and loop lines would cut %s lines (%.0f%%) without losing information.\n",
		commas(rep.Cut), pct(rep.Cut))
	if rep.Demote > 0 {
		fmt.Fprintf(&b, "Moving high-volume lines to DEBUG or sampling them would cut %s more (%.0f%%).\n", commas(rep.Demote), pct(rep.Demote))
	}
	if s.Code == nil {
		b.WriteString("\n" + noCodeNote + "\n")
	}
	for i, f := range rep.Findings {
		if i == top {
			fmt.Fprintf(&b, "\n... %d more findings\n", len(rep.Findings)-top)
			break
		}
		fmt.Fprintf(&b, "\n%d. %s", i+1, f.Title())
		if len(rep.Services) > 1 {
			fmt.Fprintf(&b, " in %s", f.Service)
		}
		if f.Save > 0 {
			fmt.Fprintf(&b, ", saves %s lines (%.1f%%)", commas(f.Save), pct(f.Save))
		}
		b.WriteString("\n")
		for _, p := range f.Patterns {
			svc := ""
			if p.Service != "" {
				svc = "[" + p.Service + "] "
			}
			fmt.Fprintf(&b, "  #%d %s%s× %s\n", p.ID, svc, commas(p.Count), p.Template)
			if s.Code != nil {
				locs := s.Code.Find(p.Template, p.Logger, 2)
				if len(locs) == 0 {
					b.WriteString("      code: not found in the local checkout\n")
				}
				for _, l := range locs {
					fmt.Fprintf(&b, "      code: %s:%d  %s\n", l.File, l.Line, l.Text)
				}
			} else {
				fmt.Fprintf(&b, "      code query: %s\n", codemap.Query(p.Template, p.Logger))
			}
		}
		fmt.Fprintf(&b, "  Why: %s\n  Fix: %s\n", f.Why, f.Fix)
	}
	return b.String(), nil
}

// MatchCode picks, from code-search hits the agent found elsewhere, the
// statement that writes a pattern.
func (s *Service) MatchCode(ctx context.Context, patternID int, hits []codemap.Snippet) (string, error) {
	if len(hits) == 0 {
		return "", errors.New("pass the code-search hits: each with file, code, and the line the code starts on")
	}
	ps, err := s.Src.Patterns(ctx)
	if err != nil {
		return "", err
	}
	var p *patterns.Pattern
	for i := range ps {
		if ps[i].ID == patternID {
			p = &ps[i]
		}
	}
	if p == nil {
		return "", fmt.Errorf("no pattern #%d; quell_noise and quell_overview list the patterns and their ids", patternID)
	}
	// Hits from the pattern's own service's repository come first: a
	// shared library may hold a similar line.
	if p.Service != "" {
		var own []codemap.Snippet
		for _, h := range hits {
			if strings.EqualFold(h.Repo, p.Service) {
				own = append(own, h)
			}
		}
		if len(own) > 0 {
			if locs := codemap.Rank(p.Template, p.Logger, own, 3); len(locs) > 0 {
				hits = own
			}
		}
	}
	locs := codemap.Rank(p.Template, p.Logger, hits, 3)
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s\n", p.ID, p.Template)
	if len(locs) == 0 {
		fmt.Fprintf(&b, "None of the %d hits is a log statement that writes this pattern. Try the code query again with fewer words, or search for the logger %q.\n", len(hits), p.Logger)
		return b.String(), nil
	}
	b.WriteString("Written by:\n")
	for _, l := range locs {
		fmt.Fprintf(&b, "  %s:%d  %s\n", l.File, l.Line, l.Text)
	}
	return b.String(), nil
}

// FixCode works out the edit for one noise finding from code-search hits,
// so an agent can change the code in whichever repository the hits came
// from, without Quell needing a checkout. patternID is the first pattern
// of a quell_noise finding.
func (s *Service) FixCode(ctx context.Context, patternID int, hits []codemap.Snippet) (string, error) {
	if len(hits) == 0 {
		return "", errors.New("pass the code-search hits: each with file, code, and the line the code starts on")
	}
	saved, err := s.Src.Patterns(ctx)
	if err != nil {
		return "", err
	}
	ps := make([]*patterns.Pattern, len(saved))
	for i := range saved {
		ps[i] = &saved[i]
	}
	rep := noise.Analyze(ps, noise.Options{})
	var f *noise.Finding
	for i := range rep.Findings {
		if rep.Findings[i].Kind != noise.ConstantField && rep.Findings[i].Patterns[0].ID == patternID {
			f = &rep.Findings[i]
			break
		}
	}
	if f == nil {
		for _, g := range rep.Findings {
			if g.Kind == noise.Duplicate && g.Patterns[1].ID == patternID {
				return "", fmt.Errorf("#%d is the line to keep; the duplicate to change is #%d", patternID, g.Patterns[0].ID)
			}
		}
		return "", fmt.Errorf("#%d is not a quell_noise finding Quell can change (fields that never change are for review)", patternID)
	}
	p := f.Patterns[0]
	if p.Service != "" {
		var own []codemap.Snippet
		for _, h := range hits {
			if strings.EqualFold(h.Repo, p.Service) {
				own = append(own, h)
			}
		}
		if len(own) > 0 && len(codemap.Rank(p.Template, p.Logger, own, 1)) > 0 {
			hits = own
		}
	}
	locs := codemap.Rank(p.Template, p.Logger, hits, 3)
	if len(locs) == 0 {
		return fmt.Sprintf("None of the %d hits is a log statement that writes #%d %s. Search again with fewer words.\n", len(hits), p.ID, p.Template), nil
	}
	if len(locs) > 1 {
		var b strings.Builder
		fmt.Fprintf(&b, "#%d matches more than one statement; change the right one by hand:\n", p.ID)
		for _, l := range locs {
			fmt.Fprintf(&b, "  %s:%d  %s\n", l.File, l.Line, l.Text)
		}
		return b.String(), nil
	}
	loc := locs[0]
	for _, h := range hits {
		name := h.File
		if h.Repo != "" {
			name = h.Repo + ":" + h.File
		}
		start := max(h.Line, 1)
		lines := strings.Split(h.Code, "\n")
		if name != loc.File || loc.Line < start || loc.Line >= start+len(lines) {
			continue
		}
		c, why := fix.At(*f, rep.Lines, h.File, lines, loc.Line-start)
		if why != "" {
			return fmt.Sprintf("#%d is written at %s:%d, but Quell won't change it automatically: %s.\n", p.ID, loc.File, loc.Line, why), nil
		}
		return describeChange(c, h.Repo, loc.Line), nil
	}
	return "", fmt.Errorf("internal error: no hit holds %s:%d", loc.File, loc.Line)
}

func describeChange(c fix.Change, repo string, line int) string {
	var b strings.Builder
	where := c.File
	if repo != "" {
		where = repo + ": " + c.File
	}
	fmt.Fprintf(&b, "%s\nFile: %s, line %d\n", c.Title, where, line)
	b.WriteString("Replace these lines:\n")
	for _, l := range c.Old {
		fmt.Fprintf(&b, "  %s\n", l)
	}
	if len(c.New) == 0 {
		b.WriteString("with nothing (delete them).\n")
	} else {
		b.WriteString("with:\n")
		for _, l := range c.New {
			fmt.Fprintf(&b, "  %s\n", l)
		}
	}
	if c.Finding.Kind == noise.HighVolume {
		b.WriteString("Note: this hides the line in production logs; check nobody relies on it.\n")
	}
	fmt.Fprintf(&b, "Commit message:\n  %s\n\n  %s\n", c.Title, strings.ReplaceAll(c.Body, "\n", "\n  "))
	return b.String()
}
