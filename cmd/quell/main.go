// Command quell turns noisy logs into a short list of patterns that people
// and coding agents can debug with.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/fix"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/mcpserver"
	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/query"
	"github.com/garimatanejaa/quell/internal/s3src"
	"github.com/garimatanejaa/quell/internal/store"
	"github.com/garimatanejaa/quell/internal/watch"
)

// version is set at release time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `Quell turns noisy logs into a short list of patterns.

Usage:
  quell watch [flags] file ...        follow log files and save their patterns
  quell import [flags] path ...       read finished logs (folders, .gz exports, s3://) into the database
  quell patterns [flags] [path ...]   group log lines into patterns
  quell noise [flags] [path ...]      find log lines worth removing, and the code that writes them
  quell fix [flags] [path ...]        change the code that writes noisy lines (diff, branch or PR)
  quell check [flags] [path ...]      fail CI when logs (such as test output) add noisy lines
  quell ui [flags] [path ...]         a local web page: patterns, errors, noise, traces
  quell mcp [flags]                   answer coding agents (Claude Code, Codex) over MCP
  quell version                       print the version
  quell help                          show this help

Examples:
  quell watch logs/app.log            follow a file; Ctrl-C to stop
  quell patterns --db                 show what watch has saved
  quell import s3-export/             load a folder of .gz exports for quell mcp
  quell ui --since 1h --follow 1m s3://my-logs/catalyst/   look at the last hour in S3, live
  quell noise --repo . app.log        what to cut from the logs, with file:line
  quell fix app.log | git apply       apply the suggested changes
  quell fix --pr app.log              open a pull request, one commit per finding
  go test -v ./... 2>&1 | quell check fail when tests write noisy new log lines
  npm run dev 2>&1 | quell patterns   group lines from a pipe
  claude mcp add quell -- quell mcp   let Claude Code ask Quell about your logs

Run "quell <command> -h" for its flags.
`

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "quell:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("no command given")
	}
	switch args[0] {
	case "watch", "w":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runWatch(ctx, args[1:], stdout, stderr)
	case "ui":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runUI(ctx, args[1:], stdout, stderr)
	case "import", "i":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runImport(ctx, args[1:], stdout, stderr)
	case "patterns", "p":
		return runPatterns(args[1:], stdin, stdout, stderr)
	case "noise", "n":
		return runNoise(args[1:], stdin, stdout, stderr)
	case "fix", "f":
		return runFix(args[1:], stdin, stdout, stderr, fix.Exec)
	case "check", "c":
		return runCheck(args[1:], stdin, stdout, stderr, os.Getenv)
	case "mcp":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runMCP(ctx, args[1:], stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "quell", version)
		return nil
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return nil
	default:
		fmt.Fprint(stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runPatterns(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("patterns", flag.ContinueOnError)
	fs.SetOutput(stderr)
	top := fs.Int("n", 20, "show at most this many patterns (0 = all)")
	errorsOnly := fs.Bool("errors", false, "show only patterns that look like errors")
	minCount := fs.Int("min", 1, "hide patterns seen fewer times than this")
	asJSON := fs.Bool("json", false, "print JSON instead of a table")
	samples := fs.Bool("samples", false, "show one example line under each pattern")
	values := fs.Bool("values", false, "show the most common values behind each pattern's placeholders")
	sim := fs.Float64("sim", drain.DefaultConfig().SimThreshold, "similarity (0-1) a line needs to join a pattern")
	db := fs.Bool("db", false, "show the patterns saved by quell watch instead of reading logs")
	dbPath := fs.String("db-path", store.DefaultPath, "database used with --db")
	service := fs.String("service", "", "only this service's patterns")
	since := sinceFlag(fs)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell patterns [flags] [file, folder or s3://bucket/prefix ...]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	var all []*patterns.Pattern
	lines := 0
	if *db {
		if fs.NArg() > 0 {
			return errors.New("--db reads saved patterns; leave out the file names")
		}
		saved, err := loadSaved(*dbPath)
		if err != nil {
			return err
		}
		for i := range saved {
			all = append(all, &saved[i])
			lines += saved[i].Count
		}
	} else {
		cfg := drain.DefaultConfig()
		cfg.SimThreshold = *sim
		a := patterns.New(cfg)
		from, err := parseSince(*since)
		if err != nil {
			return err
		}
		if err := readAll(a, fs.Args(), stdin, from); err != nil {
			return err
		}
		all, lines = a.Patterns(), a.Total()
	}

	services := serviceLines(all)
	if *service != "" {
		if _, ok := services[*service]; !ok {
			return fmt.Errorf("no service %q in these logs (have: %s)", *service, serviceList(services))
		}
		all = onlyService(all, *service)
		lines = services[*service]
	}
	shown := make([]*patterns.Pattern, 0, len(all))
	for _, p := range all {
		if p.Count < *minCount || (*errorsOnly && !p.IsError) {
			continue
		}
		shown = append(shown, p)
	}
	cut := 0
	if *top > 0 && len(shown) > *top {
		cut = len(shown) - *top
		shown = shown[:*top]
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Lines    int                 `json:"lines"`
			Patterns int                 `json:"patterns"`
			Shown    []*patterns.Pattern `json:"shown"`
		}{lines, len(all), shown})
	}
	if *service == "" && len(services) > 1 {
		fmt.Fprintf(stdout, "services: %s\n", serviceList(services))
	}
	printTable(stdout, lines, len(all), shown, cut, *samples, *values, *service == "" && len(services) > 1)
	return nil
}

// serviceLines counts lines per service. Lines that name no service
// count under "".
func serviceLines(ps []*patterns.Pattern) map[string]int {
	out := map[string]int{}
	for _, p := range ps {
		out[p.Service] += p.Count
	}
	return out
}

// serviceList names services, largest first, with their line counts.
func serviceList(m map[string]int) string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if m[names[i]] != m[names[j]] {
			return m[names[i]] > m[names[j]]
		}
		return names[i] < names[j]
	})
	parts := make([]string, len(names))
	for i, n := range names {
		label := n
		if label == "" {
			label = "(unnamed)"
		}
		parts[i] = fmt.Sprintf("%s (%s lines)", label, commas(m[n]))
	}
	return strings.Join(parts, ", ")
}

func onlyService(ps []*patterns.Pattern, service string) []*patterns.Pattern {
	var out []*patterns.Pattern
	for _, p := range ps {
		if p.Service == service {
			out = append(out, p)
		}
	}
	return out
}

func loadSaved(path string) ([]patterns.Pattern, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no saved patterns at %s (run quell watch first)", path)
	}
	st, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	return st.Patterns(context.Background())
}

// loadPatterns groups the named log files (stdin when none), or loads
// what quell watch saved when db is set.
func loadPatterns(db bool, dbPath string, files []string, stdin io.Reader, since time.Time) ([]*patterns.Pattern, error) {
	if db {
		saved, err := loadSaved(dbPath)
		if err != nil {
			return nil, err
		}
		ps := make([]*patterns.Pattern, len(saved))
		for i := range saved {
			ps[i] = &saved[i]
		}
		return ps, nil
	}
	a := patterns.New(drain.DefaultConfig())
	if err := readAll(a, files, stdin, since); err != nil {
		return nil, err
	}
	return a.Patterns(), nil
}

func runNoise(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("noise", flag.ContinueOnError)
	fs.SetOutput(stderr)
	top := fs.Int("n", 10, "show at most this many findings (0 = all)")
	repo := fs.String("repo", "", "source code folder to search for the lines that write each pattern")
	db := fs.Bool("db", false, "analyse the patterns saved by quell watch instead of reading logs")
	dbPath := fs.String("db-path", store.DefaultPath, "database used with --db")
	asJSON := fs.Bool("json", false, "print JSON instead of text")
	service := fs.String("service", "", "only this service's findings")
	since := sinceFlag(fs)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell noise [flags] [file, folder or s3://bucket/prefix ...]")
		fmt.Fprintln(stderr, "Finds log patterns that cost lines without telling you anything new.")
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
	if *service != "" {
		if ps = noise.Only(ps, *service); len(ps) == 0 {
			return fmt.Errorf("no service %q in these logs", *service)
		}
	}
	rep := noise.Analyze(ps, noise.Options{})

	var ix *codemap.Index
	if *repo != "" {
		if ix, err = codemap.Build(*repo); err != nil {
			return fmt.Errorf("reading %s: %w", *repo, err)
		}
	}
	type located struct {
		noise.Finding
		Templates []string             `json:"templates"`
		Code      [][]codemap.Location `json:"code,omitempty"`
	}
	shown := rep.Findings
	if *top > 0 && len(shown) > *top {
		shown = shown[:*top]
	}
	out := make([]located, len(shown))
	for i, f := range shown {
		out[i].Finding = f
		for _, p := range f.Patterns {
			out[i].Templates = append(out[i].Templates, p.Template)
			if ix != nil {
				out[i].Code = append(out[i].Code, ix.Find(p.Template, p.Logger, 2))
			}
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Lines    int       `json:"lines"`
			Save     int       `json:"save_lines"`
			Cut      int       `json:"cut_lines"`
			Demote   int       `json:"demote_lines"`
			Findings []located `json:"findings"`
		}{rep.Lines, rep.Save, rep.Cut, rep.Demote, out})
	}

	if rep.Lines == 0 {
		fmt.Fprintln(stdout, "quell: no log lines read")
		return nil
	}
	fmt.Fprintf(stdout, "quell noise: %s lines in %d patterns.\n", commas(rep.Lines), len(ps))
	if len(rep.Findings) == 0 {
		fmt.Fprintln(stdout, "No noise found: no duplicates, loops or high-volume lines.")
		return nil
	}
	pct := func(n int) float64 { return 100 * float64(n) / float64(rep.Lines) }
	fmt.Fprintf(stdout, "Removing duplicates and per-item loop lines would cut %s lines (%.0f%%) without losing information.\n",
		commas(rep.Cut), pct(rep.Cut))
	if rep.Demote > 0 {
		fmt.Fprintf(stdout, "Moving high-volume lines to DEBUG or sampling them would cut %s more (%.0f%%).\n", commas(rep.Demote), pct(rep.Demote))
	}
	if len(rep.Services) > 1 {
		fmt.Fprintln(stdout, "By service:")
		for _, st := range rep.Services {
			label := st.Service
			if label == "" {
				label = "(unnamed)"
			}
			fmt.Fprintf(stdout, "  %-28s %9s lines  cut %s (%.0f%%)  demote %s (%.0f%%)\n", label, commas(st.Lines),
				commas(st.Cut), 100*float64(st.Cut)/float64(max(st.Lines, 1)), commas(st.Demote), 100*float64(st.Demote)/float64(max(st.Lines, 1)))
		}
	}
	if ix == nil {
		fmt.Fprintln(stdout, "Add --repo <source folder> to see the line of code behind each one.")
	}
	for i, f := range out {
		head := f.Title()
		if f.Save > 0 {
			head += fmt.Sprintf(": saves %s lines (%.1f%%)", commas(f.Save), 100*float64(f.Save)/float64(rep.Lines))
		}
		if len(rep.Services) > 1 {
			head = "[" + f.Service + "] " + head
		}
		fmt.Fprintf(stdout, "\n%d. %s\n", i+1, head)
		for j, p := range f.Patterns {
			fmt.Fprintf(stdout, "   %6s×  %s\n", commas(p.Count), clipText(p.Template, 110))
			if ix != nil {
				locs := f.Code[j]
				if len(locs) == 0 {
					fmt.Fprintf(stdout, "            code: not found in %s\n", *repo)
				}
				for _, l := range locs {
					fmt.Fprintf(stdout, "            code: %s:%d  %s\n", l.File, l.Line, clipText(l.Text, 90))
				}
			}
		}
		fmt.Fprintf(stdout, "   Why: %s\n   Fix: %s\n", f.Why, f.Fix)
	}
	if hidden := len(rep.Findings) - len(shown); hidden > 0 {
		fmt.Fprintf(stdout, "\n%d more findings not shown (use -n 0 to show all)\n", hidden)
	}
	fmt.Fprintln(stdout, "\nTo change the code: quell fix --repo <source folder> (same log files); add --pr to open a pull request.")
	return nil
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// runMCP serves the MCP tools over stdin and stdout. Stdout belongs to the
// protocol, so everything else goes to stderr.
func runMCP(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db-path", store.DefaultPath, "the database quell watch saves to")
	repo := fs.String("repo", "", "source code folder to search for the code behind a pattern, when the agent has no code-search tool")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell mcp [flags]")
		fmt.Fprintln(stderr, "Serves Quell's saved patterns to coding agents over MCP (stdio).")
		fmt.Fprintln(stderr, "Add it to Claude Code with: claude mcp add quell -- quell mcp")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	svc := query.New(st)
	if *repo != "" {
		if svc.Code, err = codemap.Build(*repo); err != nil {
			return fmt.Errorf("reading %s: %w", *repo, err)
		}
	}
	return mcpserver.Serve(ctx, svc, version)
}

// runImport reads finished log files (exports, dumps, S3) into the
// database, and with --follow keeps reading new ones as they land.
func runImport(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db-path", store.DefaultPath, "where to save patterns")
	keepLines := fs.Int("keep-lines", watch.DefaultKeepLines, "most raw lines to keep per service")
	since := sinceFlag(fs)
	follow := fs.Duration("follow", 0, "keep checking for new files this often, such as 1m (for exports that keep arriving)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell import [flags] file, folder or s3://bucket/prefix ...")
		fmt.Fprintln(stderr, "Reads finished logs, such as S3 or CloudWatch exports (.gz included), into the database")
		fmt.Fprintln(stderr, "so quell mcp and quell ui can answer from them. Files already imported are skipped.")
		fmt.Fprintln(stderr, "s3:// paths are read with the AWS CLI, signed in as you normally are.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("give at least one file, folder or s3:// path to import")
	}
	from, err := parseSince(*since)
	if err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	opt := watch.ImportOptions{Paths: fs.Args(), Store: st, Out: stderr, KeepLines: *keepLines, Since: from}
	res, err := watch.Import(ctx, opt)
	if res != nil {
		all := res.Analyzer.Patterns()
		fmt.Fprintf(stdout, "quell: imported %s records into %s; %d patterns in all.\n", commas(res.Read), *dbPath, len(all))
		if svcs := serviceLines(all); len(svcs) > 1 {
			fmt.Fprintf(stdout, "services: %s\n", serviceList(svcs))
		}
	}
	if err != nil || *follow <= 0 {
		return err
	}
	fmt.Fprintf(stdout, "quell: checking for new files every %s (Ctrl-C to stop)\n", *follow)
	return followImports(ctx, opt, *follow, stdout)
}

// followImports imports again every interval, until ctx ends. Files
// already imported are skipped, so each round reads only what arrived.
func followImports(ctx context.Context, opt watch.ImportOptions, every time.Duration, out io.Writer) error {
	quiet := opt
	quiet.Out = nil
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		res, err := watch.Import(ctx, quiet)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// A failed round (an expired sign-in, the network) is reported
			// and tried again next time.
			fmt.Fprintf(out, "quell: %s: %v\n", time.Now().Format("15:04:05"), err)
			continue
		}
		if res.Files > 0 {
			fmt.Fprintf(out, "quell: %s: read %d new files, %s records\n", time.Now().Format("15:04:05"), res.Files, commas(res.Read))
		}
	}
}

func runWatch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db-path", store.DefaultPath, "where to save patterns")
	fromEnd := fs.Bool("from-end", false, "skip what is already in a file the first time it is watched")
	keepDays := fs.Int("keep-days", 7, "how many days to keep raw log lines (patterns are kept forever)")
	quiet := fs.Bool("q", false, "don't print new patterns as they appear")
	keepLines := fs.Int("keep-lines", watch.DefaultKeepLines, "most raw lines to keep per service")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell watch [flags] file ...")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("give at least one log file to watch")
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	var out io.Writer = stdout
	if *quiet {
		out = nil
	}
	fmt.Fprintf(stdout, "quell: saving to %s (Ctrl-C to stop)\n", *dbPath)
	res, err := watch.Run(ctx, watch.Options{
		Paths:     fs.Args(),
		Store:     st,
		Out:       out,
		FromEnd:   *fromEnd,
		Keep:      time.Duration(*keepDays) * 24 * time.Hour,
		KeepLines: *keepLines,
	})
	if res != nil {
		all := res.Analyzer.Patterns()
		total := 0
		for _, p := range all {
			total += p.Count
		}
		fmt.Fprintf(stdout, "\nstopped after reading %s new records. Top patterns so far:\n\n", commas(res.Read))
		shown, cut := all, 0
		if len(shown) > 10 {
			shown, cut = shown[:10], len(shown)-10
		}
		printTable(stdout, total, len(all), shown, cut, false, false, len(serviceLines(all)) > 1)
	}
	return err
}

// readAll groups the named files into a: folders are read file by file
// (S3 and CloudWatch exports), gzipped files are unpacked, s3:// paths are
// read straight from S3 (only objects written since since, when set), and
// "-" or no names at all mean standard input.
func readAll(a *patterns.Analyzer, names []string, stdin io.Reader, since time.Time) error {
	if len(names) == 0 {
		names = []string{"-"}
	}
	b := a.NewBatch()
	defer b.Flush()
	read := func(name string, rc io.ReadCloser) error {
		err := ingest.Read(rc, func(r ingest.Record) {
			r.Source = name
			b.Add(r)
		})
		rc.Close()
		if err != nil {
			return fmt.Errorf("reading %s: %w", displayName(name), err)
		}
		return nil
	}
	var local []string
	for _, name := range names {
		if !s3src.IsURL(name) {
			local = append(local, name)
			continue
		}
		objs, err := s3src.List(context.Background(), name, since)
		if err != nil {
			return err
		}
		if len(objs) == 0 {
			return fmt.Errorf("nothing under %s%s", name, sinceNote(since))
		}
		err = s3src.Fetch(context.Background(), objs, 8, func(o s3src.Object, data []byte) error {
			rc, err := ingest.Unpack(s3src.Reader(data))
			if err != nil {
				return fmt.Errorf("%s: %w", o.URL(), err)
			}
			return read(o.URL(), rc)
		})
		if err != nil {
			return err
		}
	}
	files, err := ingest.Expand(local)
	if err != nil {
		return err
	}
	for _, name := range files {
		var rc io.ReadCloser
		if name == "-" {
			rc, err = ingest.Unpack(io.NopCloser(stdin))
		} else {
			rc, err = ingest.Open(name)
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", displayName(name), err)
		}
		if err := read(name, rc); err != nil {
			return err
		}
	}
	return nil
}

func sinceNote(since time.Time) string {
	if since.IsZero() {
		return ""
	}
	return " written since " + since.Local().Format("Jan 2 15:04")
}

// sinceFlag adds --since, which limits s3:// paths to recent objects.
func sinceFlag(fs *flag.FlagSet) *string {
	return fs.String("since", "", "for s3:// paths: only objects written since then, such as 30m, 2h, 14:05 or an RFC 3339 time")
}

func parseSince(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return query.ParseSince(s, time.Now())
}

func displayName(name string) string {
	if name == "-" {
		return "standard input"
	}
	return name
}

func printTable(w io.Writer, lines, total int, shown []*patterns.Pattern, cut int, samples, values, showService bool) {
	if lines == 0 {
		fmt.Fprintln(w, "quell: no log lines read")
		return
	}
	ratio := float64(lines) / float64(total)
	fmt.Fprintf(w, "quell: %s lines → %s patterns (%.0f× smaller)\n\n", commas(lines), commas(total), ratio)
	if len(shown) == 0 {
		fmt.Fprintln(w, "  no patterns match these filters")
		return
	}

	countW := len("COUNT")
	for _, p := range shown {
		if n := len(commas(p.Count)); n > countW {
			countW = n
		}
	}
	svcW := 0
	if showService {
		svcW = len("SERVICE")
		for _, p := range shown {
			svcW = max(svcW, min(len(p.Service), 24))
		}
	}
	svc := func(s string) string {
		if svcW == 0 {
			return ""
		}
		if len(s) > svcW {
			s = s[:svcW-1] + "…"
		}
		return fmt.Sprintf("%-*s  ", svcW, s)
	}
	fmt.Fprintf(w, "  %*s  %6s  %-5s  %s%s\n", countW, "COUNT", "SHARE", "LEVEL", svc("SERVICE"), "PATTERN")
	for _, p := range shown {
		level := p.Level
		if level == "" {
			level = "-"
		}
		marker := " "
		if p.IsError {
			marker = "!"
		}
		share := 100 * float64(p.Count) / float64(lines)
		fmt.Fprintf(w, "%s %*s  %5.1f%%  %-5s  %s%s\n", marker, countW, commas(p.Count), share, level, svc(p.Service), p.Template)
		if values {
			for _, line := range p.Breakdown() {
				fmt.Fprintf(w, "  %*s  %s\n", countW+15+len(svc("")), "", line)
			}
		}
		if samples {
			first, _, _ := strings.Cut(p.Sample, "\n")
			fmt.Fprintf(w, "  %*s  e.g. line %d: %s\n", countW+15+len(svc("")), "", p.First, first)
		}
	}
	if cut > 0 {
		fmt.Fprintf(w, "\n  %s more patterns not shown (use -n 0 to show all)\n", commas(cut))
	}
}

func commas(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + commas(-n)
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}
