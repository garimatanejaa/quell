package patterns

import (
	"strings"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
)

func TestStripPrefix(t *testing.T) {
	cases := []struct{ in, want string }{
		{"<time> INFO server started", "server started"},
		{"[<time>] [ERROR] db down", "db down"},
		{"<time> <num> WARN slow", "slow"},
		{"<num> items left", "<num> items left"},
		{"error page shown", "error page shown"},
		{"<time>", "<time>"},
	}
	for _, c := range cases {
		if got := stripPrefix(c.in); got != c.want {
			t.Errorf("stripPrefix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAnalyzer(t *testing.T) {
	log := "2026-12-08 10:00:00 INFO user 1 logged in\n" +
		"2026-12-08 10:00:01 INFO user 2 logged in\n" +
		"2026-12-08 10:00:02 ERROR payment failed for order 77\n" +
		"something failed badly\n"
	a := New(drain.DefaultConfig())
	if err := ingest.Read(strings.NewReader(log), a.Add); err != nil {
		t.Fatal(err)
	}
	ps := a.Patterns()
	if a.Total() != 4 || len(ps) != 3 {
		t.Fatalf("total %d, patterns %d; want 4, 3", a.Total(), len(ps))
	}
	if ps[0].Template != "user <num> logged in" || ps[0].Count != 2 || ps[0].Level != "INFO" || ps[0].IsError {
		t.Errorf("top pattern = %+v", ps[0])
	}
	for _, p := range ps[1:] {
		if !p.IsError {
			t.Errorf("%q should be flagged as an error", p.Template)
		}
	}
}

func TestObserveUsesLineTime(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	a := New(drain.Config{})
	a.Now = func() time.Time { return now }
	t1 := time.Date(2026, 12, 8, 10, 0, 3, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	// Lines may arrive out of order; the span stays right.
	a.Observe(ingest.Record{Message: "ERROR boom", Level: "ERROR", Line: 1, Time: t2})
	p, _ := a.Observe(ingest.Record{Message: "ERROR boom", Level: "ERROR", Line: 2, Time: t1})
	if !p.FirstSeen.Equal(t1) || !p.LastSeen.Equal(t2) {
		t.Errorf("span = %v..%v, want %v..%v", p.FirstSeen, p.LastSeen, t1, t2)
	}
	q, _ := a.Observe(ingest.Record{Message: "other thing happened", Line: 3})
	if !q.FirstSeen.Equal(now) {
		t.Errorf("no timestamp: FirstSeen = %v, want read time %v", q.FirstSeen, now)
	}
}
