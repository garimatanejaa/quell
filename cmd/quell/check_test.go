package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// noisyRun is testdata/app.log with a new debug line written inside a
// loop, the kind of logging a coding agent leaves behind.
func noisyRun(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../testdata/app.log")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.Write(data)
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "2026-12-08T11:00:%02d.000Z DEBUG Cache lookup for key user-%d took %dms\n", i%60, 100+i, i%7)
	}
	return b.String()
}

func check(t *testing.T, stdin string, env map[string]string, args ...string) (string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := runCheck(args, strings.NewReader(stdin), &out, &errb, func(k string) string { return env[k] })
	return out.String() + errb.String(), err
}

func TestCheckUpdateThenPass(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quell-baseline.json")
	out, err := check(t, "", nil, "--update", "--baseline", path, "../../testdata/app.log")
	if err != nil {
		t.Fatalf("update: %v\n%s", err, out)
	}
	if !strings.Contains(out, "saved 1,804 lines in 10 patterns") {
		t.Errorf("update output:\n%s", out)
	}
	out, err = check(t, "", nil, "--baseline", path, "../../testdata/app.log")
	if err != nil || !strings.Contains(out, "OK: no noisy new log lines") {
		t.Errorf("same logs: err %v\n%s", err, out)
	}
}

func TestCheckFailsOnNoisyLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "quell-baseline.json")
	if _, err := check(t, "", nil, "--update", "--baseline", path, "../../testdata/app.log"); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "repo")
	os.MkdirAll(repo, 0o755)
	os.WriteFile(filepath.Join(repo, "cache.go"), []byte("package cache\n\nimport \"log/slog\"\n\nfunc Get(key string) {\n\tslog.Debug(\"Cache lookup for key\", \"key\", key)\n}\n"), 0o644)

	out, err := check(t, noisyRun(t), nil, "--baseline", path, "--repo", repo)
	if !errors.Is(err, errCheckFailed) {
		t.Fatalf("err = %v, want the check to fail\n%s", err, out)
	}
	for _, want := range []string{"FAIL: 1 noisy log line", "New line, written 60 times", "Cache lookup for key user-<num> took <num>ms", "code: cache.go:6", "quell check --update"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	// Inside GitHub Actions it also annotates the line of code.
	out, _ = check(t, noisyRun(t), map[string]string{"GITHUB_ACTIONS": "true"}, "--baseline", path, "--repo", repo)
	if !strings.Contains(out, "/repo/cache.go,line=6,title=Noisy new log line::Written 60 times") {
		t.Errorf("no annotation:\n%s", out)
	}

	// JSON says the same, and still fails.
	out, err = check(t, noisyRun(t), nil, "--baseline", path, "--json")
	if !errors.Is(err, errCheckFailed) {
		t.Fatalf("json err = %v", err)
	}
	var r struct {
		Failed  bool `json:"failed"`
		Changes []struct {
			Kind  string `json:"kind"`
			Count int    `json:"count"`
		} `json:"changes"`
	}
	if err := json.Unmarshal([]byte(out[:strings.LastIndex(out, "}")+1]), &r); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out)
	}
	if !r.Failed || len(r.Changes) != 1 || r.Changes[0].Kind != "new" || r.Changes[0].Count != 60 {
		t.Errorf("json result %+v", r)
	}

	// So does skipping the line.
	if out, err := check(t, noisyRun(t), nil, "--baseline", path, "--ignore", "^Cache lookup"); err != nil || !strings.Contains(out, "Skipped 60 lines matched by --ignore") {
		t.Errorf("--ignore: %v\n%s", err, out)
	}
	if _, err := check(t, "", nil, "--baseline", path, "--ignore", "(", "../../testdata/app.log"); err == nil {
		t.Error("want an error for a bad --ignore expression")
	}

	// A higher limit lets it through.
	if out, err := check(t, noisyRun(t), nil, "--baseline", path, "--max-added", "100"); err != nil {
		t.Errorf("--max-added 100: %v\n%s", err, out)
	}
}

func TestCheckWithoutBaseline(t *testing.T) {
	_, err := check(t, "", nil, "--baseline", filepath.Join(t.TempDir(), "none.json"), "../../testdata/app.log")
	if err == nil || !strings.Contains(err.Error(), "quell check --update") {
		t.Errorf("err = %v, want advice to save a baseline", err)
	}
}

func TestCheckIsACommand(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"help"}, nil, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "quell check") {
		t.Errorf("help doesn't list quell check:\n%s", out.String())
	}
}

func TestEscapeAnnotation(t *testing.T) {
	if got := escapeData("50% of\nlines"); got != "50%25 of%0Alines" {
		t.Errorf("escapeData = %q", got)
	}
	if got := escapeProperty("a:b,c"); got != "a%3Ab%2Cc" {
		t.Errorf("escapeProperty = %q", got)
	}
}
