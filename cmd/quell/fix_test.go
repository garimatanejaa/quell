package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garimatanejaa/quell/internal/fix"
)

const userJS = `export function getUser(id) {
  console.log("Entering function getUser with id " + id);
  const u = cache.get(id);
  console.log("Exiting function getUser");
  return u;
}
`

// usersLog writes an INFO log where the two getUser lines are most lines,
// with a few others, and returns its path.
func usersLog(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "2026-12-09T10:00:%02d.000Z INFO Entering function getUser with id %d\n", i%60, 1000+i%3)
		fmt.Fprintf(&b, "2026-12-09T10:00:%02d.000Z INFO Exiting function getUser\n", i%60)
		if i%10 == 0 {
			fmt.Fprintf(&b, "2026-12-09T10:00:%02d.000Z INFO Order %d shipped to warehouse %d\n", i%60, i, i%7)
		}
	}
	p := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func jsRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "users.js"), []byte(userJS), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestFixPrintsADiff(t *testing.T) {
	root := jsRepo(t)
	logs := usersLog(t)
	var out, errb bytes.Buffer
	err := runFix([]string{"--demote", "--repo", root, logs}, strings.NewReader(""), &out, &errb, fix.Exec)
	if err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	diff := out.String()
	for _, want := range []string{"--- a/users.js", `+  console.debug("Entering function getUser`, `+  console.debug("Exiting function getUser");`} {
		if !strings.Contains(diff, want) {
			t.Errorf("diff lacks %q:\n%s\nstderr:\n%s", want, diff, errb.String())
		}
	}
	if b, _ := os.ReadFile(filepath.Join(root, "users.js")); string(b) != userJS {
		t.Error("diff mode changed the file")
	}

	// Without --demote nothing in this log is safe to change.
	out.Reset()
	errb.Reset()
	if err := runFix([]string{"--repo", root, logs}, strings.NewReader(""), &out, &errb, fix.Exec); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 || !strings.Contains(errb.String(), "Nothing to change") {
		t.Errorf("stdout %q stderr %q", out.String(), errb.String())
	}
}

func TestFixBranchCommitsEachFinding(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := jsRepo(t)
	logs := usersLog(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "test")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "test@example.com")
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := fix.Exec(root, "", "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "init")

	var out, errb bytes.Buffer
	err := runFix([]string{"--demote", "--branch", "--name", "quell/test", "--repo", root, logs}, strings.NewReader(""), &out, &errb, fix.Exec)
	if err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	if b := git("rev-parse", "--abbrev-ref", "HEAD"); b != "quell/test" {
		t.Errorf("on branch %q", b)
	}
	if n := git("rev-list", "--count", "main..quell/test"); n != "2" {
		t.Errorf("%s commits, want 2", n)
	}
	if msg := git("log", "-1", "--format=%B"); !strings.Contains(msg, "at DEBUG in users.js") || !strings.Contains(msg, "Found by quell fix") {
		t.Errorf("commit message:\n%s", msg)
	}
	b, _ := os.ReadFile(filepath.Join(root, "users.js"))
	if strings.Count(string(b), "console.debug(") != 2 {
		t.Errorf("users.js:\n%s", b)
	}

	// A dirty tree is refused.
	os.WriteFile(filepath.Join(root, "users.js"), []byte(userJS+"// edit\n"), 0o644)
	if err := runFix([]string{"--demote", "--branch", "--repo", root, logs}, strings.NewReader(""), &out, &errb, fix.Exec); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Errorf("dirty tree: err = %v", err)
	}
}

func TestFixEveryServiceWithRepos(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "test")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "test@example.com")
	}
	tmp := t.TempDir()
	newRepo := func(dir, file, body string) {
		t.Helper()
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644)
		for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-q", "-m", "init"}} {
			if _, err := fix.Exec(dir, "", "git", args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	repos := filepath.Join(tmp, "src")
	// orders is checked out already; payments only exists upstream.
	newRepo(filepath.Join(repos, "orders"), "orders.py", "def run(items):\n    for it in items:\n        logger.info(\"reserving stock line %s\", it.sku)\n")
	newRepo(filepath.Join(tmp, "upstream", "payments"), "pay.go",
		"package pay\n\nfunc charge(items []Item) {\n\tfor _, it := range items {\n\t\tslog.Info(\"charging card line\", \"item\", it.ID)\n\t}\n}\n")

	var b strings.Builder
	for i := 0; i < 60; i++ {
		tr := fmt.Sprintf("trace_id=%016x", i+1)
		for k := 0; k < 4; k++ {
			fmt.Fprintf(&b, `{"msg":"reserving stock line SKU-%d %s","app":"orders","level":"info"}`+"\n", k, tr)
			fmt.Fprintf(&b, `{"msg":"charging card line item=%d %s","app":"payments","level":"info"}`+"\n", k, tr)
		}
		fmt.Fprintf(&b, `{"msg":"order %d placed %s","app":"orders","level":"info"}`+"\n", i, tr)
	}
	logs := filepath.Join(tmp, "app.log")
	os.WriteFile(logs, []byte(b.String()), 0o644)

	var out, errb bytes.Buffer
	err := runFix([]string{"--repos", repos, "--clone", "file://" + filepath.Join(tmp, "upstream") + "/{service}",
		"--branch", "--name", "quell/test", logs}, strings.NewReader(""), &out, &errb, fix.Exec)
	if err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	for svc, file := range map[string]string{"orders": "orders.py", "payments": "pay.go"} {
		body, err := os.ReadFile(filepath.Join(repos, svc, file))
		if err != nil {
			t.Fatalf("%s: %v\n%s", svc, err, errb.String())
		}
		if !strings.Contains(string(body), "Debug(") && !strings.Contains(string(body), ".debug(") {
			t.Errorf("%s/%s not changed:\n%s\nstderr:\n%s", svc, file, body, errb.String())
		}
	}
	if !strings.Contains(errb.String(), "cloning file://") {
		t.Errorf("payments should have been cloned:\n%s", errb.String())
	}
}

func TestFixCheckDropsChangesThatBreakIt(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := jsRepo(t)
	logs := usersLog(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "test")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "test@example.com")
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-q", "-m", "init"}} {
		if _, err := fix.Exec(root, "", "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	// A "test suite" that needs the Exiting line logged with console.log.
	check := `grep -q 'console.log("Exiting' users.js || { echo "test: exit log missing"; exit 1; }`
	var out, errb bytes.Buffer
	err := runFix([]string{"--demote", "--branch", "--name", "quell/check", "--check", check, "--repo", root, logs},
		strings.NewReader(""), &out, &errb, fix.Exec)
	if err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	body, _ := os.ReadFile(filepath.Join(root, "users.js"))
	if !strings.Contains(string(body), `console.debug("Entering`) || !strings.Contains(string(body), `console.log("Exiting`) {
		t.Errorf("users.js:\n%s", body)
	}
	if n, _ := fix.Exec(root, "", "git", "rev-list", "--count", "main..quell/check"); n != "1" {
		t.Errorf("%s commits, want 1", n)
	}
	if !strings.Contains(errb.String(), "dropped users.js:4: breaks the check: test: exit log missing") {
		t.Errorf("stderr:\n%s", errb.String())
	}
	if st, _ := fix.Exec(root, "", "git", "status", "--porcelain"); st != "" {
		t.Errorf("working tree left dirty: %q", st)
	}

	// A check that fails before any change stops before branching.
	fix.Exec(root, "", "git", "checkout", "-q", "main")
	errb.Reset()
	err = runFix([]string{"--demote", "--branch", "--name", "quell/never", "--check", "exit 3", "--repo", root, logs},
		strings.NewReader(""), &out, &errb, fix.Exec)
	if err == nil || !strings.Contains(err.Error(), "fails before any change") {
		t.Errorf("err = %v", err)
	}
	if b, _ := fix.Exec(root, "", "git", "branch", "--list", "quell/never"); b != "" {
		t.Errorf("branch made anyway: %q", b)
	}
}
