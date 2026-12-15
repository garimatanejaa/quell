package baseline

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// group reads log text into patterns, as quell check does.
func group(t *testing.T, text string) []*patterns.Pattern {
	t.Helper()
	a := patterns.New(drain.DefaultConfig())
	if err := ingest.Read(strings.NewReader(text), a.Add); err != nil {
		t.Fatal(err)
	}
	return a.Patterns()
}

// lines repeats a line n times, with a changing number where %d is.
func lines(n int, format string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if strings.Contains(format, "%d") {
			fmt.Fprintf(&b, format+"\n", 1000+i)
		} else {
			b.WriteString(format + "\n")
		}
	}
	return b.String()
}

var mainRun = lines(100, "INFO Fetching user %d from cache") +
	lines(40, "DEBUG Entering function getUser with id %d") +
	lines(5, "INFO cache miss for key session") +
	lines(3, "ERROR payment failed for order %d")

func baseOf(t *testing.T, text string) File { return FromPatterns(group(t, text)) }

func TestSameRunPasses(t *testing.T) {
	res := Compare(group(t, mainRun), baseOf(t, mainRun), DefaultOptions())
	if res.Failed() || res.NewQuiet != 0 || res.NewLoud != 0 {
		t.Fatalf("same run: %+v", res)
	}
	if res.Lines != 148 || res.BaseLines != 148 {
		t.Errorf("lines %d, baseline %d; want 148", res.Lines, res.BaseLines)
	}
}

func TestNewChattyLineFails(t *testing.T) {
	run := mainRun + lines(50, "DEBUG Cache lookup for key user-%d took 3ms")
	res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions())
	if len(res.Changes) != 1 {
		t.Fatalf("changes %+v, want one", res.Changes)
	}
	c := res.Changes[0]
	if c.Kind != New || c.Count != 50 || c.Added != 50 || !strings.Contains(c.Template, "Cache lookup for key") {
		t.Errorf("change %+v", c)
	}
	if strings.Contains(c.Fix, "DEBUG") {
		t.Errorf("a DEBUG line was told to move to DEBUG: %q", c.Fix)
	}
}

func TestFewNewLinesPass(t *testing.T) {
	run := mainRun + lines(20, "INFO Started worker %d") + "INFO Listening on port 8080\n"
	res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions())
	if res.Failed() {
		t.Fatalf("changes %+v, want none", res.Changes)
	}
	if res.NewQuiet != 2 {
		t.Errorf("new quiet lines %d, want 2", res.NewQuiet)
	}
}

func TestNewErrorsAreNotJudged(t *testing.T) {
	run := mainRun + lines(200, "ERROR connection refused to db-%d")
	res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions())
	if res.Failed() || res.NewLoud != 1 {
		t.Fatalf("got %+v, want one unjudged error line", res)
	}
}

func TestNewDuplicateFailsUnderTheLimit(t *testing.T) {
	// The same event logged twice in a row, 15 times: under the limit of
	// 20, but noise analysis sees the repeat.
	var b strings.Builder
	for i := 0; i < 15; i++ {
		fmt.Fprintf(&b, "INFO Saved order %d\nINFO Order %d saved\n", 500+i, 500+i)
	}
	res := Compare(group(t, mainRun+b.String()), baseOf(t, mainRun), DefaultOptions())
	if len(res.Changes) == 0 {
		t.Fatal("want the repeated line reported")
	}
	if !strings.Contains(res.Changes[0].Why, "one right after the other") {
		t.Errorf("why = %q", res.Changes[0].Why)
	}
}

func TestGrownLineFails(t *testing.T) {
	run := mainRun + lines(150, "INFO Fetching user %d from cache")
	res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions())
	if len(res.Changes) != 1 {
		t.Fatalf("changes %+v, want one", res.Changes)
	}
	c := res.Changes[0]
	if c.Kind != Grown || c.Count != 250 || c.Was != 100 || c.Added != 150 {
		t.Errorf("change %+v", c)
	}

	off := DefaultOptions()
	off.Growth = 0
	if res := Compare(group(t, run), baseOf(t, mainRun), off); res.Failed() {
		t.Errorf("growth check off, still got %+v", res.Changes)
	}
}

func TestSmallGrowthPasses(t *testing.T) {
	// Twice as often, but only 10 more lines.
	run := strings.Replace(mainRun, lines(5, "INFO cache miss for key session"), lines(15, "INFO cache miss for key session"), 1)
	if res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions()); res.Failed() {
		t.Errorf("changes %+v, want none", res.Changes)
	}
}

func TestMatchesWhenDrainGeneralises(t *testing.T) {
	// The baseline saw one key, so its pattern names it; this run sees
	// several, so its pattern has <*>. It is the same line.
	run := strings.Replace(mainRun, lines(5, "INFO cache miss for key session"),
		"INFO cache miss for key session\nINFO cache miss for key profile\nINFO cache miss for key cart\n", 1)
	res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions())
	if res.Failed() || res.NewQuiet != 0 {
		t.Errorf("got %+v, want the generalised line matched", res)
	}
}

func TestDifferentFirstWordIsNew(t *testing.T) {
	// Same shape and most words in common, but Drain never groups lines
	// that start differently.
	run := mainRun + lines(30, "DEBUG Exiting function getUser with id %d")
	res := Compare(group(t, run), baseOf(t, mainRun), DefaultOptions())
	if len(res.Changes) != 1 || res.Changes[0].Kind != New {
		t.Errorf("changes %+v, want one new line", res.Changes)
	}
}

func TestServicesAreSeparate(t *testing.T) {
	base := baseOf(t, `{"service":"a","level":"info","msg":"ping"}`+"\n")
	run := lines(30, `{"service":"b","level":"info","msg":"ping"}`)
	res := Compare(group(t, run), base, DefaultOptions())
	if len(res.Changes) != 1 || res.Changes[0].Service != "b" {
		t.Errorf("changes %+v, want service b's line reported as new", res.Changes)
	}
}

func TestGoTestLinesSkipped(t *testing.T) {
	gotest := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "=== RUN   TestCase%d\n--- PASS: TestCase%d (0.00s)\n", i, i)
		}
		return b.String() + "PASS\nok  \tgithub.com/acme/app\t0.012s\n"
	}
	base := baseOf(t, gotest(5)+mainRun)
	res := Compare(group(t, gotest(80)+mainRun), base, DefaultOptions())
	if res.Failed() {
		t.Errorf("more tests failed the check: %+v", res.Changes)
	}
	if res.Ignored != 162 {
		t.Errorf("ignored %d lines, want 162", res.Ignored)
	}
}

func TestSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "quell-baseline.json")
	f := baseOf(t, mainRun)
	if err := f.Save(path); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "<num>") {
		t.Errorf("placeholders escaped in the file:\n%s", data)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lines != f.Lines || len(got.Patterns) != len(f.Patterns) || got.Patterns[0] != f.Patterns[0] {
		t.Errorf("round trip: got %+v, want %+v", got, f)
	}
	if got.Patterns[0].Count != 100 {
		t.Errorf("first entry %+v, want the 100-line pattern first", got.Patterns[0])
	}

	bad := filepath.Join(t.TempDir(), "x.json")
	os.WriteFile(bad, []byte(`{"lines": 3}`), 0o644)
	if _, err := Load(bad); err == nil {
		t.Error("want an error for a file that isn't a baseline")
	}
}
