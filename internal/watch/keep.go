package watch

import (
	"container/heap"
	"sort"
	"time"

	"github.com/garimatanejaa/quell/internal/store"
)

// importBuffer is how many bytes of raw lines an import holds before it
// writes them out early. Below it, an import writes only the lines it
// keeps.
const importBuffer = 64 << 20

// keeper holds the newest raw lines of each service during an import,
// so only the lines that survive the final prune are written. Writing
// every line and pruning afterwards spent most of an import's time in
// the database and left it mostly empty pages.
//
// "Newest" is the order the prune uses: by time, then by the order the
// lines were read (the database's ids follow that order).
type keeper struct {
	max      int
	services map[string]*keptHeap
	seq      int64
	bytes    int
	// flush writes lines out; the keeper passes them oldest read first.
	flush func([]store.Line) error
}

type kept struct {
	seen time.Time
	seq  int64
	// line is nil once written.
	line *store.Line
}

func newKeeper(max int, flush func([]store.Line) error) *keeper {
	return &keeper{max: max, services: map[string]*keptHeap{}, flush: flush}
}

// add offers a line. It is dropped at once when the service already
// holds max newer lines.
func (k *keeper) add(l store.Line) error {
	k.seq++
	e := &kept{seen: l.Seen, seq: k.seq, line: &l}
	h := k.services[l.Service]
	if h == nil {
		h = &keptHeap{}
		k.services[l.Service] = h
	}
	if h.Len() < k.max {
		heap.Push(h, e)
	} else if older((*h)[0], e) {
		k.forget((*h)[0])
		(*h)[0] = e
		heap.Fix(h, 0)
	} else {
		return nil
	}
	k.bytes += size(l)
	if k.bytes > importBuffer {
		return k.write()
	}
	return nil
}

// forget drops a line pushed out by a newer one. A line already written
// stays in the database until the prune.
func (k *keeper) forget(e *kept) {
	if e.line != nil {
		k.bytes -= size(*e.line)
	}
}

// write saves every line held and not yet written. The lines stay in the
// heaps, without their text, so later lines are still ranked against
// them.
func (k *keeper) write() error {
	var out []*kept
	for _, h := range k.services {
		for _, e := range *h {
			if e.line != nil {
				out = append(out, e)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	lines := make([]store.Line, len(out))
	for i, e := range out {
		lines[i] = *e.line
	}
	if err := k.flush(lines); err != nil {
		return err
	}
	for _, e := range out {
		e.line = nil
	}
	k.bytes = 0
	return nil
}

func size(l store.Line) int {
	return len(l.Raw) + len(l.Source) + len(l.Service) + len(l.TraceID) + 200
}

// older reports whether a would be pruned before b.
func older(a, b *kept) bool {
	if !a.seen.Equal(b.seen) {
		return a.seen.Before(b.seen)
	}
	return a.seq < b.seq
}

// keptHeap has the oldest line on top.
type keptHeap []*kept

func (h keptHeap) Len() int           { return len(h) }
func (h keptHeap) Less(i, j int) bool { return older(h[i], h[j]) }
func (h keptHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *keptHeap) Push(x any)        { *h = append(*h, x.(*kept)) }
func (h *keptHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
}
