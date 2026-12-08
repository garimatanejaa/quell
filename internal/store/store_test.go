package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/patterns"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub", "quell.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func TestSaveAndLoad(t *testing.T) {
	ctx := context.Background()
	s, path := open(t)
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	p := patterns.Pattern{ID: 3, Template: "payment failed for order <num>", Count: 2, Level: "ERROR",
		Levels: map[string]int{"ERROR": 2}, IsError: true, FirstSeen: t0, LastSeen: t0.Add(time.Minute),
		Source: "app.log", Logger: "app.Pay", Traces: 2, Next: map[int]int{4: 2}, First: 12, Last: 40, Sample: "ERROR payment failed for order 7",
		Slots: []patterns.Slot{{Index: 0, Name: "order", Kind: "num", Values: map[string]int{"7": 2}, Seen: 2}}}
	err := s.Save(ctx, Batch{
		Patterns:  []patterns.Pattern{p},
		Lines:     []Line{{PatternID: 3, Seen: t0, Source: "app.log", Line: 12, Raw: "ERROR payment failed for order 7"}},
		Positions: map[string]Position{"app.log": {Offset: 420, Line: 12}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Update the same pattern: count grows, first_seen and sample stay.
	p.Count, p.LastSeen, p.Sample = 5, t0.Add(time.Hour), "changed"
	if err := s.Save(ctx, Batch{Patterns: []patterns.Pattern{p}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	ps, err := s2.Patterns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 {
		t.Fatalf("got %d patterns, want 1", len(ps))
	}
	got := ps[0]
	if got.Count != 5 || !got.IsError || got.Levels["ERROR"] != 2 || !got.FirstSeen.Equal(t0) ||
		!got.LastSeen.Equal(t0.Add(time.Hour)) || got.Sample != "ERROR payment failed for order 7" || got.First != 12 || got.Last != 40 ||
		len(got.Slots) != 1 || got.Slots[0].Values["7"] != 2 || got.Logger != "app.Pay" ||
		got.Traces != 2 || got.Next[4] != 2 {
		t.Errorf("loaded pattern = %+v", got)
	}

	pos, err := s2.Positions(ctx)
	if err != nil || pos["app.log"] != (Position{Offset: 420, Line: 12}) {
		t.Errorf("positions = %v, %v", pos, err)
	}
	lines, err := s2.Lines(ctx, 3, 10)
	if err != nil || len(lines) != 1 || lines[0].Line != 12 {
		t.Errorf("lines = %+v, %v", lines, err)
	}
}

func TestSearchLines(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	now := time.Now()
	err := s.Save(ctx, Batch{Lines: []Line{
		{PatternID: 1, Seen: now, Source: "a", Raw: "GET /orders req=AbC123 200"},
		{PatternID: 2, Seen: now.Add(time.Second), Source: "a", Raw: "ERROR timeout req=abc123"},
		{PatternID: 3, Seen: now, Source: "a", Raw: "unrelated"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.SearchLines(ctx, "ABC123", nil, 10)
	if err != nil || len(got) != 2 || got[0].PatternID != 2 {
		t.Errorf("search = %+v, %v; want both req lines, newest first", got, err)
	}
	got, _ = s.SearchLines(ctx, "abc123", []int{1}, 10)
	if len(got) != 1 || got[0].PatternID != 2 {
		t.Errorf("search skipping pattern 1 = %+v", got)
	}
}

func TestPrune(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	old := time.Now().Add(-10 * 24 * time.Hour)
	err := s.Save(ctx, Batch{Lines: []Line{
		{PatternID: 1, Seen: old, Source: "a", Raw: "old"},
		{PatternID: 1, Seen: time.Now(), Source: "a", Raw: "new"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.Prune(ctx, time.Now().Add(-7*24*time.Hour))
	if err != nil || n != 1 {
		t.Errorf("pruned %d, %v; want 1", n, err)
	}
	lines, _ := s.Lines(ctx, 1, 10)
	if len(lines) != 1 || lines[0].Raw != "new" {
		t.Errorf("left %+v", lines)
	}
}
