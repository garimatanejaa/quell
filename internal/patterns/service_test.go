package patterns

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
)

func TestServicesGroupApart(t *testing.T) {
	a := New(drain.DefaultConfig())
	for i := 0; i < 5; i++ {
		a.Add(ingest.Record{Message: fmt.Sprintf("cache miss for key %d", i), Service: "orders"})
		a.Add(ingest.Record{Message: fmt.Sprintf("cache miss for key %d", i), Service: "payments"})
	}
	ps := a.Patterns()
	if len(ps) != 2 || ps[0].Service == ps[1].Service || ps[0].ID == ps[1].ID {
		t.Fatalf("patterns: %+v", ps)
	}

	// Restored patterns keep their service, and new ones get fresh IDs.
	b := New(drain.DefaultConfig())
	for _, p := range ps {
		b.Restore(*p)
	}
	q, isNew := b.Observe(ingest.Record{Message: "cache miss for key 9", Service: "payments"})
	if isNew || q.Service != "payments" || q.Count != 6 {
		t.Errorf("restored match: new=%v %+v", isNew, q)
	}
	r, isNew := b.Observe(ingest.Record{Message: "cache miss for key 9", Service: "cart"})
	if !isNew || r.ID <= 2 {
		t.Errorf("new service pattern: new=%v id=%d", isNew, r.ID)
	}
}

func TestAddAllMatchesAdd(t *testing.T) {
	var rs []ingest.Record
	for i := 0; i < 3000; i++ {
		rs = append(rs, ingest.Record{
			Message: fmt.Sprintf("user %d paid %d.%02d for order ord-%x", i%37, i, i%100, i*7919),
			Service: []string{"a", "b"}[i%2], TraceID: fmt.Sprint(i / 3), Line: i + 1,
		})
	}
	one := New(drain.DefaultConfig())
	for _, r := range rs {
		one.Add(r)
	}
	all := New(drain.DefaultConfig())
	all.AddAll(rs)
	want, got := one.Patterns(), all.Patterns()
	if len(want) != len(got) {
		t.Fatalf("%d vs %d patterns", len(want), len(got))
	}
	for i := range want {
		w, g := *want[i], *got[i]
		w.cluster, g.cluster = nil, nil
		w.FirstSeen, w.LastSeen = g.FirstSeen, g.LastSeen // read time, not in the lines
		if !reflect.DeepEqual(w, g) {
			t.Errorf("pattern %d differs:\n%+v\n%+v", i, w, g)
		}
	}
}
