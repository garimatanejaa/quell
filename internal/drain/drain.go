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
	// slot is the cluster's place in its leaf's list; wild counts its
	// wildcard tokens.
	slot, wild int
}

// Template returns the pattern as one string.
func (c *Cluster) Template() string { return strings.Join(c.Tokens, " ") }

type node struct {
	children map[string]*node
	clusters []*Cluster
	// idx lists, for each position and token, the leaf's patterns that
	// have that token there. It is built once a leaf holds more than
	// indexAfter patterns, so a line is compared only with the patterns
	// it shares a token with instead of with every pattern in the leaf.
	// Without it, logs with little repetition (free text, where most
	// lines start a pattern of their own) take time that grows with the
	// square of the line count.
	idx map[posTok][]int
}

type posTok struct {
	pos int
	tok string
}

// indexAfter is how many patterns a leaf holds before it gets an index.
// Below it, comparing with each pattern is as fast.
var indexAfter = 16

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
	// counts and touched are scratch space for bestMatch.
	counts  []int
	touched []int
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

	if c := p.bestMatch(leaf, tokens); c != nil {
		c.Count++
		for i, t := range tokens {
			if old := c.Tokens[i]; old != t && old != Wildcard {
				leaf.unindex(c, i, old)
				c.Tokens[i] = Wildcard
				c.wild++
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
	c.wild = wildcards(c.Tokens)
	p.clusters = append(p.clusters, c)
	leaf.add(c)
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
	c := &Cluster{ID: id, Tokens: tokens, Count: count, wild: wildcards(tokens)}
	leaf := p.leafFor(tokens)
	leaf.add(c)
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

// add puts a new cluster in the leaf, indexing it when the leaf is big.
func (n *node) add(c *Cluster) {
	c.slot = len(n.clusters)
	n.clusters = append(n.clusters, c)
	switch {
	case n.idx != nil:
		n.index(c)
	case len(n.clusters) > indexAfter:
		n.idx = map[posTok][]int{}
		for _, c := range n.clusters {
			n.index(c)
		}
	}
}

func (n *node) index(c *Cluster) {
	for i, t := range c.Tokens {
		if t != Wildcard {
			k := posTok{i, t}
			n.idx[k] = append(n.idx[k], c.slot)
		}
	}
}

// unindex removes c from the list for token t at position i, before that
// token becomes a wildcard.
func (n *node) unindex(c *Cluster, i int, t string) {
	if n.idx == nil {
		return
	}
	k := posTok{i, t}
	list := n.idx[k]
	for j, s := range list {
		if s == c.slot {
			list[j] = list[len(list)-1]
			list = list[:len(list)-1]
			break
		}
	}
	if len(list) == 0 {
		delete(n.idx, k)
	} else {
		n.idx[k] = list
	}
}

// bestMatch returns the most similar cluster at or above the threshold.
// Ties go to the cluster with fewer wildcards (the more specific pattern),
// then to the older one.
func (p *Parser) bestMatch(leaf *node, tokens []string) *Cluster {
	if leaf.idx == nil || p.cfg.SimThreshold <= 0 {
		return p.scan(leaf.clusters, tokens)
	}
	// Similarity is the share of positions where the pattern has the
	// line's own token, so the index gives each pattern's matches
	// exactly; a pattern it never names matches nowhere and is below
	// any positive threshold.
	if len(p.counts) < len(leaf.clusters) {
		p.counts = make([]int, len(leaf.clusters)*2)
	}
	touched := p.touched[:0]
	for i, t := range tokens {
		for _, s := range leaf.idx[posTok{i, t}] {
			if p.counts[s] == 0 {
				touched = append(touched, s)
			}
			p.counts[s]++
		}
	}
	var best *Cluster
	bestSame := 0
	for _, s := range touched {
		c, same := leaf.clusters[s], p.counts[s]
		p.counts[s] = 0
		if best == nil || same > bestSame || (same == bestSame && (c.wild < best.wild || (c.wild == best.wild && s < best.slot))) {
			best, bestSame = c, same
		}
	}
	p.touched = touched
	if best == nil || float64(bestSame)/float64(len(tokens)) < p.cfg.SimThreshold {
		return nil
	}
	return best
}

// scan compares the line with every cluster in cs.
func (p *Parser) scan(cs []*Cluster, tokens []string) *Cluster {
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

func wildcards(tokens []string) int {
	n := 0
	for _, t := range tokens {
		if t == Wildcard {
			n++
		}
	}
	return n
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
