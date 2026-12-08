package drain

import (
	"fmt"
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
