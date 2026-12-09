package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	repos := fs.String("repos", "", "a folder of checkouts named after their services, to fix every service at once")
	clone := fs.String("clone", "", "with --repos: clone a missing service's repository from this URL, {service} replaced by its name\n(for example https://github.com/acme/{service}); only services with a change are cloned")
	db := fs.Bool("db", false, "use the patterns saved by quell watch or import instead of reading logs")
	dbPath := fs.String("db-path", store.DefaultPath, "database used with --db")
	demote := fs.Bool("demote", false, "also lower high-volume lines to DEBUG (hides them in production)")
	branch := fs.Bool("branch", false, "commit the changes on a new git branch, one commit per finding")
	pr := fs.Bool("pr", false, "like --branch, then push it and open a pull request with gh")
	name := fs.String("name", "", "branch name for --branch and --pr (default quell/fix-logs-<time>)")
	asJSON := fs.Bool("json", false, "print the plan as JSON instead of a diff")
	check := fs.String("check", "", "with --branch or --pr: a command that must keep passing, such as \"go build ./... && go test ./...\";\nchanges that break it are dropped")
	since := sinceFlag(fs)
	service := fs.String("service", "", "the service this repository builds, when the logs come from several (default: the folder's name)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell fix [flags] [file or folder ...]")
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

	from, err := parseSince(*since)
	if err != nil {
		return err
	}
	ps, err := loadPatterns(*db, *dbPath, fs.Args(), stdin, from)
	if err != nil {
		return err
	}
	// Analyse every service together, so the same event logged by a caller
	// and its callee is found, then change each service's own findings.
	rep := noise.Analyze(ps, noise.Options{})
	if rep.Lines == 0 {
		fmt.Fprintln(stderr, "quell: no log lines read")
		return nil
	}
	br := *name
	if br == "" {
		br = fix.BranchName(time.Now())
	}
	o := fixOut{stdout: stdout, stderr: stderr, run: run, opt: fix.Options{Demote: *demote},
		branch: *branch || *pr, pr: *pr, name: br, json: *asJSON, check: *check}
	if *check != "" && !o.branch {
		return errors.New("--check needs --branch or --pr: it runs on the new branch, never on your working copy")
	}

	if *repos == "" {
		svc, err := pickService(ps, *service, *repo)
		if err != nil {
			return err
		}
		_, err = o.fixRepo(*repo, forService(rep, svc))
		return err
	}

	// Every service with something to change, in its own checkout.
	saves := map[string]int{}
	for _, f := range rep.Findings {
		if f.Kind != noise.ConstantField && (*service == "" || f.Service == *service) {
			saves[f.Service] += f.Save
		}
	}
	svcs := make([]string, 0, len(saves))
	for svc := range saves {
		svcs = append(svcs, svc)
	}
	sort.Slice(svcs, func(i, j int) bool { return saves[svcs[i]] > saves[svcs[j]] })
	var urls []string
	for _, svc := range svcs {
		if svc == "" {
			fmt.Fprintln(stderr, "quell: some lines name no service; fix those with --repo")
			continue
		}
		dir := filepath.Join(*repos, svc)
		if _, err := os.Stat(dir); err != nil {
			if *clone == "" {
				fmt.Fprintf(stderr, "quell: no checkout of %s at %s; skipped (add --clone to fetch it)\n", svc, dir)
				continue
			}
			url := strings.ReplaceAll(*clone, "{service}", svc)
			fmt.Fprintf(stderr, "quell: cloning %s into %s\n", url, dir)
			if _, err := run(*repos, "", "git", "clone", "-q", "--depth", "1", url, svc); err != nil {
				fmt.Fprintf(stderr, "quell: %v; skipped %s\n", err, svc)
				continue
			}
		}
		fmt.Fprintf(stderr, "\n== %s (%s)\n", svc, dir)
		url, err := o.fixRepo(dir, forService(rep, svc))
		if err != nil {
			fmt.Fprintf(stderr, "quell: %s: %v\n", svc, err)
			continue
		}
		if url != "" {
			urls = append(urls, url)
		}
	}
	if len(urls) > 1 {
		fmt.Fprintf(stderr, "\nOpened %d pull requests.\n", len(urls))
	}
	return nil
}

// fixOut is how fixRepo reports and what it does with a plan.
type fixOut struct {
	stdout, stderr io.Writer
	run            fix.Runner
	opt            fix.Options
	branch, pr     bool
	name           string
	json           bool
	// check is a shell command each change must keep passing.
	check string
}

// fixRepo plans and makes the changes for one repository. It returns the
// pull request's URL with --pr.
func (o fixOut) fixRepo(repo string, rep noise.Report) (string, error) {
	ix, err := codemap.Build(repo)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", repo, err)
	}
	plan := fix.Build(rep, ix, o.opt)
	if o.json {
		enc := json.NewEncoder(o.stdout)
		enc.SetIndent("", "  ")
		return "", enc.Encode(plan)
	}
	printNotes(o.stderr, plan)
	if len(plan.Changes) == 0 {
		fmt.Fprintln(o.stderr, "Nothing to change.")
		return "", nil
	}
	if !o.branch {
		diff, err := fix.Diff(repo, plan.Changes)
		if err != nil {
			return "", err
		}
		fmt.Fprint(o.stdout, diff)
		fmt.Fprintln(o.stderr, "\nApply with: quell fix ... | git apply   or open a pull request with --pr")
		return "", nil
	}
	if o.check != "" {
		fmt.Fprintf(o.stderr, "\nChecking the changes with: %s\n", o.check)
	}
	base, kept, dropped, err := fix.Branch(o.run, repo, o.name, plan.Changes, o.check)
	if err != nil {
		return "", err
	}
	for _, d := range dropped {
		fmt.Fprintf(o.stderr, "  dropped %s: %s\n", d.Where, d.Reason)
	}
	plan.Changes = kept
	plan.Skipped = append(plan.Skipped, dropped...)
	if len(kept) == 0 {
		// Nothing survived the check: leave the repository as it was.
		if _, err := o.run(repo, "", "git", "checkout", "-q", base); err == nil {
			o.run(repo, "", "git", "branch", "-q", "-D", o.name)
		}
		fmt.Fprintln(o.stderr, "Every change broke the check; nothing committed.")
		return "", nil
	}
	fmt.Fprintf(o.stderr, "\nCommitted %s on branch %s (from %s).\n", plural(len(kept), "change"), o.name, base)
	if !o.pr {
		fmt.Fprintf(o.stderr, "Review with: git -C %s log -p %s..%s\n", repo, base, o.name)
		return "", nil
	}
	url, err := fix.PullRequest(o.run, repo, base, o.name, plan)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(o.stdout, url)
	return url, nil
}

// forService keeps a report's findings for one service ("" keeps all).
func forService(rep noise.Report, service string) noise.Report {
	if service == "" {
		return rep
	}
	out := rep
	out.Findings = nil
	for _, f := range rep.Findings {
		if f.Service == service {
			out.Findings = append(out.Findings, f)
		}
	}
	return out
}

// pickService names the service the repository builds, when the logs come
// from more than one: the one asked for, or the one named like the
// repository's folder. It returns "" when the logs name one service or
// none.
func pickService(ps []*patterns.Pattern, service, repo string) (string, error) {
	services := serviceLines(ps)
	if service == "" {
		if len(services) <= 1 {
			return "", nil
		}
		abs, _ := filepath.Abs(repo)
		service = filepath.Base(abs)
		if _, ok := services[service]; !ok {
			return "", fmt.Errorf("these logs come from %d services; say which one %s builds with --service, or fix them all with --repos (have: %s)",
				len(services), repo, serviceList(services))
		}
	}
	if _, ok := services[service]; !ok {
		return "", fmt.Errorf("no service %q in these logs (have: %s)", service, serviceList(services))
	}
	return service, nil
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
