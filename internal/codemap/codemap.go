// Package codemap finds the line of source code that writes a log
// pattern, by searching a repository for the pattern's fixed words.
//
// It needs no setup in the app: a pattern like
// "[CacheService] Evicted cache for partnerId: <num>" is found in
// `log.info("[CacheService] Evicted cache for partnerId: {}", id);`
// because the words match and the line is a logging call.
package codemap

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Location is one place in the code that may write a pattern.
type Location struct {
	File  string  `json:"file"` // relative to the repository root
	Line  int     `json:"line"` // 1-based
	Text  string  `json:"text"` // the source line, trimmed
	Score float64 `json:"score"`
}

// Index holds a repository's source lines, ready to search.
type Index struct {
	root  string
	lines []srcLine
	// byWord maps a word to the lines that contain it.
	byWord map[string][]int32
}

type srcLine struct {
	file string
	n    int
	text string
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
	ix := &Index{root: root, byWord: map[string][]int32{}}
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
		return ix.addFile(path, rel)
	})
	return ix, err
}

func (ix *Index) addFile(path, rel string) error {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	n := 0
	for sc.Scan() {
		n++
		text := sc.Text()
		if !strings.ContainsAny(text, `"'`+"`") {
			continue // log messages live in string literals
		}
		id := int32(len(ix.lines))
		ix.lines = append(ix.lines, srcLine{file: rel, n: n, text: text})
		seen := map[string]bool{}
		for _, w := range wordRe.FindAllString(text, -1) {
			if !seen[w] {
				seen[w] = true
				ix.byWord[w] = append(ix.byWord[w], id)
			}
		}
	}
	return nil
}

// Lines is how many source lines with string literals were indexed.
func (ix *Index) Lines() int { return len(ix.lines) }

var placeholderRe = regexp.MustCompile(`<[a-z*]+>`)

// logCallRe spots logging calls in common languages.
var logCallRe = regexp.MustCompile(`(?i)\b(log|logger|logging|slog|zap|zerolog|console|tracing|sugar|klog|glog)\b[\w.]*\.?\s*(trace|debug|info|warn|warning|error|fatal|critical|log|print|printf|println|infof|debugf|warnf|errorf|with)\b|\b(log|warn|info|debug|error)!\(|\bfmt\.Print|\bprint\(`)

// Find returns the most likely places that write a pattern, best first.
// logger is the pattern's logger name, if known; a file named after it
// scores higher.
func (ix *Index) Find(template, logger string, limit int) []Location {
	words := templateWords(template)
	if len(words) == 0 {
		return nil
	}
	// Start from the rarest word, so the candidate list is short.
	sort.SliceStable(words, func(i, j int) bool { return len(ix.byWord[words[i]]) < len(ix.byWord[words[j]]) })
	var cand []int32
	for _, w := range words {
		if c := ix.byWord[w]; len(c) > 0 {
			cand = c
			break
		}
	}
	loggerFile := ""
	if logger != "" {
		parts := strings.Split(strings.Trim(logger, "[]"), ".")
		loggerFile = parts[len(parts)-1]
	}

	var out []Location
	for _, id := range cand {
		l := ix.lines[id]
		// A log call may spread over a few lines; look at the next two.
		text := l.text
		for k := int32(1); k <= 2 && int(id+k) < len(ix.lines); k++ {
			if nl := ix.lines[id+k]; nl.file == l.file && nl.n == l.n+int(k) {
				text += " " + nl.text
			}
		}
		hit := 0
		for _, w := range words {
			if strings.Contains(text, w) {
				hit++
			}
		}
		score := float64(hit) / float64(len(words))
		if logCallRe.MatchString(text) {
			score += 0.3
		}
		if loggerFile != "" && strings.TrimSuffix(filepath.Base(l.file), filepath.Ext(l.file)) == loggerFile {
			score += 0.3
		}
		if score < 0.6 {
			continue
		}
		out = append(out, Location{File: l.file, Line: l.n, Text: strings.TrimSpace(l.text), Score: score})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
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
