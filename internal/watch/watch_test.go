package watch

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/s3src/s3test"
	"github.com/garimatanejaa/quell/internal/store"
)

// memStore is an in-memory Store, so these tests need no database.
type memStore struct {
	mu        sync.Mutex
	patterns  map[int]patterns.Pattern
	lines     []store.Line
	positions map[string]store.Position
}

func newMemStore() *memStore {
	return &memStore{patterns: map[int]patterns.Pattern{}, positions: map[string]store.Position{}}
}

func (m *memStore) Patterns(context.Context) ([]patterns.Pattern, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []patterns.Pattern
	for _, p := range m.patterns {
		out = append(out, p)
	}
	return out, nil
}

func (m *memStore) Positions(context.Context) (map[string]store.Position, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]store.Position{}
	for k, v := range m.positions {
		out[k] = v
	}
	return out, nil
}

func (m *memStore) Prune(context.Context, time.Time) (int64, error) { return 0, nil }
func (m *memStore) PruneEach(context.Context, int) (int64, error)   { return 0, nil }

func (m *memStore) Save(_ context.Context, b store.Batch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range b.Patterns {
		if old, ok := m.patterns[p.ID]; ok {
			p.FirstSeen, p.Sample, p.Source, p.First = old.FirstSeen, old.Sample, old.Source, old.First
		}
		m.patterns[p.ID] = p
	}
	m.lines = append(m.lines, b.Lines...)
	for k, v := range b.Positions {
		m.positions[k] = v
	}
	return nil
}

func (m *memStore) linesOf(id int) []store.Line {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Line
	for _, l := range m.lines {
		if l.PatternID == id {
			out = append(out, l)
		}
	}
	return out
}

// syncBuffer is a bytes.Buffer safe to read while Run writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type run struct {
	out    *syncBuffer
	cancel context.CancelFunc
	done   chan struct{}
	res    *Result
	err    error
}

func startRun(t *testing.T, st Store, paths ...string) *run {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{out: &syncBuffer{}, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.res, r.err = Run(ctx, Options{Paths: paths, Store: st, Out: r.out,
			Poll: 10 * time.Millisecond, SaveEvery: 50 * time.Millisecond, IdleFlush: 30 * time.Millisecond})
	}()
	return r
}

func (r *run) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	<-r.done
	if r.err != nil {
		t.Fatalf("Run: %v", r.err)
	}
}

func TestWatchCountsSavesAndResumes(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	appendTo(t, logPath, "INFO user 1 logged in\nINFO user 2 logged in\n")

	st := newMemStore()
	r := startRun(t, st, logPath)
	waitFor(t, "catch-up message", func() bool { return strings.Contains(r.out.String(), "watching ") })

	// A new error with a stack trace arrives while watching.
	appendTo(t, logPath, "ERROR payment failed for order 77\n\tat Pay.charge(Pay.java:88)\n")
	waitFor(t, "new error pattern", func() bool { return strings.Contains(r.out.String(), "payment failed for order <num>") })
	r.stop(t)

	out := r.out.String()
	if !strings.Contains(out, "! ") || !strings.Contains(out, "(app.log:3)") {
		t.Errorf("new-pattern line missing marker or location:\n%s", out)
	}
	if strings.Contains(out, "user <num> logged in") {
		t.Errorf("patterns read during catch-up should not be announced:\n%s", out)
	}
	if r.res.Read != 3 {
		t.Errorf("read %d records, want 3", r.res.Read)
	}

	// Restart: nothing is counted twice, and line numbers carry on.
	appendTo(t, logPath, "INFO user 3 logged in\nERROR payment failed for order 78\n")
	r = startRun(t, st, logPath)
	waitFor(t, "catch-up message", func() bool { return strings.Contains(r.out.String(), "watching ") })
	r.stop(t)
	if r.res.Read != 2 {
		t.Errorf("after restart read %d records, want 2 (only the new lines)", r.res.Read)
	}

	ps, _ := st.Patterns(context.Background())
	counts := map[string]int{}
	var errID int
	for _, p := range ps {
		counts[p.Template] = p.Count
		if p.IsError {
			errID = p.ID
		}
	}
	if counts["user <num> logged in"] != 3 || counts["payment failed for order <num>"] != 2 || len(ps) != 2 {
		t.Errorf("saved counts = %v", counts)
	}
	lines := st.linesOf(errID)
	if len(lines) != 2 || lines[0].Line != 3 || lines[1].Line != 6 || !strings.Contains(lines[0].Raw, "Pay.java:88") {
		t.Errorf("raw lines of the error = %+v", lines)
	}
}

func TestWatchHoldsStackTraceUntilComplete(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	st := newMemStore()
	r := startRun(t, st, logPath)
	time.Sleep(50 * time.Millisecond)
	appendTo(t, logPath, "ERROR boom\n")
	time.Sleep(10 * time.Millisecond)
	appendTo(t, logPath, "\tat A.b(A.java:1)\n")
	waitFor(t, "error pattern", func() bool { return strings.Contains(r.out.String(), "boom") })
	r.stop(t)
	ps, _ := st.Patterns(context.Background())
	if len(ps) != 1 {
		t.Fatalf("got %d patterns, want 1", len(ps))
	}
	if !strings.Contains(ps[0].Sample, "A.java:1") {
		t.Errorf("stack trace not kept with its line: %q", ps[0].Sample)
	}
}

func TestImportFolderOnceWithServicesAndTraces(t *testing.T) {
	dir := t.TempDir()
	logs := `{"msg":"order 1 created trace_id=abcdef0123","app":"orders","time":"2026-12-07T10:00:00Z"}
{"msg":"charging order 1 trace_id=abcdef0123","app":"payments","time":"2026-12-07T10:00:01Z"}
{"msg":"order 2 created trace_id=ffff000011","app":"orders","time":"2026-12-07T10:00:02Z"}
`
	os.WriteFile(filepath.Join(dir, "part-000"), []byte(logs), 0o644)
	m := newMemStore()
	var out bytes.Buffer
	res, err := Import(context.Background(), ImportOptions{Paths: []string{dir}, Store: m, Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if res.Read != 3 || len(m.lines) != 3 {
		t.Fatalf("read %d, saved %d lines", res.Read, len(m.lines))
	}
	if l := m.lines[1]; l.Service != "payments" || l.TraceID != "abcdef0123" || l.Seen.Second() != 1 {
		t.Errorf("line = %+v", l)
	}
	services := map[string]bool{}
	for _, p := range m.patterns {
		services[p.Service] = true
	}
	if !services["orders"] || !services["payments"] {
		t.Errorf("pattern services: %v", services)
	}

	// Importing again skips the file.
	res, err = Import(context.Background(), ImportOptions{Paths: []string{dir}, Store: m, Out: &out})
	if err != nil || res.Read != 0 || len(m.lines) != 3 || !strings.Contains(out.String(), "already imported") {
		t.Errorf("second import: read %d, %d lines, err %v\n%s", res.Read, len(m.lines), err, out.String())
	}
}

func TestImportFromS3OnlyNewObjects(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644)
	}
	write("svc/10/a.log", `{"msg":"hello one","app":"svc"}`+"\n")
	s3test.FakeCLI(t, dir)
	m := newMemStore()
	opt := ImportOptions{Paths: []string{"s3://logs/svc/"}, Store: m}
	res, err := Import(context.Background(), opt)
	if err != nil || res.Read != 1 || res.Files != 1 {
		t.Fatalf("first: %+v %v", res, err)
	}
	write("svc/20/b.log", `{"msg":"hello two","app":"svc"}`+"\n")
	res, err = Import(context.Background(), opt)
	if err != nil || res.Read != 1 || res.Files != 1 || len(m.lines) != 2 || m.lines[1].Source != "s3://logs/svc/20/b.log" {
		t.Fatalf("second: %+v %v lines=%d", res, err, len(m.lines))
	}
}

// An import writes only the raw lines the prune keeps: the newest of
// each service, by time and then by the order they were read.
func TestImportWritesOnlyKeptLines(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 50; i++ {
		svc := "a"
		if i%2 == 1 {
			svc = "b"
		}
		// Times go back and forth, so the newest aren't simply the last.
		sec := (i * 37) % 50
		fmt.Fprintf(&b, `{"msg":"line %d token=hunter%d","app":"%s","time":"2026-12-07T10:00:%02dZ"}`+"\n", i, i, svc, sec)
	}
	os.WriteFile(filepath.Join(dir, "part-000"), []byte(b.String()), 0o644)
	m := newMemStore()
	if _, err := Import(context.Background(), ImportOptions{Paths: []string{dir}, Store: m, KeepLines: 3}); err != nil {
		t.Fatal(err)
	}
	got := map[string][]int{}
	for _, l := range m.lines {
		got[l.Service] = append(got[l.Service], l.Seen.Second())
		if strings.Contains(l.Raw, "hunter") {
			t.Errorf("secret not masked: %q", l.Raw)
		}
	}
	want := map[string][]int{"a": {44, 46, 48}, "b": {45, 47, 49}}
	for svc, secs := range want {
		g := append([]int(nil), got[svc]...)
		sort.Ints(g)
		if fmt.Sprint(g) != fmt.Sprint(secs) {
			t.Errorf("service %s kept seconds %v, want %v", svc, g, secs)
		}
	}
}

func TestKeeperWritesEarlyAndKeepsRanking(t *testing.T) {
	var written []store.Line
	k := newKeeper(2, func(ls []store.Line) error { written = append(written, ls...); return nil })
	at := func(s int) store.Line {
		return store.Line{Service: "s", Seen: time.Date(2026, 1, 1, 0, 0, s, 0, time.UTC), Raw: "x"}
	}
	k.add(at(5))
	k.add(at(9))
	k.write()    // as if the buffer filled up
	k.add(at(1)) // older than both kept lines: dropped
	k.add(at(7)) // pushes out 5
	k.write()
	var secs []int
	for _, l := range written {
		secs = append(secs, l.Seen.Second())
	}
	if fmt.Sprint(secs) != "[5 9 7]" {
		t.Errorf("written %v, want [5 9 7]", secs)
	}
}
