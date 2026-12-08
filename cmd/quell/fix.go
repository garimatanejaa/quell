package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/fix"
	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/store"
)

// runFix turns noise findings into code changes. The diff goes to stdout
// so it can be piped into git apply; everything else goes to stderr.
func runFix(args []string, stdin io.Reader, stdout, stderr io.Writer, run fix.Runner) error {
	fs := flag.NewFlagSet("fix", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "source code folder (a git checkout for --branch and --pr)")
	db := fs.Bool("db", false, "use the patterns saved by quell watch instead of reading logs")
	dbPath := fs.String("db-path", store.DefaultPath, "database used with --db")
	demote := fs.Bool("demote", false, "also lower high-volume lines to DEBUG (hides them in production)")
	branch := fs.Bool("branch", false, "commit the changes on a new git branch, one commit per finding")
	pr := fs.Bool("pr", false, "like --branch, then push it and open a pull request with gh")
	name := fs.String("name", "", "branch name for --branch and --pr (default quell/fix-logs-<time>)")
	asJSON := fs.Bool("json", false, "print the plan as JSON instead of a diff")
	service := fs.String("service", "", "the service this repository builds, when the logs come from several (default: the folder's name)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell fix [flags] [file ...]")
		fmt.Fprintln(stderr, "Changes the code behind noisy log lines: deletes duplicates and lowers per-item lines to DEBUG.")
		fmt.Fprintln(stderr, "Prints a diff by default (quell fix app.log | git apply).")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	ps, err := loadPatterns(*db, *dbPath, fs.Args(), stdin)
	if err != nil {
		return err
	}
	if ps, err = pickService(ps, *service, *repo); err != nil {
		return err
	}
	rep := noise.Analyze(ps, noise.Options{})
	ix, err := codemap.Build(*repo)
	if err != nil {
		return fmt.Errorf("reading %s: %w", *repo, err)
	}
	plan := fix.Build(rep, ix, fix.Options{Demote: *demote})

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(plan)
	}
	if rep.Lines == 0 {
		fmt.Fprintln(stderr, "quell: no log lines read")
		return nil
	}

	printNotes(stderr, plan)
	if len(plan.Changes) == 0 {
		fmt.Fprintln(stderr, "Nothing to change.")
		return nil
	}

	if !*branch && !*pr {
		diff, err := fix.Diff(*repo, plan.Changes)
		if err != nil {
			return err
		}
		fmt.Fprint(stdout, diff)
		fmt.Fprintln(stderr, "\nApply with: quell fix ... | git apply   or open a pull request with --pr")
		return nil
	}

	br := *name
	if br == "" {
		br = fix.BranchName(time.Now())
	}
	base, err := fix.Branch(run, *repo, br, plan.Changes)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "\nCommitted %d changes on branch %s (from %s).\n", len(plan.Changes), br, base)
	if !*pr {
		fmt.Fprintf(stderr, "Review with: git log -p %s..%s\n", base, br)
		return nil
	}
	url, err := fix.PullRequest(run, *repo, base, br, plan)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, url)
	return nil
}

// pickService keeps the patterns of the service the repository builds,
// when the logs come from more than one: the one named, or the one named
// like the repository's folder.
func pickService(ps []*patterns.Pattern, service, repo string) ([]*patterns.Pattern, error) {
	services := serviceLines(ps)
	if service == "" {
		if len(services) <= 1 {
			return ps, nil
		}
		abs, _ := filepath.Abs(repo)
		service = filepath.Base(abs)
		if _, ok := services[service]; !ok {
			return nil, fmt.Errorf("these logs come from %d services; say which one %s builds with --service (have: %s)",
				len(services), repo, serviceList(services))
		}
	}
	if _, ok := services[service]; !ok {
		return nil, fmt.Errorf("no service %q in these logs (have: %s)", service, serviceList(services))
	}
	return noise.Only(ps, service), nil
}

func printNotes(w io.Writer, plan fix.Plan) {
	save := 0
	for _, c := range plan.Changes {
		save += c.Finding.Save
	}
	fmt.Fprintf(w, "quell fix: %s", plural(len(plan.Changes), "change"))
	if plan.Lines > 0 && save > 0 {
		fmt.Fprintf(w, ", about %s fewer lines (%.0f%%)", commas(save), 100*float64(save)/float64(plan.Lines))
	}
	fmt.Fprintln(w)
	for i, c := range plan.Changes {
		fmt.Fprintf(w, "  %d. %s  %s:%d\n", i+1, c.Title, c.File, c.Line)
	}
	if len(plan.Review) > 0 {
		fmt.Fprintln(w, "To review (not changed):")
		for _, n := range plan.Review {
			fmt.Fprintf(w, "  - %s  %s\n", at(n.Where), n.Reason)
		}
	}
	if len(plan.Skipped) > 0 {
		fmt.Fprintln(w, "Skipped:")
		for _, n := range plan.Skipped {
			fmt.Fprintf(w, "  - %s%s: %s\n", at(n.Where), clipText(n.Template, 70), n.Reason)
		}
	}
}

func at(where string) string {
	if where == "" {
		return ""
	}
	return where + "  "
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
