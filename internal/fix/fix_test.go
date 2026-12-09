package fix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garimatanejaa/quell/internal/codemap"
	"github.com/garimatanejaa/quell/internal/noise"
	"github.com/garimatanejaa/quell/internal/patterns"
)

var sources = map[string]string{
	"src/CacheService.java": `package app;

public class CacheService {
    public void evict(List<Long> ids) {
        for (Long id : ids) {
            log.info("[CacheService] Evicting cache for partnerId: {}", id);
            cache.remove(id);
            log.info("[CacheService] Evicted cache for partnerId: {}",
                    id);
        }
    }

    public void slots(String skill) {
        for (Slot s : slots) {
            log.info("SOFT_ASSIGNMENT_SLOTS_BY_SKILL_DAY skill={} slot={}", skill, s);
        }
        if (debug)
            log.info("Admin bookings fetched for partner {}", id);
    }
}
`,
	"jobs/worker.py": `def run(items):
    for item in items:
        logger.info("processing queue item %s", item.id)
    if items:
        logger.info("finished queue batch of %d items", len(items))
`,
	"svc/pay.go": `package svc

func charge(items []Item) {
	for _, it := range items {
		slog.InfoContext(ctx, "charging line item", "item", it.ID)
		log.Printf("legacy charge trace %d", it.ID)
	}
}
`,
	"web/server.js": `function handle(req) {
  for (const h of req.headers) {
    console.log("request header seen", h.name);
  }
}
`,
	"core/src/sync.rs": `fn sync(rows: &[Row]) {
    for row in rows {
        info!("synced warehouse row {}", row.id);
    }
}
`,
}

func repo(t *testing.T) (string, *codemap.Index) {
	t.Helper()
	root := t.TempDir()
	for name, body := range sources {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := codemap.Build(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, ix
}

func pat(id int, tmpl string) *patterns.Pattern {
	return &patterns.Pattern{ID: id, Template: tmpl, Count: 100, Level: "INFO"}
}

func loop(id int, tmpl string) noise.Finding {
	return noise.Finding{Kind: noise.PerRequestLoop, Patterns: []*patterns.Pattern{pat(id, tmpl)}, Save: 80, Why: "Written 5.0 times per request."}
}

func TestPlanAcrossLanguages(t *testing.T) {
	root, ix := repo(t)
	rep := noise.Report{Lines: 1000, Findings: []noise.Finding{
		{Kind: noise.Duplicate, Save: 100, Why: "Together 100 times.", Patterns: []*patterns.Pattern{
			pat(2, "[CacheService] Evicted cache for partnerId: <num>"),
			pat(1, "[CacheService] Evicting cache for partnerId: <num>"),
		}},
		loop(3, "SOFT_ASSIGNMENT_SLOTS_BY_SKILL_DAY skill=<*> slot=<*>"),
		loop(4, "processing queue item <num>"),
		loop(5, "charging line item item=<num>"),
		loop(6, "request header seen <*>"),
		loop(7, "synced warehouse row <num>"),
		loop(8, "legacy charge trace <num>"),
		{Kind: noise.Duplicate, Save: 10, Why: "x", Patterns: []*patterns.Pattern{
			pat(9, "Admin bookings fetched for partner <num>"), pat(10, "Fetching admin bookings for partner <num>"),
		}},
		{Kind: noise.HighVolume, Save: 300, Why: "30% of all lines.", Patterns: []*patterns.Pattern{pat(11, "finished queue batch of <num> items")}},
		{Kind: noise.ConstantField, Why: "skill is always DAY", Patterns: []*patterns.Pattern{pat(3, "SOFT_ASSIGNMENT_SLOTS_BY_SKILL_DAY skill=<*> slot=<*>")}},
	}}
	plan := Build(rep, ix, Options{})

	want := map[string]string{ // file -> the new first line ("" for a deletion)
		"src/CacheService.java": "",
		"jobs/worker.py":        `        logger.debug("processing queue item %s", item.id)`,
		"svc/pay.go":            `		slog.DebugContext(ctx, "charging line item", "item", it.ID)`,
		"web/server.js":         `    console.debug("request header seen", h.name);`,
		"core/src/sync.rs":      `        debug!("synced warehouse row {}", row.id);`,
	}
	got := map[string]bool{}
	for _, c := range plan.Changes {
		t.Logf("%s %s:%d", c.Action, c.File, c.Line)
		if c.File == "src/CacheService.java" && c.Action == Demote {
			if !strings.Contains(c.New[0], `log.debug("SOFT_ASSIGNMENT`) {
				t.Errorf("java demote: %q", c.New[0])
			}
			continue
		}
		w, ok := want[c.File]
		if !ok {
			t.Errorf("unexpected change in %s", c.File)
			continue
		}
		got[c.File] = true
		if w == "" {
			if c.Action != Delete || c.Line != 8 || len(c.Old) != 2 || len(c.New) != 0 {
				t.Errorf("duplicate: %+v", c)
			}
			continue
		}
		if c.New[0] != w {
			t.Errorf("%s:\n got %q\nwant %q", c.File, c.New[0], w)
		}
	}
	for f := range want {
		if !got[f] {
			t.Errorf("no change for %s", f)
		}
	}
	if len(plan.Changes) != 6 {
		t.Errorf("%d changes, want 6", len(plan.Changes))
	}

	reasons := map[string]string{}
	for _, n := range plan.Skipped {
		reasons[n.Template] = n.Reason
	}
	for tmpl, want := range map[string]string{
		"legacy charge trace <num>":                "no DEBUG level",
		"Admin bookings fetched for partner <num>": "without braces",
		"finished queue batch of <num> items":      "--demote",
	} {
		if !strings.Contains(reasons[tmpl], want) {
			t.Errorf("skip reason for %q = %q, want %q", tmpl, reasons[tmpl], want)
		}
	}
	if len(plan.Review) != 1 || plan.Review[0].Where == "" {
		t.Errorf("review = %+v", plan.Review)
	}

	// The diff applies: write the changes and check the files.
	diff, err := Diff(root, plan.Changes)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"--- a/src/CacheService.java", `-            log.info("[CacheService] Evicted cache`, "-                    id);", `+        logger.debug("processing`} {
		if !strings.Contains(diff, s) {
			t.Errorf("diff lacks %q:\n%s", s, diff)
		}
	}
	if err := Apply(root, plan.Changes); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "src/CacheService.java"))
	java := string(b)
	if strings.Contains(java, "Evicted cache") || !strings.Contains(java, "Evicting cache") || !strings.Contains(java, "cache.remove(id);\n        }") {
		t.Errorf("java after apply:\n%s", java)
	}
}

func TestDemoteFlag(t *testing.T) {
	_, ix := repo(t)
	rep := noise.Report{Lines: 1000, Findings: []noise.Finding{
		{Kind: noise.HighVolume, Save: 300, Why: "30%.", Patterns: []*patterns.Pattern{pat(11, "finished queue batch of <num> items")}},
	}}
	plan := Build(rep, ix, Options{Demote: true})
	if len(plan.Changes) != 1 || !strings.Contains(plan.Changes[0].New[0], "logger.debug(") {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestPythonOnlyStatementBecomesPass(t *testing.T) {
	lines := strings.Split("def f():\n    if x:\n        logger.info(\"dup %s\", x)\n    return 1\n", "\n")
	repl, why := deletion(lines, 2, 2, Python)
	if why != "" || len(repl) != 1 || repl[0] != "        pass" {
		t.Fatalf("repl=%q why=%q", repl, why)
	}
	lines = strings.Split("def f():\n    logger.info(\"a\")\n    logger.info(\"b\")\n", "\n")
	if repl, why := deletion(lines, 1, 1, Python); why != "" || len(repl) != 0 {
		t.Fatalf("repl=%q why=%q", repl, why)
	}
}

func TestDemoteRules(t *testing.T) {
	for _, c := range []struct {
		lang     Lang
		in, want string
	}{
		{Java, `log.atInfo().addKeyValue("id", id).log("done");`, `log.atDebug().addKeyValue("id", id).log("done");`},
		{Java, `LOGGER.info("x {}", info(y));`, `LOGGER.debug("x {}", info(y));`},
		{Python, `logging.info("x")`, `logging.debug("x")`},
		{Go, `logger.Infof("x %d", n)`, `logger.Debugf("x %d", n)`},
		{Go, `sugar.Infow("x", "n", n)`, `sugar.Debugw("x", "n", n)`},
		{Go, `log.Info().Int("n", n).Msg("x")`, `log.Debug().Int("n", n).Msg("x")`},
		{JS, `logger.info({ n }, "x")`, `logger.debug({ n }, "x")`},
		{Rust, `tracing::info!(n, "x");`, `tracing::debug!(n, "x");`},
	} {
		got, why := demote(c.in, c.lang)
		if got != c.want {
			t.Errorf("%s %q: got %q (%s), want %q", c.lang, c.in, got, why, c.want)
		}
	}
}

func TestBranchCommitsEachChange(t *testing.T) {
	root, ix := repo(t)
	rep := noise.Report{Lines: 1000, Findings: []noise.Finding{
		loop(4, "processing queue item <num>"), loop(7, "synced warehouse row <num>"),
	}}
	plan := Build(rep, ix, Options{})
	var calls []string
	run := func(dir, stdin, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if len(args) > 0 && args[0] == "rev-parse" && args[1] == "--abbrev-ref" {
			return "main", nil
		}
		return "", nil
	}
	base, kept, _, err := Branch(run, root, "quell/x", plan.Changes, "")
	if err != nil || base != "main" || len(kept) != 2 {
		t.Fatalf("base=%q err=%v", base, err)
	}
	commits := 0
	for _, c := range calls {
		if strings.HasPrefix(c, "git commit") {
			commits++
		}
	}
	if commits != 2 {
		t.Errorf("%d commits, want 2: %v", commits, calls)
	}
	if body := PRBody(plan); !strings.Contains(body, "| 1 |") || !strings.Contains(PRTitle(plan), "16%") {
		t.Errorf("title %q body:\n%s", PRTitle(plan), body)
	}
}

// A duplicate that says something the kept line doesn't is left for a
// person (the CHECKOUT trigger here), not deleted.
func TestDuplicateThatAddsInformationIsReviewed(t *testing.T) {
	f := noise.Finding{Kind: noise.Duplicate, Save: 50, Why: "x", Patterns: []*patterns.Pattern{
		pat(1, "[SoftAssignment] trigger=CHECKOUT hub=<num> parentHub=<num> date=<date>"),
		pat(2, "[SoftAssignment] emitted trigger hub=<num>, date=<date>"),
	}}
	lines := []string{`        log.info("[SoftAssignment] trigger=CHECKOUT hub={} parentHub={} date={}", hub, parent, date);`}
	_, why := At(f, 1000, "T.java", lines, 0)
	if !strings.HasPrefix(why, ReviewPrefix) || !strings.Contains(why, "CHECKOUT") || !strings.Contains(why, "parentHub") {
		t.Errorf("why = %q", why)
	}
}

func TestDeletionTakesTheBlankLineWithIt(t *testing.T) {
	f := noise.Finding{Kind: noise.Duplicate, Save: 50, Why: "x", Patterns: []*patterns.Pattern{
		pat(1, "Evicted cache for partnerId: <num>"), pat(2, "Evicting cache for <num> partners"),
	}}
	src := "    void evict() {\n        log.info(\"Evicting cache for {} partners\", n);\n        cache.clear();\n        log.info(\"Evicted cache for partnerId: {}\", id);\n\n    }\n"
	lines := strings.Split(src, "\n")
	c, why := At(f, 1000, "C.java", lines, 3)
	if why != "" {
		t.Fatal(why)
	}
	if len(c.Old) != 2 || c.Old[1] != "" {
		t.Errorf("old = %q", c.Old)
	}
	// The demote of a call spanning lines changes only its first line.
	g := noise.Finding{Kind: noise.PerRequestLoop, Save: 50, Why: "x", Patterns: []*patterns.Pattern{pat(3, "slot <*> for skill <*>")}}
	lines = []string{`        log.info("slot {} for skill {}",`, `                slot,`, `                skill);`}
	c, why = At(g, 1000, "S.java", lines, 0)
	if why != "" || len(c.Old) != 1 || c.New[0] != `        log.debug("slot {} for skill {}",` {
		t.Errorf("demote: %+v %q", c, why)
	}
}

func TestSampledLineIsReviewedWithAHint(t *testing.T) {
	_, ix := repo(t)
	f := noise.Finding{Kind: noise.HighVolume, Save: 900, SampleOneIn: 10, Why: "30% of all lines.",
		Patterns: []*patterns.Pattern{pat(4, "processing queue item <num>")}}
	plan := Build(noise.Report{Lines: 3000, Findings: []noise.Finding{f}}, ix, Options{Demote: true})
	if len(plan.Changes) != 0 || len(plan.Review) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if r := plan.Review[0]; r.Where != "jobs/worker.py:3" || !strings.Contains(r.Reason, "random.randrange(10)") {
		t.Errorf("review = %+v", r)
	}
}
