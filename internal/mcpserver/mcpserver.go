// Package mcpserver exposes Quell's saved patterns to coding agents such
// as Claude Code and Codex over the Model Context Protocol (MCP).
//
// The tools are read-only. Answers are short plain text (see package
// query), because agents pay for every token they read.
package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/query"
)

const instructions = `Quell groups this project's logs into patterns: lines that are the same
message with different values (IDs, numbers, times) count as one pattern.
Use these tools instead of reading raw log files when debugging.
Start with quell_overview or quell_errors, then quell_pattern_lines for the
raw lines behind a pattern. To follow one request across services, take its
trace ID from a line and call quell_trace; quell_search finds lines by any text.
When the logs come from several services, pass service to narrow a tool to one.
To find log lines worth removing, use quell_noise. To find the code that writes a
pattern: if you have a code-search MCP tool (any code index), run the finding's code
query with it and pass the hits to quell_match_code, or to quell_fix_code for the exact
edit. Prefer that over grepping repos, which costs far more tokens.
The logs come from "quell watch" (live files) or "quell import" (exports).`

type overviewIn struct {
	Top     int    `json:"top,omitempty" jsonschema:"how many of the largest patterns to list; default 10"`
	Service string `json:"service,omitempty" jsonschema:"only this service's patterns, as named in quell_overview; empty for all services"`
}

type errorsIn struct {
	Since   string `json:"since,omitempty" jsonschema:"only errors seen since then: a duration back from now like 30m or 2h, a clock time today like 14:05, or an RFC 3339 timestamp; empty for all"`
	Service string `json:"service,omitempty" jsonschema:"only this service's patterns, as named in quell_overview; empty for all services"`
}

type traceIn struct {
	TraceID string `json:"trace_id" jsonschema:"the trace or request ID, as written in the log lines (trace_id=...)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"most lines to return, oldest first; default 200, at most 500"`
}

type newIn struct {
	Since string `json:"since" jsonschema:"since when: a duration back from now like 30m or 2h, a clock time today like 14:05, or an RFC 3339 timestamp such as the time of a deploy"`
}

type linesIn struct {
	PatternID int `json:"pattern_id" jsonschema:"the pattern's id, the number after # in other tools' output"`
	Limit     int `json:"limit,omitempty" jsonschema:"how many raw lines to return, newest first; default 5"`
}

type searchIn struct {
	Text      string `json:"text" jsonschema:"text to find in raw log lines, case insensitive, such as a request ID, order number or error message"`
	Limit     int    `json:"limit,omitempty" jsonschema:"how many lines to return, newest first; default 20"`
	HideNoisy bool   `json:"hide_noisy,omitempty" jsonschema:"skip lines from the largest non-error patterns"`
}

type noiseIn struct {
	Top     int    `json:"top,omitempty" jsonschema:"how many findings to list, biggest savings first; default 10"`
	Service string `json:"service,omitempty" jsonschema:"only this service's patterns, as named in quell_overview; empty for all services"`
}

type hitIn struct {
	Repo string `json:"repo,omitempty" jsonschema:"repository or service the hit is from, if known"`
	File string `json:"file" jsonschema:"file path of the hit"`
	Line int    `json:"line,omitempty" jsonschema:"the file line the code starts on; 1 if it starts at the top"`
	Code string `json:"code" jsonschema:"the code text of the hit, as the code-search tool returned it"`
}

type matchIn struct {
	PatternID int     `json:"pattern_id" jsonschema:"the pattern's id, the number after # in quell_noise or other tools"`
	Hits      []hitIn `json:"hits" jsonschema:"hits from a code-search tool, run with the finding's code query"`
}

// New returns an MCP server answering from svc.
func New(svc *query.Service, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "quell", Version: version}, &mcp.ServerOptions{Instructions: instructions})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_overview",
		Description: "Summary of this project's logs: every error pattern (most recent first), then the largest patterns by volume, with counts and ids.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in overviewIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Overview(ctx, in.Top, in.Service))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_errors",
		Description: "Error patterns in this project's logs, most recent first, each with an example line and its stack trace. Optionally only those seen since a time.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in errorsIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Errors(ctx, in.Since, in.Service))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_new_patterns",
		Description: "Log patterns that first appeared since a time, errors first. Use it to see what changed after a deploy or code change.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in newIn) (*mcp.CallToolResult, any, error) {
		return text(svc.NewPatterns(ctx, in.Since))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_pattern_lines",
		Description: "The latest raw log lines behind one pattern, with file, line number and time. Secrets are masked.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in linesIn) (*mcp.CallToolResult, any, error) {
		return text(svc.PatternLines(ctx, in.PatternID, in.Limit))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_search",
		Description: "Find raw log lines containing some text, such as a request ID, to follow one request across the logs. Newest first; secrets are masked.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Search(ctx, in.Text, in.Limit, in.HideNoisy))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "quell_trace",
		Description: "Every kept log line of one request (trace ID) from all services, oldest first, with the time since the request began. " +
			"Use it to follow a failing request end to end: which service it passed through, in what order, and where it broke.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in traceIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Trace(ctx, in.TraceID, in.Limit))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "quell_noise",
		Description: "Log lines worth removing: the same event logged twice, lines logged many times per request, high-volume lines, and fields that never change. " +
			"Biggest savings first, each with the code that writes it (when Quell has a local checkout) or a code query to run with a code-search tool.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in noiseIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Noise(ctx, in.Top, in.Service))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "quell_match_code",
		Description: "Given hits from any code-search tool (file, code, and the line the code starts on), returns the exact file and line " +
			"of the log statement that writes a pattern. Use it after running a quell_noise code query.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in matchIn) (*mcp.CallToolResult, any, error) {
		return text(svc.MatchCode(ctx, in.PatternID, snippets(in.Hits)))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "quell_fix_code",
		Description: "Given a quell_noise finding's pattern id and hits from any code-search tool, returns the exact edit that fixes it: " +
			"the file and line, the lines to replace and what to put instead (delete a duplicate, or lower the level to DEBUG), and a commit message. " +
			"Use it to fix noise in any service's repository; then make the edit with your own file tools.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in matchIn) (*mcp.CallToolResult, any, error) {
		return text(svc.FixCode(ctx, in.PatternID, snippets(in.Hits)))
	})

	return s
}

func snippets(in []hitIn) []codemap.Snippet {
	hits := make([]codemap.Snippet, len(in))
	for i, h := range in {
		hits[i] = codemap.Snippet{Repo: h.Repo, File: h.File, Line: h.Line, Code: h.Code}
	}
	return hits
}

// text wraps a query answer as a tool result. An error becomes a tool
// error the agent can read, not a protocol failure.
func text(s string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}, nil, nil
}

// Serve runs the server over standard input and output until ctx is done
// or the client disconnects.
func Serve(ctx context.Context, svc *query.Service, version string) error {
	return New(svc, version).Run(ctx, &mcp.StdioTransport{})
}
