package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/query"
	"github.com/garimatanejaa/quell/internal/store"
)

type fakeSource struct{}

func (fakeSource) Patterns(context.Context) ([]patterns.Pattern, error) {
	now := time.Now()
	return []patterns.Pattern{
		{ID: 1, Template: "user <num> logged in", Count: 2, Level: "INFO", FirstSeen: now, LastSeen: now, Source: "/tmp/app.log", First: 1},
		{ID: 2, Template: "payment failed for order <num>", Count: 1, Level: "ERROR", IsError: true,
			FirstSeen: now, LastSeen: now, Source: "/tmp/app.log", First: 3, Sample: "ERROR payment failed for order 77"},
	}, nil
}

func (fakeSource) Lines(context.Context, int, int) ([]store.Line, error) {
	return []store.Line{{PatternID: 2, Seen: time.Now(), Source: "/tmp/app.log", Line: 3, Raw: "ERROR payment failed for order 77"}}, nil
}

func (fakeSource) Trace(_ context.Context, id string, _ int) ([]store.Line, error) {
	if id != "abc123" {
		return nil, nil
	}
	return []store.Line{{PatternID: 2, Service: "payments", TraceID: id, Raw: "ERROR payment failed"}}, nil
}

func (fakeSource) SearchLines(context.Context, string, []int, int) ([]store.Line, error) {
	return nil, nil
}

func connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	srv := New(query.New(fakeSource{}), "test")
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestListsTools(t *testing.T) {
	res, err := connect(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"quell_overview": false, "quell_errors": false, "quell_new_patterns": false,
		"quell_pattern_lines": false, "quell_search": false, "quell_noise": false, "quell_match_code": false, "quell_trace": false, "quell_fix_code": false}
	for _, tool := range res.Tools {
		if _, ok := want[tool.Name]; ok {
			want[tool.Name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tool %s not listed", name)
		}
	}
}

func TestToolCalls(t *testing.T) {
	cs := connect(t)
	got, isErr := call(t, cs, "quell_errors", map[string]any{"since": "1h"})
	if isErr || !strings.Contains(got, "payment failed for order <num>") {
		t.Errorf("quell_errors = %q (error %v)", got, isErr)
	}
	got, isErr = call(t, cs, "quell_pattern_lines", map[string]any{"pattern_id": 2})
	if isErr || !strings.Contains(got, "app.log:3") {
		t.Errorf("quell_pattern_lines = %q (error %v)", got, isErr)
	}
	got, isErr = call(t, cs, "quell_match_code", map[string]any{"pattern_id": 2, "hits": []map[string]any{
		{"file": "Pay.java", "line": 40, "code": "log.error(\"payment failed for order {}\", id);"}}})
	if isErr || !strings.Contains(got, "Pay.java:40") {
		t.Errorf("quell_match_code = %q (error %v)", got, isErr)
	}
	// A bad argument comes back as a tool error the agent can read.
	got, isErr = call(t, cs, "quell_trace", map[string]any{"trace_id": "abc123"})
	if isErr || !strings.Contains(got, "payments #2  ERROR payment failed") {
		t.Errorf("quell_trace = %q (error %v)", got, isErr)
	}
	got, isErr = call(t, cs, "quell_new_patterns", map[string]any{"since": "not a time"})
	if !isErr || !strings.Contains(got, "can't read") {
		t.Errorf("bad since = %q (error %v); want a readable tool error", got, isErr)
	}
}
