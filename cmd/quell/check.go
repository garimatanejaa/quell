package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/garimatanejaa/quell/internal/baseline"
	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// errCheckFailed is what quell check returns when a run is noisier than
// its baseline, so the process exits non-zero and CI fails.
var errCheckFailed = errors.New("log noise check failed")

// multiFlag collects a flag given more than once.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ", ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// runCheck compares a run's logs (usually test output) with a saved
// baseline and fails when they add noisy lines. With --update it saves
// the run as the new baseline instead.
func runCheck(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("baseline", baseline.DefaultPath, "the baseline file to compare with (or to write, with --update)")
	update := fs.Bool("update", false, "save these logs as the new baseline instead of checking them")
	maxAdded := fs.Int("max-added", baseline.DefaultOptions().MaxAdded, "most lines one log line may add: a new line written more often fails, and so does a known line written this many more times")
	growth := fs.Float64("max-growth", baseline.DefaultOptions().Growth, "a known line fails once written this many times as often as in the baseline (0 = don't check)")
	repo := fs.String("repo", "", "source code folder to search for the line of code behind each noisy line")
	asJSON := fs.Bool("json", false, "print JSON instead of text")
	github := fs.Bool("github", getenv("GITHUB_ACTIONS") == "true", "print GitHub Actions annotations (on by default inside GitHub Actions)")
	keepTest := fs.Bool("keep-test-lines", false, "judge go test's own lines (=== RUN, --- PASS) too")
	var ignore multiFlag
	fs.Var(&ignore, "ignore", "skip patterns whose template matches this regular expression (repeatable)")
	sim := fs.Float64("sim", drain.DefaultConfig().SimThreshold, "similarity (0-1) a line needs to join a pattern")
	since := sinceFlag(fs)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell check [flags] [file, folder or s3://bucket/prefix ...]")
		fmt.Fprintln(stderr, "Fails when logs (such as a pull request's test output) add noisy lines that a saved baseline")
		fmt.Fprintln(stderr, "doesn't have. Save the baseline from a known-good run with --update and commit it.")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "  go test -v ./... 2>&1 | quell check --update   # on main: save quell-baseline.json")
		fmt.Fprintln(stderr, "  go test -v ./... 2>&1 | quell check --repo .   # in CI: fail on new noisy lines")
		fmt.Fprintln(stderr, "")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	opt := baseline.DefaultOptions()
	opt.MaxAdded, opt.Growth, opt.SimThreshold = *maxAdded, *growth, *sim
	if *keepTest {
		opt.Ignore = nil
	}
	for _, expr := range ignore {
		re, err := regexp.Compile(expr)
		if err != nil {
			return fmt.Errorf("--ignore %q: %w", expr, err)
		}
		opt.Ignore = append(opt.Ignore, re)
	}

	from, err := parseSince(*since)
	if err != nil {
		return err
	}
	cfg := drain.DefaultConfig()
	cfg.SimThreshold = *sim
	a := patterns.New(cfg)
	if err := readAll(a, fs.Args(), stdin, from); err != nil {
		return err
	}
	run := a.Patterns()

	if *update {
		// Skipped lines stay out of the file too, so it changes only when
		// the logs do, not with every test added.
		var keep []*patterns.Pattern
		for _, p := range run {
			if !baseline.Ignored(p.Template, opt.Ignore) {
				keep = append(keep, p)
			}
		}
		f := baseline.FromPatterns(keep)
		if f.Lines == 0 {
			return errors.New("no log lines read (besides test runner output), so there is nothing to save as a baseline")
		}
		if err := f.Save(*path); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "quell check: saved %s lines in %s to %s. Commit it, and CI compares every run with it.\n",
			commas(f.Lines), plural(len(f.Patterns), "pattern"), *path)
		return nil
	}

	base, err := baseline.Load(*path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no baseline at %s: save one from a known-good run (such as main) with quell check --update, and commit it", *path)
	}
	if err != nil {
		return err
	}
	if a.Total() == 0 {
		return errors.New("no log lines read: pipe your test output in, or name the log files")
	}
	res := baseline.Compare(run, base, opt)

	var ix *codemap.Index
	if *repo != "" && res.Failed() {
		if ix, err = codemap.Build(*repo); err != nil {
			return fmt.Errorf("reading %s: %w", *repo, err)
		}
	}
	type located struct {
		baseline.Change
		Code []codemap.Location `json:"code,omitempty"`
	}
	out := make([]located, len(res.Changes))
	for i, c := range res.Changes {
		out[i].Change = c
		if ix != nil {
			out[i].Code = ix.Find(c.Pattern.Template, c.Pattern.Logger, 2)
		}
	}

	if *github {
		for _, c := range out {
			printAnnotation(stdout, c.Change, c.Code, *repo)
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			baseline.Result
			Changes []located `json:"changes"`
			Failed  bool      `json:"failed"`
		}{res, out, res.Failed()}); err != nil {
			return err
		}
		if res.Failed() {
			return errCheckFailed
		}
		return nil
	}

	fmt.Fprintf(stdout, "quell check: %s lines in %s, against %s (%s lines, %s).\n",
		commas(res.Lines), plural(res.Patterns, "pattern"), *path, commas(res.BaseLines), plural(res.BasePatterns, "pattern"))
	if res.Ignored > 0 {
		what := "lines of test runner output"
		if len(ignore) > 0 {
			what = "lines matched by --ignore or test runner output"
		}
		fmt.Fprintf(stdout, "Skipped %s %s.\n", commas(res.Ignored), what)
		if res.Lines == 0 {
			fmt.Fprintln(stdout, "Nothing else was read: if your code logs during tests, make sure those lines reach quell (go test needs -v).")
		}
	}
	if !res.Failed() {
		fmt.Fprint(stdout, "OK: no noisy new log lines.")
		if res.NewQuiet > 0 {
			fmt.Fprintf(stdout, " %s written %d times or fewer, which is fine.", plural(res.NewQuiet, "new line"), opt.MaxAdded)
		}
		fmt.Fprintln(stdout)
		return nil
	}

	fmt.Fprintf(stdout, "\nFAIL: %s.\n", plural(len(out), "noisy log line"))
	for i, c := range out {
		head := fmt.Sprintf("New line, written %s times", commas(c.Count))
		if c.Kind == baseline.Grown {
			head = fmt.Sprintf("Written %s times, up from %s", commas(c.Count), commas(c.Was))
		}
		if c.Service != "" {
			head = "[" + c.Service + "] " + head
		}
		level := c.Level
		if level == "" {
			level = "-"
		}
		fmt.Fprintf(stdout, "\n%d. %s\n   %-5s  %s\n", i+1, head, level, clipText(c.Template, 110))
		if ix != nil {
			if len(c.Code) == 0 {
				fmt.Fprintf(stdout, "   code: not found in %s\n", *repo)
			}
			for _, l := range c.Code {
				fmt.Fprintf(stdout, "   code: %s:%d  %s\n", l.File, l.Line, clipText(l.Text, 90))
			}
		}
		fmt.Fprintf(stdout, "   Why: %s\n   Fix: %s\n", c.Why, c.Fix)
	}
	if ix == nil && *repo == "" {
		fmt.Fprintln(stdout, "\nAdd --repo <source folder> to see the line of code behind each one.")
	}
	again := "<your test command> | quell check --update" + baselineFlag(*path)
	if fs.NArg() > 0 {
		again = "quell check --update" + baselineFlag(*path) + " " + strings.Join(fs.Args(), " ")
	}
	fmt.Fprintf(stdout, "\nIf these lines should stay, save this run as the baseline and commit it:\n  %s\n", again)
	return errCheckFailed
}

func baselineFlag(path string) string {
	if path == baseline.DefaultPath {
		return ""
	}
	return " --baseline " + path
}

// printAnnotation writes a GitHub Actions error annotation, which shows
// on the pull request at the line of code when Quell found it.
func printAnnotation(w io.Writer, c baseline.Change, code []codemap.Location, repo string) {
	title := "Noisy new log line"
	msg := fmt.Sprintf("Written %s times in this run: %s\n%s %s", commas(c.Count), c.Template, c.Why, c.Fix)
	if c.Kind == baseline.Grown {
		title = "Log line written far more often"
		msg = fmt.Sprintf("Written %s times, up from %s: %s\n%s %s", commas(c.Count), commas(c.Was), c.Template, c.Why, c.Fix)
	}
	props := "title=" + escapeProperty(title)
	if len(code) > 0 {
		file := filepath.Join(repo, code[0].File)
		if wd, err := os.Getwd(); err == nil && filepath.IsAbs(file) {
			if rel, err := filepath.Rel(wd, file); err == nil {
				file = rel
			}
		}
		file = filepath.ToSlash(file)
		props = fmt.Sprintf("file=%s,line=%d,%s", escapeProperty(file), code[0].Line, props)
	}
	fmt.Fprintf(w, "::error %s::%s\n", props, escapeData(msg))
}

// escapeData and escapeProperty follow GitHub's workflow command rules.
func escapeData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func escapeProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}
