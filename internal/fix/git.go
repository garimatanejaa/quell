package fix

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner runs a command in a folder and returns its standard output. Tests
// replace it.
type Runner func(dir string, stdin string, name string, args ...string) (string, error)

// Exec runs commands for real.
func Exec(dir string, stdin string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", &ExecError{Cmd: name + " " + strings.Join(args, " "), Output: msg}
	}
	return strings.TrimSpace(out.String()), nil
}

// ExecError is a command that failed, with what it printed.
type ExecError struct {
	Cmd    string
	Output string
}

func (e *ExecError) Error() string { return e.Cmd + ": " + e.Output }

// output is what a failed command printed, or the error itself.
func output(err error) string {
	var e *ExecError
	if errors.As(err, &e) {
		return e.Output
	}
	return err.Error()
}

// BranchName is the default name of the branch fix creates.
func BranchName(now time.Time) string {
	return "quell/fix-logs-" + now.Format("20060102-1504")
}

// Branch creates branch in the git repository at root and commits each
// change on it, one commit per finding. It refuses to start when tracked
// files have uncommitted changes, so the commits hold only Quell's edits.
//
// With check set (a shell command such as "go build ./... && go test
// ./..."), only changes that keep it passing are committed: it must pass
// before any change, then all changes are tried together, and if that
// fails, one at a time. Changes that break it are returned as dropped.
//
// It returns the branch the repository was on before and the changes
// committed.
func Branch(run Runner, root, branch string, changes []Change, check string) (base string, kept []Change, dropped []Note, err error) {
	if _, err := run(root, "", "git", "rev-parse", "--is-inside-work-tree"); err != nil {
		return "", nil, nil, fmt.Errorf("%s is not a git repository", root)
	}
	dirty, err := run(root, "", "git", "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return "", nil, nil, err
	}
	if dirty != "" {
		return "", nil, nil, fmt.Errorf("%s has uncommitted changes; commit or stash them first", root)
	}
	if base, err = run(root, "", "git", "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return "", nil, nil, err
	}
	runCheck := func() error {
		_, err := run(root, "", "sh", "-c", "("+check+") 2>&1")
		return err
	}
	if check != "" {
		if err := runCheck(); err != nil {
			return base, nil, nil, fmt.Errorf("the check fails before any change, so it can't judge them:\n%s", tail(output(err), 15))
		}
	}
	if _, err := run(root, "", "git", "checkout", "-q", "-b", branch); err != nil {
		return base, nil, nil, err
	}
	commit := func(c Change) error {
		if _, err := run(root, "", "git", "add", "--", c.File); err != nil {
			return err
		}
		msg := c.Title + "\n\n" + c.Body + "\n\nFound by quell fix.\n"
		_, err := run(root, msg, "git", "commit", "-q", "-F", "-")
		return err
	}
	restore := func(files ...string) error {
		_, err := run(root, "", "git", append([]string{"checkout", "-q", "--"}, files...)...)
		return err
	}

	together := check == ""
	if check != "" {
		// Try everything at once first: one run of the check when it all
		// passes, which is the common case.
		var files []string
		seen := map[string]bool{}
		for _, c := range changes {
			if err := ApplyOne(root, c); err != nil {
				return base, nil, nil, err
			}
			if !seen[c.File] {
				seen[c.File] = true
				files = append(files, c.File)
			}
		}
		together = runCheck() == nil
		if err := restore(files...); err != nil {
			return base, nil, nil, err
		}
	}
	for _, c := range changes {
		if err := ApplyOne(root, c); err != nil {
			return base, kept, dropped, err
		}
		if !together {
			if err := runCheck(); err != nil {
				dropped = append(dropped, Note{Finding: c.Finding, Template: c.Finding.Patterns[0].Template,
					Where:  fmt.Sprintf("%s:%d", c.File, c.Line),
					Reason: "breaks the check: " + lastLine(output(err))})
				if err := restore(c.File); err != nil {
					return base, kept, dropped, err
				}
				continue
			}
		}
		if err := commit(c); err != nil {
			return base, kept, dropped, err
		}
		kept = append(kept, c)
	}
	return base, kept, dropped, nil
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// lastLine is the last line of a failing check worth showing: the last
// that isn't blank or a bare exit status.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l != "" && !strings.HasPrefix(l, "FAIL") && !strings.HasPrefix(l, "exit status") {
			if len(l) > 200 {
				l = l[:200] + "…"
			}
			return l
		}
	}
	return "it failed"
}

// PullRequest pushes branch and opens a pull request into base through
// the GitHub CLI. It returns the pull request's URL.
func PullRequest(run Runner, root, base, branch string, plan Plan) (string, error) {
	if _, err := run(root, "", "gh", "--version"); err != nil {
		return "", fmt.Errorf("--pr needs the GitHub CLI (gh): https://cli.github.com, then gh auth login")
	}
	if _, err := run(root, "", "git", "push", "-q", "-u", "origin", branch); err != nil {
		return "", err
	}
	return run(root, PRBody(plan), "gh", "pr", "create", "--base", base, "--head", branch,
		"--title", PRTitle(plan), "--body-file", "-")
}

// PRTitle sums up a plan in one line.
func PRTitle(p Plan) string {
	save := 0
	for _, c := range p.Changes {
		save += c.Finding.Save
	}
	if p.Lines > 0 {
		return fmt.Sprintf("Cut noisy logs: about %d fewer lines (%.0f%%)", save, 100*float64(save)/float64(p.Lines))
	}
	return fmt.Sprintf("Cut noisy logs: %d changes", len(p.Changes))
}

// PRBody describes a plan for a pull request.
func PRBody(p Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Quell analysed %d log lines and found log statements that repeat each other or run once per item. One commit per change:\n\n", p.Lines)
	b.WriteString("| # | Change | Code | Lines saved |\n|---|---|---|---|\n")
	for i, c := range p.Changes {
		fmt.Fprintf(&b, "| %d | %s | `%s:%d` | %d |\n", i+1, c.Title, c.File, c.Line, c.Finding.Save)
	}
	for i, c := range p.Changes {
		fmt.Fprintf(&b, "\n### %d. %s\n\n%s\n", i+1, c.Title, c.Body)
	}
	if len(p.Review) > 0 {
		b.WriteString("\n### For review (not changed)\n\n")
		for _, n := range p.Review {
			fmt.Fprintf(&b, "- %s `%s`: %s\n", where(n), n.Template, n.Reason)
		}
	}
	if len(p.Skipped) > 0 {
		b.WriteString("\n### Skipped\n\n")
		for _, n := range p.Skipped {
			fmt.Fprintf(&b, "- %s `%s`: %s\n", where(n), n.Template, n.Reason)
		}
	}
	b.WriteString("\nBuild and run the tests before merging: removing a log line can leave a variable unused.\n\nGenerated by [quell fix](https://github.com/garimatanejaa/quell).\n")
	return b.String()
}

func where(n Note) string {
	if n.Where == "" {
		return ""
	}
	return "`" + n.Where + "`"
}
