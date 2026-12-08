// Command quell turns noisy logs into a short list of patterns that people
// and coding agents can debug with.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// version is set at release time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `Quell turns noisy logs into a short list of patterns.

Usage:
  quell patterns [flags] [file ...]   group log lines into patterns
  quell version                       print the version
  quell help                          show this help

With no file, or with "-", quell reads standard input:
  npm run dev 2>&1 | quell patterns
  docker logs api 2>&1 | quell patterns --errors

Run "quell patterns -h" for its flags.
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
	case "patterns", "p":
		return runPatterns(args[1:], stdin, stdout, stderr)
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
	sim := fs.Float64("sim", drain.DefaultConfig().SimThreshold, "similarity (0-1) a line needs to join a pattern")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell patterns [flags] [file ...]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	cfg := drain.DefaultConfig()
	cfg.SimThreshold = *sim
	a := patterns.New(cfg)

	files := fs.Args()
	if len(files) == 0 {
		files = []string{"-"}
	}
	for _, name := range files {
		if err := readInto(a, name, stdin); err != nil {
			return err
		}
	}

	all := a.Patterns()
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
		}{a.Total(), len(all), shown})
	}
	printTable(stdout, a.Total(), len(all), shown, cut, *samples)
	return nil
}

func readInto(a *patterns.Analyzer, name string, stdin io.Reader) error {
	r := stdin
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		r = f
	}
	if err := ingest.Read(r, a.Add); err != nil {
		return fmt.Errorf("reading %s: %w", displayName(name), err)
	}
	return nil
}

func displayName(name string) string {
	if name == "-" {
		return "standard input"
	}
	return name
}

func printTable(w io.Writer, lines, total int, shown []*patterns.Pattern, cut int, samples bool) {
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
	fmt.Fprintf(w, "  %*s  %6s  %-5s  %s\n", countW, "COUNT", "SHARE", "LEVEL", "PATTERN")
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
		fmt.Fprintf(w, "%s %*s  %5.1f%%  %-5s  %s\n", marker, countW, commas(p.Count), share, level, p.Template)
		if samples {
			first, _, _ := strings.Cut(p.Sample, "\n")
			fmt.Fprintf(w, "  %*s  e.g. line %d: %s\n", countW+15, "", p.First, first)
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
