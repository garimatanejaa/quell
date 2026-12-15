package patterns

import (
	"strconv"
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
		// Thread IDs after the level, which used to stay in the template.
		{"<time> INFO [<num>] Fetching user <num>", "Fetching user <num>"},
		{"<time> WARN [worker-<num>] slow", "slow"},
		{"INFO [http-nio-<num>-exec-<num>] - started", "started"},
		{"<time> [<num>] INFO - ok", "ok"},
		// A number after the level is part of the message; a bracketed
		// word may be a tag that tells messages apart.
		{"<time> INFO <num> retries left", "<num> retries left"},
		{"<time> INFO [payments] started", "[payments] started"},
		{"[<num>] no header", "[<num>] no header"},
	}
	for _, c := range cases {
		if got := stripPrefix(c.in); got != c.want {
			t.Errorf("stripPrefix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A thread ID after the level must not merge different messages: it
// used to take one of the two tokens Drain routes on.
func TestThreadIDKeepsMessagesApart(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 300; i++ {
		noun := []string{"user", "order", "cart"}[i%3]
		b.WriteString("2026-12-08 10:00:00 INFO [" + strconv.Itoa(i%7) + "] Fetching " + noun + " " + strconv.Itoa(i) + " for profile " + strconv.Itoa(i*3) + "\n")
	}
	a := New(drain.DefaultConfig())
	if err := ingest.Read(strings.NewReader(b.String()), a.Add); err != nil {
		t.Fatal(err)
	}
	ps := a.Patterns()
	if len(ps) != 3 {
		for _, p := range ps {
			t.Logf("%d %s", p.Count, p.Template)
		}
		t.Fatalf("got %d patterns, want 3 (one per noun)", len(ps))
	}
	for _, p := range ps {
		if strings.Contains(p.Template, "[") {
			t.Errorf("template %q still has the thread ID", p.Template)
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

func TestBreakdown(t *testing.T) {
	log := "ERROR payment failed for user 42 order 9917\n" +
		"ERROR payment failed for user 42 order 9918\n" +
		"ERROR payment failed for user 42 order 9920\n" +
		"ERROR payment failed for user 17 order 9921\n" +
		"ERROR payment failed for user 42 order 9925\n"
	a := New(drain.DefaultConfig())
	if err := ingest.Read(strings.NewReader(log), a.Add); err != nil {
		t.Fatal(err)
	}
	ps := a.Patterns()
	if len(ps) != 1 {
		t.Fatalf("got %d patterns", len(ps))
	}
	got := strings.Join(ps[0].Breakdown(), "\n")
	want := "user: 42 (4×), 17 (1×)\norder: all different (5 values)"
	if got != want {
		t.Errorf("breakdown:\n%s\nwant:\n%s", got, want)
	}
}

func TestBreakdownSkipsPrefixAndNames(t *testing.T) {
	log := "2026-12-08 10:00:00 WARN slow query took 812ms on table orders id=7\n" +
		"2026-12-08 10:00:01 WARN slow query took 640ms on table orders id=7\n"
	a := New(drain.DefaultConfig())
	if err := ingest.Read(strings.NewReader(log), a.Add); err != nil {
		t.Fatal(err)
	}
	p := a.Patterns()[0]
	if len(p.Slots) != 2 || p.Slots[0].Name != "took" || p.Slots[1].Name != "id" {
		t.Fatalf("slots = %+v", p.Slots)
	}
	if b := p.Breakdown(); len(b) != 2 || b[0] != "id: 7 (2×)" {
		t.Errorf("breakdown = %q", b)
	}
}

func TestSlotValuesCapped(t *testing.T) {
	a := New(drain.DefaultConfig())
	for i := 0; i < MaxSlotValues+10; i++ {
		a.Add(ingest.Record{Message: "user " + strconv.Itoa(i) + " logged in", Line: i + 1})
	}
	s := a.Patterns()[0].Slots[0]
	if len(s.Values) != MaxSlotValues || s.Other != 10 || s.Seen != MaxSlotValues+10 {
		t.Errorf("slot = %d values, other %d, seen %d", len(s.Values), s.Other, s.Seen)
	}
}

func TestBreakdownSpreadAndJSONNames(t *testing.T) {
	a := New(drain.DefaultConfig())
	for i := 0; i < 20; i++ {
		a.Add(ingest.Record{Message: `Got response: {"id": ` + strconv.Itoa(i%10) + `}`, Line: i + 1})
	}
	got := a.Patterns()[0].Breakdown()
	if len(got) != 1 || got[0] != "id: spread over 10 values, none above 20%" {
		t.Errorf("breakdown = %q", got)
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
