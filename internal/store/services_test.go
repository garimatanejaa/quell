package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/patterns"
)

func TestTraceAndPerServiceCap(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var lines []Line
	for i := 0; i < 10; i++ {
		lines = append(lines, Line{PatternID: 1, Seen: t0.Add(time.Duration(i) * time.Second), Source: "a.log", Line: i + 1,
			Raw: fmt.Sprintf("orders line %d", i), Service: "orders", TraceID: fmt.Sprintf("t%d", i%2)})
	}
	lines = append(lines, Line{PatternID: 2, Seen: t0.Add(1500 * time.Millisecond), Source: "b.log", Line: 1,
		Raw: "payments charged", Service: "payments", TraceID: "t1"})
	err := s.Save(ctx, Batch{
		Patterns: []patterns.Pattern{{ID: 1, Template: "orders line <num>", Count: 10, Service: "orders", FirstSeen: t0, LastSeen: t0},
			{ID: 2, Template: "payments charged", Count: 1, Service: "payments", FirstSeen: t0, LastSeen: t0}},
		Lines: lines,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := s.Patterns(ctx)
	if len(ps) != 2 || ps[0].Service != "orders" {
		t.Fatalf("patterns: %+v", ps)
	}

	tr, err := s.Trace(ctx, "t1", 100)
	if err != nil {
		t.Fatal(err)
	}
	// t1 is orders lines 1,3,5,7,9 plus the payments line at 1.5s, in time order.
	if len(tr) != 6 || tr[0].Raw != "orders line 1" || tr[1].Service != "payments" || tr[1].TraceID != "t1" {
		for _, l := range tr {
			t.Logf("%s %s %s", l.Seen, l.Service, l.Raw)
		}
		t.Fatalf("trace has %d lines", len(tr))
	}

	// Keep 3 lines per service: orders loses its 7 oldest, payments keeps its one.
	n, err := s.PruneEach(ctx, 3)
	if err != nil || n != 7 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
	left, _ := s.SearchLines(ctx, "line", nil, 100)
	if len(left) != 3 || left[0].Raw != "orders line 9" {
		t.Errorf("left: %+v", left)
	}
	if pay, _ := s.SearchLines(ctx, "payments", nil, 10); len(pay) != 1 {
		t.Errorf("payments lines: %d", len(pay))
	}
}

// A database written before services existed gets the new columns.
func TestOldDatabaseGetsServiceColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open(driverName, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE patterns (id INTEGER PRIMARY KEY, template TEXT NOT NULL, count INTEGER NOT NULL,
		level TEXT NOT NULL DEFAULT '', levels TEXT NOT NULL DEFAULT '{}', is_error INTEGER NOT NULL DEFAULT 0,
		first_seen TEXT NOT NULL, last_seen TEXT NOT NULL, source TEXT NOT NULL DEFAULT '', first_line INTEGER NOT NULL DEFAULT 0,
		sample TEXT NOT NULL DEFAULT '');
		CREATE TABLE lines (id INTEGER PRIMARY KEY AUTOINCREMENT, pattern_id INTEGER NOT NULL, seen TEXT NOT NULL,
		source TEXT NOT NULL, line INTEGER NOT NULL, raw TEXT NOT NULL);
		INSERT INTO lines (pattern_id, seen, source, line, raw) VALUES (1, '2026-12-08T10:00:00Z', 'a.log', 1, 'old line');`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.SearchLines(context.Background(), "old", nil, 5)
	if err != nil || len(got) != 1 || got[0].Service != "" || got[0].Seen.Hour() != 10 {
		t.Fatalf("got %+v, err %v", got, err)
	}
	if _, err := s.Trace(context.Background(), "x", 5); err != nil {
		t.Fatal(err)
	}
}
