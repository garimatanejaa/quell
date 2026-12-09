package ui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/store"
)

type fake struct{}

var t0 = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func (fake) Patterns(context.Context) ([]patterns.Pattern, error) {
	return []patterns.Pattern{
		{ID: 1, Template: "checkout started for cart <num>", Count: 900, Level: "INFO", Service: "checkout", FirstSeen: t0, LastSeen: t0.Add(time.Hour)},
		{ID: 2, Template: "charge failed: card declined", Count: 3, Level: "ERROR", IsError: true, Service: "payments", FirstSeen: t0.Add(50 * time.Minute), LastSeen: t0.Add(time.Hour)},
	}, nil
}
func (fake) Lines(_ context.Context, id, _ int) ([]store.Line, error) {
	return []store.Line{{PatternID: id, Seen: t0, Raw: "<script>alert(1)</script>", Service: "payments", TraceID: "abc12345"}}, nil
}
func (fake) SearchLines(context.Context, string, []int, int) ([]store.Line, error) { return nil, nil }
func (fake) Trace(_ context.Context, id string, _ int) ([]store.Line, error) {
	return []store.Line{{PatternID: 2, Seen: t0, Raw: "ERROR charge failed", Service: "payments", TraceID: id}}, nil
}

func get(t *testing.T, h http.Handler, host, path string, v any) int {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if v != nil && rec.Code == 200 {
		if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
			t.Fatalf("%s: %v\n%s", path, err, rec.Body.String())
		}
	}
	return rec.Code
}

func TestAPI(t *testing.T) {
	h := Handler(fake{})
	var s summary
	if get(t, h, "localhost:7777", "/api/summary", &s) != 200 || s.Lines != 903 || len(s.Services) != 2 || s.Errors != 1 {
		t.Errorf("summary = %+v", s)
	}
	var ps []Pattern
	get(t, h, "localhost:7777", "/api/patterns?errors=1", &ps)
	if len(ps) != 1 || ps[0].ID != 2 || !ps[0].New {
		t.Errorf("errors = %+v", ps)
	}
	get(t, h, "127.0.0.1:7777", "/api/patterns?service=checkout", &ps)
	if len(ps) != 1 || ps[0].Service != "checkout" || ps[0].New {
		t.Errorf("checkout = %+v", ps)
	}
	var ls []Line
	get(t, h, "localhost", "/api/trace/abc12345", &ls)
	if len(ls) != 1 || ls[0].TraceID != "abc12345" {
		t.Errorf("trace = %+v", ls)
	}
	var n struct {
		Lines    int       `json:"lines"`
		Findings []Finding `json:"findings"`
	}
	if get(t, h, "localhost", "/api/noise", &n) != 200 || n.Lines != 903 {
		t.Errorf("noise = %+v", n)
	}
}

func TestPage(t *testing.T) {
	h := Handler(fake{})
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "localhost:7777"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != 200 || !strings.Contains(string(body), "<title>Quell</title>") || rec.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("page: %d %q", rec.Code, rec.Header())
	}
}

// Another site that points its own name at 127.0.0.1 can't read the logs.
func TestOnlyLocalhost(t *testing.T) {
	if code := get(t, Handler(fake{}), "evil.example:7777", "/api/summary", nil); code != http.StatusForbidden {
		t.Errorf("code = %d", code)
	}
}
