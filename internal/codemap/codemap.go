// Package codemap finds the line of source code that writes a log
// pattern, by searching a repository for the pattern's fixed words.
//
// It needs no setup in the app: a pattern like
// "[CacheService] Evicted cache for partnerId: <num>" is found in
// `log.info("[CacheService] Evicted cache for partnerId: {}", id);`
// because the words match and the line is a logging call.
//
// Matching works on whole log statements: from the line where a logging
// call starts, through the lines it continues on (string concatenation,
// arguments). A statement scores well when it holds the pattern's words
// and its own string literals hold few words the pattern lacks, so two
// similar messages ("Evicting cache…", "Evicted cache…") stay apart.
package codemap

import (
	"bufio"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Location is one place in the code that may write a pattern.
type Location struct {
	File  string  `json:"file"` // relative to the repository root
	Line  int     `json:"line"` // 1-based; where the logging call starts
	Text  string  `json:"text"` // the statement's first line, trimmed
	Score float64 `json:"score"`
}

// Index holds a repository's source, ready to search.
type Index struct {
	root  string
	files []srcFile
	// byWord maps a word to the lines that contain it.
	byWord map[string][]ref
	// nLines is how many lines with string literals were indexed.
	nLines int
}

type srcFile struct {
	rel   string
	lines []string
}

type ref struct {
	file, line int32 // line is 0-based
}

// Source file extensions Quell searches.
var extensions = map[string]bool{
	".java": true, ".kt": true, ".scala": true, ".groovy": true, ".go": true, ".py": true,
	".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true, ".cjs": true,
	".rb": true, ".php": true, ".cs": true, ".rs": true, ".swift": true, ".ex": true, ".exs": true,
}

// Directories that never hold the app's own logging code.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "build": true, "target": true, "dist": true,
	"out": true, ".quell": true, ".idea": true, ".gradle": true, "__pycache__": true, ".venv": true, "venv": true,
}

// maxFileBytes skips huge generated files.
const maxFileBytes = 2 << 20

var wordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}`)

// Build reads every source file under root.
func Build(root string) (*Index, error) {
	ix := &Index{root: root, byWord: map[string][]ref{}}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !extensions[filepath.Ext(path)] || strings.Contains(d.Name(), "_test.") || strings.HasSuffix(d.Name(), "Test.java") {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > maxFileBytes {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		ix.addFile(path, rel)
		return nil
	})
	return ix, err
}

func (ix *Index) addFile(path, rel string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sf := srcFile{rel: rel}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		sf.lines = append(sf.lines, sc.Text())
	}
	ix.addLines(sf)
}

// addLines indexes a file's lines.
func (ix *Index) addLines(sf srcFile) {
	fi := int32(len(ix.files))
	for li, text := range sf.lines {
		if !strings.ContainsAny(text, `"'`+"`") {
			continue // log messages live in string literals
		}
		ix.nLines++
		seen := map[string]bool{}
		for _, w := range wordRe.FindAllString(text, -1) {
			if !seen[w] {
				seen[w] = true
				ix.byWord[w] = append(ix.byWord[w], ref{fi, int32(li)})
			}
		}
	}
	ix.files = append(ix.files, sf)
}

// Snippet is a piece of code found elsewhere, such as a hit from a
// code-search MCP server: where it is and its text.
type Snippet struct {
	Repo string `json:"repo,omitempty"`
	File string `json:"file"`
	// Line is the file line the text starts on; 0 or 1 means the top.
	Line int    `json:"line,omitempty"`
	Code string `json:"code"`
}

// Rank picks, from snippets found by some other code search, the log
// statements most likely to write a pattern, best first, with their exact
// file and line. It scores them the same way Find scores a repository.
func Rank(template, logger string, snippets []Snippet, limit int) []Location {
	ix := &Index{byWord: map[string][]ref{}}
	type origin struct {
		repo  string
		start int
	}
	var origins []origin
	for _, sn := range snippets {
		if strings.TrimSpace(sn.Code) == "" {
			continue
		}
		name := sn.File
		if sn.Repo != "" {
			name = sn.Repo + ":" + sn.File
		}
		start := sn.Line
		if start < 1 {
			start = 1
		}
		// Two snippets may come from one file; a numbered suffix keeps
		// them apart until the results are mapped back.
		ix.addLines(srcFile{rel: name + "\x00" + strconv.Itoa(len(origins)), lines: strings.Split(sn.Code, "\n")})
		origins = append(origins, origin{sn.Repo, start})
	}
	locs := ix.Find(template, logger, limit)
	for i := range locs {
		name, n, _ := strings.Cut(locs[i].File, "\x00")
		k, _ := strconv.Atoi(n)
		locs[i].File = name
		locs[i].Line += origins[k].start - 1
	}
	return locs
}

// Query is a search string for a code-search tool: the pattern's most
// telling fixed words, and the logger's class name when known.
func Query(template, logger string) string {
	words := templateWords(template)
	if logger != "" {
		parts := strings.Split(strings.Trim(logger, "[]"), ".")
		words = append([]string{parts[len(parts)-1]}, words...)
	}
	if len(words) > 6 {
		words = words[:6]
	}
	return strings.Join(words, " ")
}

// Lines is how many source lines with string literals were indexed.
func (ix *Index) Lines() int { return ix.nLines }

var placeholderRe = regexp.MustCompile(`<[a-z*]+>`)

// logCallRe spots the start of a logging call in common languages.
var logCallRe = regexp.MustCompile(`(?i)\b(log|logger|logging|slog|zap|zerolog|console|tracing|sugar|klog|glog|LOG|LOGGER)\b[\w.]*\.\s*(trace|debug|info|warn|warning|error|fatal|critical|log|print|printf|println|infof|debugf|warnf|errorf|infow|debugw|warnw|errorw|atinfo|atdebug|atwarn|aterror|attrace)(context)?\s*\(|\b(log|warn|info|debug|error|trace)!\s*\(|\bfmt\.(Print|Fprint)|\bprint\s*\(`)

// literalRe pulls out string literals, so the words a statement actually
// prints can be compared with the pattern.
var literalRe = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|` + "`[^`]*`")

// maxStmtLines is how many lines one logging statement may span.
const maxStmtLines = 6

// Find returns the most likely places that write a pattern, best first.
// logger is the pattern's logger name, if known; a file named after it
// scores higher. Candidates scoring well below the best are left out.
func (ix *Index) Find(template, logger string, limit int) []Location {
	words := templateWords(template)
	if len(words) == 0 {
		return nil
	}
	tmplSet := map[string]bool{}
	for _, w := range wordRe.FindAllString(placeholderRe.ReplaceAllString(template, " "), -1) {
		tmplSet[strings.ToLower(w)] = true
	}
	// Start from the two rarest words found in the code, so the
	// candidate list is short but one odd word can't hide the answer.
	sort.SliceStable(words, func(i, j int) bool { return len(ix.byWord[words[i]]) < len(ix.byWord[words[j]]) })
	var cand []ref
	used := 0
	for _, w := range words {
		if c := ix.byWord[w]; len(c) > 0 {
			cand = append(cand, c...)
			if used++; used == 2 {
				break
			}
		}
	}

	loggerFile := ""
	if logger != "" {
		parts := strings.Split(strings.Trim(logger, "[]"), ".")
		loggerFile = parts[len(parts)-1]
	}

	best := map[ref]Location{}
	for _, c := range cand {
		start, ok := ix.statementStart(c)
		if !ok {
			continue // not part of a logging call
		}
		f := ix.files[start.file]
		stmt := ix.statement(start)

		// Recall: how many of the pattern's key words the statement has,
		// weighted so rare words count more.
		var got, all float64
		for _, w := range words {
			wt := ix.weight(w)
			all += wt
			if strings.Contains(stmt, w) {
				got += wt
			}
		}
		recall := got / all

		// Precision: how many of the words the statement prints are in
		// the pattern. A different message has words the pattern lacks.
		var litWords, inTmpl int
		for _, lit := range literalRe.FindAllString(stmt, -1) {
			for _, w := range wordRe.FindAllString(lit, -1) {
				if common[strings.ToLower(w)] {
					continue
				}
				litWords++
				if tmplSet[strings.ToLower(w)] {
					inTmpl++
				}
			}
		}
		precision := 1.0
		if litWords > 0 {
			precision = float64(inTmpl) / float64(litWords)
		}

		score := 0.6*recall + 0.4*precision
		if loggerFile != "" && strings.TrimSuffix(filepath.Base(f.rel), filepath.Ext(f.rel)) == loggerFile {
			score += 0.1
		}
		if score < minScore {
			continue
		}
		if prev, ok := best[start]; !ok || score > prev.Score {
			best[start] = Location{File: f.rel, Line: int(start.line) + 1, Text: strings.TrimSpace(f.lines[start.line]), Score: score}
		}
	}

	out := make([]Location, 0, len(best))
	for _, l := range best {
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	// Keep only candidates nearly as good as the best one.
	keep := 0
	for keep < len(out) && out[keep].Score >= out[0].Score-closeScore {
		keep++
	}
	out = out[:keep]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

const (
	// minScore is the lowest score worth reporting.
	minScore = 0.6
	// closeScore is how far below the best a second candidate may score
	// and still be listed.
	closeScore = 0.05
)

// statementStart finds the logging call that line r belongs to: r itself,
// or a line up to maxStmtLines-1 above whose call continues down to r.
func (ix *Index) statementStart(r ref) (ref, bool) {
	lines := ix.files[r.file].lines
	if t := strings.TrimSpace(stripComment(lines[r.line])); !logCallRe.MatchString(lines[r.line]) &&
		(strings.HasSuffix(t, "{") || strings.HasSuffix(t, "}")) {
		return ref{}, false // a declaration or block, such as a method signature
	}
	for back := 0; back < maxStmtLines && int(r.line)-back >= 0; back++ {
		i := int(r.line) - back
		if logCallRe.MatchString(lines[i]) {
			if back == 0 || !endsStatement(lines[i:r.line]) {
				return ref{r.file, int32(i)}, true
			}
			return ref{}, false
		}
		if back > 0 && endsStatement(lines[i:i+1]) {
			return ref{}, false // a previous statement ended; r isn't inside a log call
		}
	}
	return ref{}, false
}

// endsStatement reports whether any of the lines finishes a statement
// before the next one, so a log call above can't continue past it.
func endsStatement(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(stripComment(l))
		if strings.HasSuffix(t, ";") || strings.HasSuffix(t, "{") || strings.HasSuffix(t, "}") {
			return true
		}
	}
	return false
}

func stripComment(l string) string {
	if i := strings.Index(l, "//"); i >= 0 && !strings.Contains(l[:i], `"`) {
		return l[:i]
	}
	return l
}

// statement joins the lines of the logging call starting at r, through
// the line that closes it.
func (ix *Index) statement(r ref) string {
	lines := ix.files[r.file].lines
	end := StatementEnd(lines, int(r.line))
	return strings.Join(lines[r.line:end+1], " ") + " "
}

// StatementEnd returns the 0-based index of the line that closes the
// logging call starting on lines[start]: where its parentheses close or a
// line ends with ";", at most maxStmtLines lines down.
func StatementEnd(lines []string, start int) int {
	depth, opened := 0, false
	for i := start; i < len(lines) && i < start+maxStmtLines; i++ {
		l := lines[i]
		for _, c := range stripStrings(l) {
			switch c {
			case '(':
				depth++
				opened = true
			case ')':
				depth--
			}
		}
		if (opened && depth <= 0) || strings.HasSuffix(strings.TrimSpace(stripComment(l)), ";") {
			return i
		}
	}
	if e := start + maxStmtLines - 1; e < len(lines) {
		return e
	}
	return len(lines) - 1
}

// stripStrings blanks out string literals, so parentheses inside a
// message don't count.
func stripStrings(l string) string {
	return literalRe.ReplaceAllStringFunc(l, func(s string) string { return strings.Repeat(" ", len(s)) })
}

// CallIndex returns where a logging call starts in a line, or -1.
func CallIndex(line string) int {
	if m := logCallRe.FindStringIndex(line); m != nil {
		return m[0]
	}
	return -1
}

// Root is the folder the index was built from.
func (ix *Index) Root() string { return ix.root }

// weight makes rare words count more than common ones.
func (ix *Index) weight(w string) float64 {
	return 1 / math.Log(2+float64(len(ix.byWord[w])))
}

// templateWords returns the fixed words of a pattern, longest first, so
// matching relies on the words most likely to be unique.
func templateWords(template string) []string {
	fixed := placeholderRe.ReplaceAllString(template, " ")
	seen := map[string]bool{}
	var words []string
	for _, w := range wordRe.FindAllString(fixed, -1) {
		if !seen[w] && !common[strings.ToLower(w)] {
			seen[w] = true
			words = append(words, w)
		}
	}
	sort.SliceStable(words, func(i, j int) bool { return len(words[i]) > len(words[j]) })
	if len(words) > 8 {
		words = words[:8]
	}
	return words
}

// Words too common to help find a line.
var common = map[string]bool{
	"the": true, "for": true, "and": true, "with": true, "from": true, "true": true, "false": true,
	"null": true, "nil": true, "none": true, "this": true, "that": true, "not": true, "are": true,
}
