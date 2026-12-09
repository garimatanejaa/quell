// Package fix turns noise findings into code changes: it deletes a log
// statement that repeats the one before it, and lowers a per-item or
// high-volume log line to DEBUG. Fields that never change are listed for a
// person to review, since only they know whether the field matters.
//
// Each change is planned against the file as it is on disk and shown as a
// unified diff. Apply writes the changes; package git turns them into a
// branch with one commit per finding.
package fix

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// Action is what a change does to the code.
type Action string

const (
	// Delete removes a log statement.
	Delete Action = "delete"
	// Demote lowers a log statement to DEBUG.
	Demote Action = "demote"
)

// Change is one edit to one log statement.
type Change struct {
	Action  Action        `json:"action"`
	Finding noise.Finding `json:"finding"`
	File    string        `json:"file"` // relative to the repository root
	Line    int           `json:"line"` // 1-based first line of the statement
	// Old are the statement's lines as they are now; New replaces them
	// (empty for a deletion).
	Old []string `json:"old"`
	New []string `json:"new"`
	// Title is a one-line summary, used as a commit subject; Body explains it.
	Title string `json:"title"`
	Body  string `json:"body"`
}

// Note is a finding that was not turned into a change, and why.
type Note struct {
	Finding  noise.Finding `json:"finding"`
	Template string        `json:"template"`
	// Where is file:line when the code was found.
	Where  string `json:"where,omitempty"`
	Reason string `json:"reason"`
}

// Plan is everything fix found to do.
type Plan struct {
	Lines   int      `json:"lines"` // log lines analysed
	Changes []Change `json:"changes"`
	// Review lists fields that never change, for a person to decide on.
	Review []Note `json:"review"`
	// Skipped lists findings that could not be changed safely.
	Skipped []Note `json:"skipped"`
}

// Options tunes what fix changes.
type Options struct {
	// Demote also lowers high-volume lines to DEBUG. Off by default:
	// it hides lines in production, while the other fixes lose nothing.
	Demote bool
}

// Build plans changes for a noise report, finding each pattern's code in ix.
func Build(rep noise.Report, ix *codemap.Index, opt Options) Plan {
	plan := Plan{Lines: rep.Lines}
	files := map[string][]string{}
	read := func(rel string) ([]string, error) {
		if l, ok := files[rel]; ok {
			return l, nil
		}
		b, err := os.ReadFile(filepath.Join(ix.Root(), rel))
		if err != nil {
			return nil, err
		}
		l := strings.Split(string(b), "\n")
		files[rel] = l
		return l, nil
	}
	taken := map[string]bool{} // file:line already changed
	skip := func(f noise.Finding, where, why string) {
		plan.Skipped = append(plan.Skipped, Note{Finding: f, Template: f.Patterns[0].Template, Where: where, Reason: why})
	}

	for _, f := range rep.Findings {
		p := f.Patterns[0]
		if f.Kind == noise.HighVolume && f.SampleOneIn > 0 {
			// Worth keeping examples of: sampling is a person's call, and
			// needs code Quell doesn't write for you.
			locs := ix.Find(p.Template, p.Logger, 1)
			where, lang := "", Other
			if len(locs) > 0 {
				where, lang = fmt.Sprintf("%s:%d", locs[0].File, locs[0].Line), language(locs[0].File)
			}
			plan.Review = append(plan.Review, Note{Finding: f, Template: p.Template, Where: where,
				Reason: fmt.Sprintf("%s Keep it but log 1 in %d: %s", f.Why, f.SampleOneIn, SampleHint(lang, f.SampleOneIn))})
			continue
		}
		if f.Kind == noise.HighVolume && !opt.Demote {
			skip(f, "", "high-volume lines are only lowered to DEBUG with --demote")
			continue
		}
		locs := ix.Find(p.Template, p.Logger, 3)
		where := ""
		if len(locs) > 0 {
			where = fmt.Sprintf("%s:%d", locs[0].File, locs[0].Line)
		}
		if f.Kind == noise.ConstantField {
			plan.Review = append(plan.Review, Note{Finding: f, Template: p.Template, Where: where, Reason: f.Why})
			continue
		}
		if len(locs) == 0 {
			skip(f, "", "code not found in the repository")
			continue
		}
		if len(locs) > 1 {
			var at []string
			for _, l := range locs {
				at = append(at, fmt.Sprintf("%s:%d", l.File, l.Line))
			}
			skip(f, where, "matches more than one place: "+strings.Join(at, ", "))
			continue
		}
		loc := locs[0]
		if taken[where] {
			skip(f, where, "another change already edits this line")
			continue
		}
		lines, err := read(loc.File)
		if err != nil {
			skip(f, where, err.Error())
			continue
		}
		c, why := At(f, rep.Lines, loc.File, lines, loc.Line-1)
		if strings.HasPrefix(why, ReviewPrefix) {
			plan.Review = append(plan.Review, Note{Finding: f, Template: p.Template, Where: where, Reason: strings.TrimPrefix(why, ReviewPrefix)})
			continue
		}
		if why != "" {
			skip(f, where, why)
			continue
		}
		taken[where] = true
		plan.Changes = append(plan.Changes, c)
	}
	return plan
}

// At plans the change for finding f to the log statement starting at
// lines[start] (0-based) of file, or says why it can't be made safely.
// lines may be a whole file or a snippet of one, such as a code-search
// hit; total is the number of log lines analysed, for the savings note.
func At(f noise.Finding, total int, file string, lines []string, start int) (Change, string) {
	p := f.Patterns[0]
	if start < 0 || start >= len(lines) {
		return Change{}, "file changed since it was read"
	}
	end := codemap.StatementEnd(lines, start)
	lang := language(file)

	c := Change{Finding: f, File: file, Line: start + 1}
	switch f.Kind {
	case noise.Duplicate:
		if extra := extraWords(p.Template, f.Patterns[1].Template); len(extra) > 0 {
			return Change{}, ReviewPrefix + "it also says " + strings.Join(extra, ", ") +
				", which the line kept doesn't; move that into the kept line, then delete it"
		}
		repl, why := deletion(lines, start, end, lang)
		if why != "" {
			return Change{}, why
		}
		if len(repl) == 0 {
			start, end = withBlankLine(lines, start, end)
		}
		c.Old = append([]string(nil), lines[start:end+1]...)
		c.Action, c.New = Delete, repl
		c.Title = "Remove duplicate log line in " + filepath.Base(file)
		c.Body = duplicateBody(f, p)
	case noise.PerRequestLoop, noise.HighVolume:
		if p.Level == "DEBUG" || p.Level == "TRACE" {
			return Change{}, "already logged at " + p.Level + "; the log level in production lets it through"
		}
		first, why := demote(lines[start], lang)
		if why != "" {
			return Change{}, why
		}
		// Only the call's first line changes; its arguments stay as they are.
		c.Action = Demote
		c.Old, c.New = []string{lines[start]}, []string{first}
		if f.Kind == noise.PerRequestLoop {
			c.Title = "Log per-item line at DEBUG in " + filepath.Base(file)
			c.Body = fmt.Sprintf("`%s`\n\n%s Lowered to DEBUG; consider one summary line per request instead (counts, totals).", p.Template, f.Why)
		} else {
			c.Title = "Log high-volume line at DEBUG in " + filepath.Base(file)
			c.Body = fmt.Sprintf("`%s`\n\n%s Lowered to DEBUG, so production logs no longer carry it.", p.Template, f.Why)
		}
	default:
		return Change{}, "this kind of finding is for review, not an automatic change"
	}
	if f.Save > 0 && total > 0 {
		c.Body += fmt.Sprintf("\n\nSaves about %d lines (%.1f%%) in the analysed logs.", f.Save, 100*float64(f.Save)/float64(total))
	}
	return c, ""
}

// SampleHint shows how to log 1 in n lines in a language.
func SampleHint(lang Lang, n int) string {
	switch lang {
	case Java:
		return fmt.Sprintf("wrap the call in `if (ThreadLocalRandom.current().nextInt(%d) == 0) { ... }`", n)
	case Python:
		return fmt.Sprintf("wrap the call in `if random.randrange(%d) == 0:`", n)
	case Go:
		return fmt.Sprintf("wrap the call in `if rand.IntN(%d) == 0 { ... }` (math/rand/v2)", n)
	case JS:
		return fmt.Sprintf("wrap the call in `if (Math.random() < 1 / %d) { ... }`", n)
	case Rust:
		return fmt.Sprintf("wrap the call in `if rand::random::<u32>() %% %d == 0 { ... }`", n)
	}
	return fmt.Sprintf("log it only when a random number in [0, %d) is 0", n)
}

// ReviewPrefix starts the reason At gives for a change a person should
// make: one Quell could make, but that would lose something.
const ReviewPrefix = "for review: "

// withBlankLine widens a deletion to one blank line next to it, when
// deleting the statement alone would leave two blank lines together or a
// blank line at the start or end of a block.
func withBlankLine(lines []string, start, end int) (int, int) {
	blank := func(i int) bool { return i >= 0 && i < len(lines) && strings.TrimSpace(lines[i]) == "" }
	opens := func(i int) bool {
		t := strings.TrimSpace(stripComment(lines[i]))
		return strings.HasSuffix(t, "{") || strings.HasSuffix(t, ":") || strings.HasSuffix(t, "(")
	}
	closes := func(i int) bool {
		t := strings.TrimSpace(lines[i])
		return strings.HasPrefix(t, "}") || strings.HasPrefix(t, ")")
	}
	switch {
	case blank(end+1) && (start == 0 || blank(start-1) || opens(start-1) || end+2 >= len(lines) || closes(end+2)):
		return start, end + 1
	case blank(start-1) && (end+1 >= len(lines) || closes(end+1)):
		return start - 1, end
	}
	return start, end
}

func stripComment(l string) string {
	if i := strings.Index(l, "//"); i >= 0 && !strings.Contains(l[:i], `"`) {
		return l[:i]
	}
	return l
}

func duplicateBody(f noise.Finding, gone *patterns.Pattern) string {
	kept := f.Patterns[1]
	return fmt.Sprintf("Removed: `%s`\nKept:    `%s`\n\n%s The kept line says the same thing.", gone.Template, kept.Template, f.Why)
}

var wordRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]+`)

// extraWords are words in a that b lacks, ignoring placeholders and
// word endings, so "Evicting" vs "Evicted" and "partnerId" vs "partners"
// don't count.
func extraWords(a, b string) []string {
	var have []string
	for _, w := range wordRe.FindAllString(b, -1) {
		have = append(have, stem(w))
	}
	var out []string
	seen := map[string]bool{}
	for _, w := range wordRe.FindAllString(a, -1) {
		switch w {
		case "num", "hex", "uuid", "ip", "email", "time", "date", "secret", "card",
			"for", "the", "and", "with", "from", "to", "of", "in", "on", "at", "is":
			continue
		}
		s := stem(w)
		if seen[s] {
			continue
		}
		seen[s] = true
		found := false
		for _, h := range have {
			if h == s || (len(h) >= 5 && len(s) >= 5 && (strings.HasPrefix(h, s) || strings.HasPrefix(s, h))) {
				found = true
				break
			}
		}
		if !found {
			out = append(out, w)
		}
	}
	return out
}

func stem(w string) string {
	w = strings.ToLower(w)
	for _, suf := range []string{"ing", "ed", "es", "s"} {
		if len(w) > len(suf)+3 && strings.HasSuffix(w, suf) {
			return strings.TrimSuffix(w, suf)
		}
	}
	return w
}

// Lang is a source language, as far as fix cares.
type Lang string

const (
	Java   Lang = "java" // also Kotlin, Scala, Groovy, C#
	Python Lang = "python"
	Go     Lang = "go"
	JS     Lang = "js"
	Rust   Lang = "rust"
	Other  Lang = "other"
)

func language(file string) Lang {
	switch filepath.Ext(file) {
	case ".java", ".kt", ".scala", ".groovy", ".cs":
		return Java
	case ".py":
		return Python
	case ".go":
		return Go
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs":
		return JS
	case ".rs":
		return Rust
	}
	return Other
}

var trailingRe = regexp.MustCompile(`\)\s*;?\s*(//.*|#.*)?$`)

// deletion returns what replaces lines[start:end+1] when the statement is
// deleted, or why it can't be deleted safely.
func deletion(lines []string, start, end int, lang Lang) ([]string, string) {
	if lang == Other {
		return nil, "deleting lines is not supported for this language yet"
	}
	first := lines[start]
	call := codemap.CallIndex(first)
	if call < 0 {
		return nil, "not a logging call"
	}
	before := strings.TrimSpace(first[:call])
	if before != "" && before != "this." && before != "self." {
		return nil, "the log call is part of a larger statement"
	}
	if !trailingRe.MatchString(stripStrings(lines[end])) {
		return nil, "other code follows the log call on the same line"
	}
	prev := prevCode(lines, start)
	switch lang {
	case Python:
		if strings.HasSuffix(prev, ":") {
			// The only statement in its block leaves the block empty,
			// which Python rejects: put pass in its place.
			if next, ok := nextCode(lines, end); !ok || indent(next) < indent(first) {
				return []string{first[:len(first)-len(strings.TrimLeft(first, " \t"))] + "pass"}, ""
			}
		}
	default:
		// A brace-less if or loop: deleting its body would make the next
		// statement the body.
		if strings.HasSuffix(prev, ")") || prev == "else" || strings.HasSuffix(prev, " else") || strings.HasSuffix(prev, "=>") {
			return nil, "the log call is the body of an if or loop without braces"
		}
	}
	return []string{}, ""
}

var literalRe = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|` + "`[^`]*`")

func stripStrings(l string) string {
	return literalRe.ReplaceAllStringFunc(l, func(s string) string {
		return strings.Repeat("x", len(s))
	})
}

// prevCode is the nearest line above i that isn't blank or a comment.
func prevCode(lines []string, i int) string {
	for j := i - 1; j >= 0; j-- {
		t := strings.TrimSpace(lines[j])
		if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "/*") {
			continue
		}
		if k := strings.Index(t, "//"); k > 0 && !strings.Contains(t[:k], `"`) {
			t = strings.TrimSpace(t[:k])
		}
		return t
	}
	return ""
}

func nextCode(lines []string, i int) (string, bool) {
	for j := i + 1; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		return lines[j], true
	}
	return "", false
}

func indent(l string) int {
	n := 0
	for _, c := range l {
		switch c {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

// levelRule rewrites one way of logging at INFO into the same call at DEBUG.
type levelRule struct {
	langs []Lang
	re    *regexp.Regexp
	repl  string
}

var levelRules = []levelRule{
	// SLF4J 2 fluent API: log.atInfo().log(...)
	{[]Lang{Java}, regexp.MustCompile(`\.atInfo\(\)`), ".atDebug()"},
	// SLF4J, Log4j2, Logback, Lombok @Slf4j/@Log4j2, JUL-style info().
	{[]Lang{Java}, regexp.MustCompile(`\.info\s*\(`), ".debug("},
	// Python logging: logger.info(...), logging.info(...), log(logging.INFO, ...)
	{[]Lang{Python}, regexp.MustCompile(`\.info\s*\(`), ".debug("},
	{[]Lang{Python}, regexp.MustCompile(`\blogging\.INFO\b`), "logging.DEBUG"},
	// Go: slog, zap, logrus, zerolog. InfoContext, Infof, Infow, Infoln.
	{[]Lang{Go}, regexp.MustCompile(`\.Info(Context|f|w|ln)?\s*\(`), ".Debug$1("},
	{[]Lang{Go}, regexp.MustCompile(`\bslog\.LevelInfo\b`), "slog.LevelDebug"},
	// JavaScript: console.log/console.info, winston, pino, bunyan.
	{[]Lang{JS}, regexp.MustCompile(`\bconsole\.(log|info)\s*\(`), "console.debug("},
	{[]Lang{JS}, regexp.MustCompile(`\.info\s*\(`), ".debug("},
	// Rust: tracing and log macros.
	{[]Lang{Rust}, regexp.MustCompile(`\binfo!\s*\(`), "debug!("},
	{[]Lang{Rust}, regexp.MustCompile(`\bLevel::INFO\b`), "Level::DEBUG"},
}

// noLevels are calls with no DEBUG level to move to.
var noLevelsRe = regexp.MustCompile(`\b(klog|glog)\.|\blog\.Print|\bfmt\.(Print|Fprint)|^\s*print\s*\(`)

// demote rewrites the first line of a log statement to log at DEBUG.
func demote(line string, lang Lang) (string, string) {
	call := codemap.CallIndex(line)
	if call < 0 {
		return "", "not a logging call"
	}
	if noLevelsRe.MatchString(line[call:]) {
		return "", "this logger has no DEBUG level to move to"
	}
	head, tail := line[:call], line[call:]
	for _, r := range levelRules {
		if !hasLang(r.langs, lang) {
			continue
		}
		if loc := r.re.FindStringIndex(tail); loc != nil {
			// Only the first match: the call itself, not an argument.
			out := tail[:loc[0]] + r.re.ReplaceAllString(tail[loc[0]:loc[1]], r.repl) + tail[loc[1]:]
			return head + out, ""
		}
	}
	return "", "the log call's level could not be recognised"
}

func hasLang(ls []Lang, l Lang) bool {
	for _, x := range ls {
		if x == l {
			return true
		}
	}
	return false
}

// Apply writes changes into the files under root. Each change finds its
// statement by content near its original line, so changes made earlier in
// the same file (which move lines) don't matter.
func Apply(root string, changes []Change) error {
	for _, c := range changes {
		if err := ApplyOne(root, c); err != nil {
			return err
		}
	}
	return nil
}

// ApplyOne writes one change.
func ApplyOne(root string, c Change) error {
	path := filepath.Join(root, c.File)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	at := locate(lines, c.Old, c.Line-1)
	if at < 0 {
		return fmt.Errorf("%s:%d: the code changed since quell read it", c.File, c.Line)
	}
	out := append(append(append([]string{}, lines[:at]...), c.New...), lines[at+len(c.Old):]...)
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(out, "\n")), info.Mode().Perm())
}

// locate finds block in lines, preferring the match nearest hint.
func locate(lines, block []string, hint int) int {
	best, bestDist := -1, 0
	for i := 0; i+len(block) <= len(lines); i++ {
		match := true
		for j := range block {
			if lines[i+j] != block[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		d := i - hint
		if d < 0 {
			d = -d
		}
		if best < 0 || d < bestDist {
			best, bestDist = i, d
		}
	}
	return best
}

// Diff renders changes as a unified diff, one section per file, that
// git apply accepts.
func Diff(root string, changes []Change) (string, error) {
	byFile := map[string][]Change{}
	var names []string
	for _, c := range changes {
		if _, ok := byFile[c.File]; !ok {
			names = append(names, c.File)
		}
		byFile[c.File] = append(byFile[c.File], c)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return "", err
		}
		lines := strings.Split(string(raw), "\n")
		n := len(lines)
		if n > 0 && lines[n-1] == "" {
			n-- // the file ends with a newline: no line after it
		}
		cs := byFile[name]
		type edit struct {
			at       int
			old, new []string
		}
		var es []edit
		for _, c := range cs {
			at := locate(lines, c.Old, c.Line-1)
			if at < 0 {
				return "", fmt.Errorf("%s:%d: the code changed since quell read it", c.File, c.Line)
			}
			es = append(es, edit{at, c.Old, c.New})
		}
		sort.Slice(es, func(i, j int) bool { return es[i].at < es[j].at })
		path := filepath.ToSlash(name)
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
		const ctx = 3
		shift := 0 // new-file line offset from edits before the current hunk
		for i := 0; i < len(es); {
			// Group edits whose context overlaps into one hunk.
			j := i + 1
			for j < len(es) && es[j].at-(es[j-1].at+len(es[j-1].old)) <= 2*ctx {
				j++
			}
			from := max(es[i].at-ctx, 0)
			last := es[j-1]
			to := min(last.at+len(last.old)+ctx, n)
			var body strings.Builder
			oldN, newN := 0, 0
			pos := from
			for _, e := range es[i:j] {
				for ; pos < e.at; pos++ {
					body.WriteString(" " + lines[pos] + "\n")
					oldN++
					newN++
				}
				for _, l := range e.old {
					body.WriteString("-" + l + "\n")
					oldN++
				}
				for _, l := range e.new {
					body.WriteString("+" + l + "\n")
					newN++
				}
				pos = e.at + len(e.old)
			}
			for ; pos < to; pos++ {
				body.WriteString(" " + lines[pos] + "\n")
				oldN++
				newN++
			}
			newStart := from + 1 + shift
			if newN == 0 {
				newStart--
			}
			fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n%s", from+1, oldN, newStart, newN, body.String())
			shift += newN - oldN
			i = j
		}
	}
	return b.String(), nil
}
