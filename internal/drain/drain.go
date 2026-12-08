// Package drain groups log lines into patterns with the Drain algorithm
// (He et al., "Drain: An Online Log Parsing Approach with Fixed Depth
// Tree", ICWS 2017).
//
// Lines are first masked (see package mask), split into tokens, and routed
// through a fixed-depth tree: by token count, then by the first few tokens.
// At the leaf, the line joins the most similar existing pattern, or starts
// a new one. Tokens that differ between members of a pattern become <*>.
package drain

import (
	"sort"
	"strconv"
	"strings"
)

// Wildcard marks a token that varies between lines of the same pattern.
const Wildcard = "<*>"

// Config tunes the parser. The zero value is not useful; use DefaultConfig.
type Config struct {
	// Depth is the tree depth including the root and the length layer.
	// Depth 4 routes on the first 2 tokens.
	Depth int
	// SimThreshold is the share of matching tokens (0 to 1) a line needs
	// to join an existing pattern.
	SimThreshold float64
	// MaxChildren caps how many children a tree node may have; extra
	// tokens route to a shared wildcard child.
	MaxChildren int
}

// DefaultConfig works well for typical application logs.
func DefaultConfig() Config {
	return Config{Depth: 4, SimThreshold: 0.4, MaxChildren: 100}
}

// Cluster is one pattern and what Quell knows about the lines in it.
type Cluster struct {
	ID     int
	Tokens []string
	Count  int
}

// Template returns the pattern as one string.
func (c *Cluster) Template() string { return strings.Join(c.Tokens, " ") }

type node struct {
	children map[string]*node
	clusters []*Cluster
}

func newNode() *node { return &node{children: map[string]*node{}} }

// Parser holds the tree and every pattern found so far. It is not safe for
// concurrent use.
type Parser struct {
	cfg      Config
	root     *node
	clusters []*Cluster
	lastID   int
	// ids, when set, hands out new IDs instead of lastID, so several
	// parsers can share one ID space.
	ids *int
}

// ShareIDs makes the parser take new IDs from *next (incrementing it), so
// several parsers, such as one per service, never reuse an ID.
func (p *Parser) ShareIDs(next *int) { p.ids = next }

// New returns an empty Parser.
func New(cfg Config) *Parser {
	if cfg.Depth < 3 {
		cfg.Depth = 3
	}
	if cfg.MaxChildren < 2 {
		cfg.MaxChildren = 2
	}
	return &Parser{cfg: cfg, root: newNode()}
}

// Add parses one already-masked line and returns the pattern it joined.
// The second result is true when the line started a new pattern.
func (p *Parser) Add(masked string) (*Cluster, bool) {
	tokens := strings.Fields(masked)
	if len(tokens) == 0 {
		tokens = []string{""}
	}
	leaf := p.leafFor(tokens)

	if c := p.bestMatch(leaf.clusters, tokens); c != nil {
		c.Count++
		for i, t := range tokens {
			if c.Tokens[i] != t {
				c.Tokens[i] = Wildcard
			}
		}
		return c, false
	}

	id := 0
	if p.ids != nil {
		*p.ids++
		id = *p.ids
	} else {
		p.lastID++
		id = p.lastID
	}
	c := &Cluster{ID: id, Tokens: append([]string(nil), tokens...), Count: 1}
	p.clusters = append(p.clusters, c)
	leaf.clusters = append(leaf.clusters, c)
	return c, true
}

// Restore puts back a pattern saved earlier, keeping its ID, so a
// restarted parser keeps grouping into the same patterns. Restore every
// saved pattern before the first Add.
func (p *Parser) Restore(id int, template string, count int) *Cluster {
	tokens := strings.Fields(template)
	if len(tokens) == 0 {
		tokens = []string{""}
	}
	c := &Cluster{ID: id, Tokens: tokens, Count: count}
	leaf := p.leafFor(tokens)
	leaf.clusters = append(leaf.clusters, c)
	p.clusters = append(p.clusters, c)
	if id > p.lastID {
		p.lastID = id
	}
	if p.ids != nil && id > *p.ids {
		*p.ids = id
	}
	return c
}

// leafFor walks (and grows) the tree to the leaf for these tokens.
func (p *Parser) leafFor(tokens []string) *node {
	n := p.child(p.root, lengthKey(len(tokens)), true)
	prefixDepth := p.cfg.Depth - 2
	for i := 0; i < prefixDepth && i < len(tokens); i++ {
		key := tokens[i]
		if hasDigit(key) || isPlaceholder(key) {
			key = Wildcard
		}
		n = p.child(n, key, false)
	}
	return n
}

// child returns n's child for key, creating it when allowed. Once a node
// is full, unknown keys share the wildcard child.
func (p *Parser) child(n *node, key string, unlimited bool) *node {
	if c, ok := n.children[key]; ok {
		return c
	}
	if !unlimited && key != Wildcard && len(n.children) >= p.cfg.MaxChildren-1 {
		key = Wildcard
		if c, ok := n.children[key]; ok {
			return c
		}
	}
	c := newNode()
	n.children[key] = c
	return c
}

// bestMatch returns the most similar cluster at or above the threshold.
// Ties go to the cluster with fewer wildcards (the more specific pattern).
func (p *Parser) bestMatch(cs []*Cluster, tokens []string) *Cluster {
	var best *Cluster
	bestSim, bestWild := -1.0, 0
	for _, c := range cs {
		if len(c.Tokens) != len(tokens) {
			continue
		}
		same, wild := 0, 0
		for i, t := range c.Tokens {
			switch {
			case t == Wildcard:
				wild++
			case t == tokens[i]:
				same++
			}
		}
		sim := float64(same) / float64(len(tokens))
		if sim > bestSim || (sim == bestSim && wild < bestWild) {
			best, bestSim, bestWild = c, sim, wild
		}
	}
	if best == nil || bestSim < p.cfg.SimThreshold {
		return nil
	}
	return best
}

// Clusters returns every pattern, largest first.
func (p *Parser) Clusters() []*Cluster {
	out := append([]*Cluster(nil), p.clusters...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

func lengthKey(n int) string { return "len:" + strconv.Itoa(n) }

func hasDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

// isPlaceholder reports whether a token is a mask placeholder like <num>.
func isPlaceholder(s string) bool {
	return strings.HasPrefix(s, "<") && strings.Contains(s, ">")
}
