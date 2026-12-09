// Package ui serves Quell's local web page: the patterns, errors, noise
// and traces that the MCP tools give an agent, for a person to look at.
// It reads the database quell watch or quell import fills, and listens on
// localhost only, since logs can hold anything.
package ui

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/query"
	"github.com/garimatanejaa/quell/internal/store"
)

//go:embed index.html
var page []byte

// Handler serves the page and its JSON API from src.
func Handler(src query.Source) http.Handler {
	h := &handler{src: src}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		w.Write(page)
	})
	mux.HandleFunc("GET /api/summary", h.summary)
	mux.HandleFunc("GET /api/patterns", h.patterns)
	mux.HandleFunc("GET /api/patterns/{id}/lines", h.lines)
	mux.HandleFunc("GET /api/noise", h.noise)
	mux.HandleFunc("GET /api/trace/{id}", h.trace)
	mux.HandleFunc("GET /api/search", h.search)
	return localOnly(mux)
}

// localOnly refuses requests whose Host isn't this machine, so a web page
// elsewhere can't read the logs through a DNS-rebinding trick.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.HasSuffix(host, "]") {
			host = host[:i]
		}
		switch strings.Trim(host, "[]") {
		case "localhost", "127.0.0.1", "::1":
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "quell ui only answers on localhost", http.StatusForbidden)
		}
	})
}

type handler struct{ src query.Source }

func (h *handler) load(ctx context.Context, service string) ([]patterns.Pattern, error) {
	ps, err := h.src.Patterns(ctx)
	if err != nil || service == "" {
		return ps, err
	}
	out := ps[:0:0]
	for _, p := range ps {
		if p.Service == service {
			out = append(out, p)
		}
	}
	return out, nil
}

// Service is one service's totals.
type Service struct {
	Name   string `json:"name"`
	Lines  int    `json:"lines"`
	Errors int    `json:"error_patterns"`
}

type summary struct {
	Lines    int       `json:"lines"`
	Patterns int       `json:"patterns"`
	Errors   int       `json:"error_patterns"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Services []Service `json:"services"`
}

func (h *handler) summary(w http.ResponseWriter, r *http.Request) {
	ps, err := h.src.Patterns(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	var s summary
	by := map[string]*Service{}
	for _, p := range ps {
		s.Lines += p.Count
		s.Patterns++
		if s.First.IsZero() || (!p.FirstSeen.IsZero() && p.FirstSeen.Before(s.First)) {
			s.First = p.FirstSeen
		}
		if p.LastSeen.After(s.Last) {
			s.Last = p.LastSeen
		}
		sv := by[p.Service]
		if sv == nil {
			sv = &Service{Name: p.Service}
			by[p.Service] = sv
		}
		sv.Lines += p.Count
		if p.IsError {
			s.Errors++
			sv.Errors++
		}
	}
	for _, sv := range by {
		s.Services = append(s.Services, *sv)
	}
	sort.Slice(s.Services, func(i, j int) bool { return s.Services[i].Lines > s.Services[j].Lines })
	send(w, s)
}

// Pattern is a pattern as the page shows it.
type Pattern struct {
	patterns.Pattern
	Breakdown []string `json:"breakdown"`
	New       bool     `json:"new"`
}

func (h *handler) patterns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ps, err := h.load(r.Context(), q.Get("service"))
	if err != nil {
		fail(w, err)
		return
	}
	errorsOnly := q.Get("errors") == "1"
	text := strings.ToLower(q.Get("q"))
	// A pattern is new when it first showed up after the logs began: not
	// in the first 5% of the time they cover.
	first, last := earliest(ps), time.Time{}
	for _, p := range ps {
		if p.LastSeen.After(last) {
			last = p.LastSeen
		}
	}
	newAfter := first.Add(last.Sub(first) / 20)
	out := []Pattern{}
	for _, p := range ps {
		if errorsOnly && !p.IsError {
			continue
		}
		if text != "" && !strings.Contains(strings.ToLower(p.Template), text) {
			continue
		}
		out = append(out, Pattern{Pattern: p, Breakdown: p.Breakdown(), New: last.After(first) && p.FirstSeen.After(newAfter)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if errorsOnly {
			return out[i].LastSeen.After(out[j].LastSeen)
		}
		return out[i].Count > out[j].Count
	})
	send(w, out)
}

func earliest(ps []patterns.Pattern) time.Time {
	var t time.Time
	for _, p := range ps {
		if t.IsZero() || (!p.FirstSeen.IsZero() && p.FirstSeen.Before(t)) {
			t = p.FirstSeen
		}
	}
	return t
}

// Line is a raw log line as the page shows it.
type Line struct {
	PatternID int       `json:"pattern_id"`
	Seen      time.Time `json:"seen"`
	Source    string    `json:"source"`
	Line      int       `json:"line"`
	Raw       string    `json:"raw"`
	Service   string    `json:"service"`
	TraceID   string    `json:"trace_id"`
}

func toLines(ls []store.Line) []Line {
	out := make([]Line, len(ls))
	for i, l := range ls {
		out[i] = Line{l.PatternID, l.Seen, l.Source, l.Line, l.Raw, l.Service, l.TraceID}
	}
	return out
}

func limit(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return def
	}
	return min(n, max)
}

func (h *handler) lines(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad pattern id", http.StatusBadRequest)
		return
	}
	ls, err := h.src.Lines(r.Context(), id, limit(r, 20, 200))
	if err != nil {
		fail(w, err)
		return
	}
	send(w, toLines(ls))
}

func (h *handler) trace(w http.ResponseWriter, r *http.Request) {
	ls, err := h.src.Trace(r.Context(), r.PathValue("id"), limit(r, 500, 2000))
	if err != nil {
		fail(w, err)
		return
	}
	send(w, toLines(ls))
}

func (h *handler) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) < 3 {
		http.Error(w, "search for at least 3 characters", http.StatusBadRequest)
		return
	}
	ls, err := h.src.SearchLines(r.Context(), q, nil, limit(r, 100, 500))
	if err != nil {
		fail(w, err)
		return
	}
	send(w, toLines(ls))
}

// Finding is a noise finding as the page shows it.
type Finding struct {
	noise.Finding
	Title     string   `json:"title"`
	Templates []string `json:"templates"`
	Counts    []int    `json:"counts"`
}

func (h *handler) noise(w http.ResponseWriter, r *http.Request) {
	ps, err := h.load(r.Context(), r.URL.Query().Get("service"))
	if err != nil {
		fail(w, err)
		return
	}
	ptrs := make([]*patterns.Pattern, len(ps))
	for i := range ps {
		ptrs[i] = &ps[i]
	}
	rep := noise.Analyze(ptrs, noise.Options{})
	out := struct {
		noise.Report
		Findings []Finding `json:"findings"`
	}{Report: rep, Findings: []Finding{}}
	for _, f := range rep.Findings {
		v := Finding{Finding: f, Title: f.Title()}
		for _, p := range f.Patterns {
			v.Templates = append(v.Templates, p.Template)
			v.Counts = append(v.Counts, p.Count)
		}
		out.Findings = append(out.Findings, v)
	}
	send(w, out)
}

func send(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
