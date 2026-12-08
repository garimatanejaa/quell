package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

type result struct {
	Lines    int `json:"lines"`
	Patterns int `json:"patterns"`
	Shown    []struct {
		Template string `json:"template"`
		Count    int    `json:"count"`
		Level    string `json:"level"`
		IsError  bool   `json:"is_error"`
		Sample   string `json:"sample"`
	} `json:"shown"`
}

func runJSON(t *testing.T, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	if err := run(append([]string{"patterns", "--json"}, args...), strings.NewReader(""), &out, &errb); err != nil {
		t.Fatalf("run: %v\n%s", err, errb.String())
	}
	var r result
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out.String())
	}
	return r
}

// testdata/app.log is a made-up service log: ~1,800 noisy lines with
// three payment timeouts (each with a Java stack trace) buried inside.
func TestSampleLogCompresses(t *testing.T) {
	r := runJSON(t, "-n", "0", "../../testdata/app.log")
	if r.Lines < 1800 {
		t.Fatalf("read %d records, want at least 1800", r.Lines)
	}
	if r.Patterns > 15 {
		for _, p := range r.Shown {
			t.Logf("%5d %s", p.Count, p.Template)
		}
		t.Errorf("got %d patterns, want at most 15", r.Patterns)
	}
}

func TestErrorsFilterFindsTheTimeout(t *testing.T) {
	r := runJSON(t, "--errors", "../../testdata/app.log")
	if len(r.Shown) != 1 {
		t.Fatalf("got %d error patterns, want 1: %+v", len(r.Shown), r.Shown)
	}
	p := r.Shown[0]
	if p.Count != 3 || !strings.Contains(p.Template, "Payment timeout for order <num>") {
		t.Errorf("error pattern = %d× %q", p.Count, p.Template)
	}
	if !strings.Contains(p.Sample, "Gateway.java:88") {
		t.Errorf("sample lost its stack trace: %q", p.Sample)
	}
}

func TestNoSecretInOutput(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"patterns", "--json", "-n", "0", "../../testdata/app.log"}, nil, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "sk_live_") {
		t.Error("a secret from the log reached the output")
	}
}

func TestTableOutput(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"patterns", "-n", "3"}, strings.NewReader("a 1\na 2\na 3\nERROR b failed\n"), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"4 lines → 2 patterns", "a <num>", "! ", "ERROR"} {
		if !strings.Contains(s, want) {
			t.Errorf("table missing %q:\n%s", want, s)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	if err := run([]string{"nope"}, nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Error("want an error for an unknown command")
	}
}
