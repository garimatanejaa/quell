package drain

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func TestGroupsVaryingValues(t *testing.T) {
	p := New(DefaultConfig())
	lines := []string{
		"cache miss for key session",
		"cache miss for key profile",
		"cache miss for key cart",
		"payment failed for order <num>",
		"payment failed for order <num>",
	}
	for _, l := range lines {
		p.Add(l)
	}
	cs := p.Clusters()
	if len(cs) != 2 {
		for _, c := range cs {
			t.Logf("%d× %s", c.Count, c.Template())
		}
		t.Fatalf("got %d patterns, want 2", len(cs))
	}
	if got, want := cs[0].Template(), "cache miss for key <*>"; got != want {
		t.Errorf("top template %q, want %q", got, want)
	}
	if cs[0].Count != 3 || cs[1].Count != 2 {
		t.Errorf("counts %d, %d; want 3, 2", cs[0].Count, cs[1].Count)
	}
}

func TestKeepsDifferentMessagesApart(t *testing.T) {
	p := New(DefaultConfig())
	p.Add("user signed in")
	p.Add("user signed out")
	p.Add("disk almost full")
	p.Add("order shipped to customer")
	if n := len(p.Clusters()); n < 3 {
		t.Errorf("got %d patterns, want at least 3 (unrelated lines merged)", n)
	}
}

func TestNewPatternFlag(t *testing.T) {
	p := New(DefaultConfig())
	if _, isNew := p.Add("server started on port <num>"); !isNew {
		t.Error("first line should start a new pattern")
	}
	if _, isNew := p.Add("server started on port <num>"); isNew {
		t.Error("repeat line should join the existing pattern")
	}
}

func TestRestoreKeepsIDsAndGrouping(t *testing.T) {
	p := New(DefaultConfig())
	p.Restore(7, "cache miss for key <*>", 40)
	c, isNew := p.Add("cache miss for key cart")
	if isNew || c.ID != 7 || c.Count != 41 {
		t.Errorf("restored pattern not reused: id %d count %d new %v", c.ID, c.Count, isNew)
	}
	c, isNew = p.Add("server started")
	if !isNew || c.ID != 8 {
		t.Errorf("new pattern id %d, want 8", c.ID)
	}
}

func TestMaxChildrenBoundsTree(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxChildren = 5
	p := New(cfg)
	for i := 0; i < 50; i++ {
		p.Add(fmt.Sprintf("word%c handled request", 'a'+rune(i%26)))
	}
	n := p.root.children["len:3"]
	if len(n.children) > cfg.MaxChildren {
		t.Errorf("node has %d children, cap is %d", len(n.children), cfg.MaxChildren)
	}
}

func BenchmarkAdd(b *testing.B) {
	p := New(DefaultConfig())
	lines := []string{
		"GET /api/v1/users/<num> <num> <num>ms",
		"cache miss for key <hex>",
		"payment failed for order <num>: timeout",
		"Entering function processOrder with id <num>",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.Add(lines[i%len(lines)])
	}
}

// The leaf index must pick exactly the patterns a full scan picks.
func TestIndexMatchesScan(t *testing.T) {
	words := []string{"a", "b", "c", "d", "e", "f", "<num>", "<*>"}
	rng := rand.New(rand.NewSource(1))
	var lines []string
	for i := 0; i < 20000; i++ {
		n := 3 + rng.Intn(4)
		toks := make([]string, n)
		for j := range toks {
			toks[j] = words[rng.Intn(len(words))]
		}
		lines = append(lines, strings.Join(toks, " "))
	}
	run := func(after int) ([]int, []string) {
		old := indexAfter
		indexAfter = after
		defer func() { indexAfter = old }()
		cfg := DefaultConfig()
		cfg.Depth = 3 // route on one token, so leaves fill up
		p := New(cfg)
		p.Restore(1, "a <*> c", 5)
		var ids []int
		for _, l := range lines {
			c, _ := p.Add(l)
			ids = append(ids, c.ID)
		}
		var tmpl []string
		for _, c := range p.Clusters() {
			tmpl = append(tmpl, fmt.Sprintf("%d %d %s", c.ID, c.Count, c.Template()))
		}
		return ids, tmpl
	}
	scanIDs, scanT := run(1 << 30)
	idxIDs, idxT := run(2)
	for i := range scanIDs {
		if scanIDs[i] != idxIDs[i] {
			t.Fatalf("line %d %q: index chose pattern %d, scan chose %d", i, lines[i], idxIDs[i], scanIDs[i])
		}
	}
	if strings.Join(scanT, "\n") != strings.Join(idxT, "\n") {
		t.Fatal("patterns differ between index and scan")
	}
}

// Lines that share no structure each start a pattern; adding them must
// not slow down as the patterns pile up in one leaf.
func BenchmarkAddUnique(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	lines := make([]string, 50000)
	for i := range lines {
		toks := make([]string, 6)
		for j := range toks {
			toks[j] = fmt.Sprintf("w%x", rng.Int63())[:7]
			toks[j] = strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return 'g' + (r - '0')
				}
				return r
			}, toks[j])
		}
		lines[i] = strings.Join(toks, " ")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := New(DefaultConfig())
		for _, l := range lines {
			p.Add(l)
		}
	}
}
