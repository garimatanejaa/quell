package query

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/store"
)

var now = time.Date(2026, 12, 9, 14, 0, 0, 0, time.Local)

type fakeSource struct {
	ps    []patterns.Pattern
	lines []store.Line
}

func (f *fakeSource) Patterns(context.Context) ([]patterns.Pattern, error) { return f.ps, nil }

func (f *fakeSource) Lines(_ context.Context, id, limit int) ([]store.Line, error) {
	var out []store.Line
	for _, l := range f.lines {
		if l.PatternID == id && len(out) < limit {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeSource) SearchLines(_ context.Context, text string, skip []int, limit int) ([]store.Line, error) {
	var out []store.Line
	for _, l := range f.lines {
		skipped := false
		for _, id := range skip {
			skipped = skipped || id == l.PatternID
		}
		if !skipped && strings.Contains(strings.ToLower(l.Raw), strings.ToLower(text)) && len(out) < limit {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeSource) Trace(_ context.Context, id string, limit int) ([]store.Line, error) {
	var out []store.Line
	for _, l := range f.lines {
		if l.TraceID == id && len(out) < limit {
			out = append(out, l)
		}
	}
	return out, nil
}

func service() *Service {
	src := &fakeSource{
		ps: []patterns.Pattern{
			{ID: 1, Template: "Entering function getUser with id <num>", Count: 900, Level: "DEBUG",
				FirstSeen: now.Add(-3 * time.Hour), LastSeen: now, Source: "/app/app.log", First: 1},
			{ID: 2, Template: "Payment timeout for order <num> after <num>ms", Count: 3, Level: "ERROR", IsError: true,
				FirstSeen: now.Add(-20 * time.Minute), LastSeen: now.Add(-5 * time.Minute), Source: "/app/app.log", First: 902,
				Sample: "ERROR Payment timeout for order 14963 after 30000ms\n\tat Gateway.charge(Gateway.java:88)",
				Slots:  []patterns.Slot{{Index: 0, Name: "order", Kind: "num", Values: map[string]int{"14963": 3}, Seen: 3}}},
			{ID: 3, Template: "db pool exhausted", Count: 1, Level: "ERROR", IsError: true,
				FirstSeen: now.Add(-2 * time.Hour), LastSeen: now.Add(-2 * time.Hour), Source: "/app/app.log", First: 50},
		},
		lines: []store.Line{
			{PatternID: 2, Seen: now.Add(-5 * time.Minute), Source: "/app/app.log", Line: 1500,
				Raw: "ERROR Payment timeout for order 14963 req=abc123 after 30000ms"},
			{PatternID: 1, Seen: now.Add(-5 * time.Minute), Source: "/app/app.log", Line: 1499,
				Raw: "DEBUG Entering function getUser with id 7 req=abc123"},
		},
	}
	s := New(src)
	s.Now = func() time.Time { return now }
	return s
}

func mustContain(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func TestOverview(t *testing.T) {
	got, err := service().Overview(context.Background(), 2, "")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "904 log lines in 3 patterns", "Error patterns (2)", "#2 3×", "... 1 more", "first at app.log:902")
	if strings.Index(got, "Payment timeout") > strings.Index(got, "db pool exhausted") {
		t.Error("most recent error should come first")
	}
}

func TestErrorsSince(t *testing.T) {
	got, err := service().Errors(context.Background(), "1h", "")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "1 error pattern(s) since", "Payment timeout", "Gateway.java:88", "order: 14963 (3×)")
	if strings.Contains(got, "db pool") {
		t.Error("error last seen 2h ago should be left out of the last hour")
	}
}

func TestNewPatterns(t *testing.T) {
	got, err := service().NewPatterns(context.Background(), "30m")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "1 new pattern(s)", "Payment timeout")
	if _, err := service().NewPatterns(context.Background(), ""); err == nil {
		t.Error("want an error when since is missing")
	}
}

func TestPatternLinesAndSearch(t *testing.T) {
	s := service()
	got, err := s.PatternLines(context.Background(), 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "app.log:1500", "req=abc123")
	if _, err := s.PatternLines(context.Background(), 99, 5); err == nil {
		t.Error("want an error for an unknown pattern")
	}

	got, _ = s.Search(context.Background(), "ABC123", 10, false)
	mustContain(t, got, "2 line(s)")
	got, _ = s.Search(context.Background(), "abc123", 10, true)
	mustContain(t, got, "1 line(s)", "Payment timeout")
}

func TestParseSince(t *testing.T) {
	cases := map[string]time.Time{
		"":                          {},
		"90m":                       now.Add(-90 * time.Minute),
		"2d":                        now.AddDate(0, 0, -2),
		"13:30":                     time.Date(2026, 12, 9, 13, 30, 0, 0, time.Local),
		"2026-12-09T08:00:00+00:00": time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC),
	}
	for in, want := range cases {
		got, err := ParseSince(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseSince(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseSince("yesterday-ish", now); err == nil {
		t.Error("want an error for unreadable input")
	}
}

func noisySource() *fakeSource {
	src := &fakeSource{}
	src.ps = []patterns.Pattern{
		{ID: 1, Template: "[PartnerBookingCacheService] Evicting cache for <num> partners", Count: 165, Level: "INFO",
			Next: map[int]int{2: 165}, LastSeen: now},
		{ID: 2, Template: "[PartnerBookingCacheService] Evicted cache for partnerId: <num>", Count: 165, Level: "INFO",
			Logger: "service.cache.PartnerBookingCacheService", LastSeen: now},
		{ID: 3, Template: "user <num> logged in", Count: 100, Level: "INFO", LastSeen: now},
	}
	return src
}

func TestNoiseWithoutCode(t *testing.T) {
	s := New(noisySource())
	s.Now = func() time.Time { return now }
	got, err := s.Noise(context.Background(), 5, "")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "Logged twice for one event", "code query: PartnerBookingCacheService", "quell_match_code", "many more tokens")
}

func TestMatchCode(t *testing.T) {
	s := New(noisySource())
	hits := []codemap.Snippet{
		{Repo: "booking-service", File: "src/PartnerBookingCacheService.java", Line: 130,
			Code: "for (Long id : ids) {\n    log.info(\"[PartnerBookingCacheService] Evicted cache for partnerId: {}\", id);\n}"},
	}
	got, err := s.MatchCode(context.Background(), 2, hits)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "booking-service:src/PartnerBookingCacheService.java:131")
	if _, err := s.MatchCode(context.Background(), 2, nil); err == nil {
		t.Error("want an error with no hits")
	}
}

func TestTraceAcrossServices(t *testing.T) {
	t0 := now.Add(-time.Minute)
	src := &fakeSource{
		ps: []patterns.Pattern{
			{ID: 1, Template: "checkout started for cart <num>", Count: 10, Service: "checkout"},
			{ID: 2, Template: "charge failed: card declined", Count: 2, Service: "payments", IsError: true, Level: "ERROR"},
		},
		lines: []store.Line{
			{PatternID: 1, Seen: t0, Service: "checkout", TraceID: "t1", Raw: "INFO checkout started for cart 7"},
			{PatternID: 2, Seen: t0.Add(150 * time.Millisecond), Service: "payments", TraceID: "t1", Raw: "ERROR charge failed: card declined"},
			{PatternID: 1, Seen: t0, Service: "checkout", TraceID: "t2", Raw: "INFO checkout started for cart 8"},
		},
	}
	s := &Service{Src: src, Now: func() time.Time { return now }}
	got, err := s.Trace(context.Background(), "t1", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2 line(s) from checkout → payments", "+0ms", "+150ms", "payments #2  ERROR charge failed"} {
		if !strings.Contains(got, want) {
			t.Errorf("trace lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "cart 8") {
		t.Errorf("another trace's line leaked in:\n%s", got)
	}

	got, _ = s.Overview(context.Background(), 5, "")
	if !strings.Contains(got, "Services: checkout 10 lines, payments 2 lines (1 error patterns)") || !strings.Contains(got, "[payments]") {
		t.Errorf("overview:\n%s", got)
	}
	got, _ = s.Overview(context.Background(), 5, "payments")
	if strings.Contains(got, "checkout started") {
		t.Errorf("service filter:\n%s", got)
	}
	if _, err := s.Errors(context.Background(), "", "nope"); err == nil || !strings.Contains(err.Error(), "checkout, payments") {
		t.Errorf("unknown service: %v", err)
	}
}

func TestFixCodeFromHits(t *testing.T) {
	s := New(noisySource())
	hits := []codemap.Snippet{
		{Repo: "booking-service", File: "src/PartnerBookingCacheService.java", Line: 128,
			Code: "    for (Long id : ids) {\n        cache.remove(id);\n        log.info(\"[PartnerBookingCacheService] Evicted cache for partnerId: {}\", id);\n    }"},
	}
	got, err := s.FixCode(context.Background(), 2, hits)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, got, "Remove duplicate log line in PartnerBookingCacheService.java",
		"File: booking-service: src/PartnerBookingCacheService.java, line 130",
		`log.info("[PartnerBookingCacheService] Evicted cache`, "with nothing (delete them).", "Commit message:")

	if _, err := s.FixCode(context.Background(), 1, hits); err == nil || !strings.Contains(err.Error(), "the duplicate to change is #2") {
		t.Errorf("keep-side id: %v", err)
	}
}
