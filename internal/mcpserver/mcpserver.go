// Package mcpserver exposes Quell's saved patterns to coding agents such
// as Claude Code and Codex over the Model Context Protocol (MCP).
//
// The tools are read-only. Answers are short plain text (see package
// query), because agents pay for every token they read.
package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/garimatanejaa/quell/internal/query"
)

const instructions = `Quell groups this project's logs into patterns: lines that are the same
message with different values (IDs, numbers, times) count as one pattern.
Use these tools instead of reading raw log files when debugging.
Start with quell_overview or quell_errors, then quell_pattern_lines for the
raw lines behind a pattern, or quell_search to follow one request ID.
The logs come from "quell watch", which must be running to see new lines.`

type overviewIn struct {
	Top int `json:"top,omitempty" jsonschema:"how many of the largest patterns to list; default 10"`
}

type errorsIn struct {
	Since string `json:"since,omitempty" jsonschema:"only errors seen since then: a duration back from now like 30m or 2h, a clock time today like 14:05, or an RFC 3339 timestamp; empty for all"`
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

// New returns an MCP server answering from svc.
func New(svc *query.Service, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "quell", Version: version}, &mcp.ServerOptions{Instructions: instructions})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_overview",
		Description: "Summary of this project's logs: every error pattern (most recent first), then the largest patterns by volume, with counts and ids.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in overviewIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Overview(ctx, in.Top))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "quell_errors",
		Description: "Error patterns in this project's logs, most recent first, each with an example line and its stack trace. Optionally only those seen since a time.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in errorsIn) (*mcp.CallToolResult, any, error) {
		return text(svc.Errors(ctx, in.Since))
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

	return s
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
