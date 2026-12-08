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
		fmt.Fprintf(&b, "2026-12-09T10:00:%02d.000Z INFO Entering function getUser with id %d\n", i%60, 1000+i)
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
