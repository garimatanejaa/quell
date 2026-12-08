package noise

import (
	"strings"
	"testing"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/patterns"
)

// analyze runs a log through the real pipeline, then Analyze.
func analyze(t *testing.T, log string) Report {
	t.Helper()
	a := patterns.New(drain.DefaultConfig())
	if err := ingest.Read(strings.NewReader(log), a.Add); err != nil {
		t.Fatal(err)
	}
	return Analyze(a.Patterns(), Options{})
}

func find(r Report, k Kind) *Finding {
	for i := range r.Findings {
		if r.Findings[i].Kind == k {
			return &r.Findings[i]
		}
	}
	return nil
}

func TestDuplicatePair(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 30; i++ {
		b.WriteString("INFO Admin getAdminBookings called: searchType=bookingId trace_id=aaaa000" + string(rune('a'+i%26)) + "\n")
		b.WriteString("INFO Fetching admin bookings: searchType=bookingId trace_id=aaaa000" + string(rune('a'+i%26)) + "\n")
		b.WriteString("INFO user 7 did something else entirely here\n")
	}
	r := analyze(t, b.String())
	f := find(r, Duplicate)
	if f == nil {
		t.Fatalf("no duplicate found; findings: %+v", r.Findings)
	}
	if r.Cut != 30 {
		t.Errorf("Cut = %d, want 30", r.Cut)
	}
	if f.Save != 30 || !strings.HasPrefix(f.Patterns[0].Template, "Fetching admin bookings") {
		t.Errorf("duplicate = save %d, first %q", f.Save, f.Patterns[0].Template)
	}
}

func TestLoopPerRequest(t *testing.T) {
	var b strings.Builder
	for req := 0; req < 10; req++ {
		id := "trace_id=bbbb00" + string(rune('a'+req)) + "0"
		b.WriteString("INFO slot summary started " + id + "\n")
		for day := 0; day < 4; day++ {
			b.WriteString("INFO SLOTS_BY_DAY hub=12 day=" + string(rune('0'+day)) + " count=5 " + id + "\n")
		}
	}
	r := analyze(t, b.String())
	f := find(r, PerRequestLoop)
	if f == nil {
		t.Fatalf("no loop found; findings: %+v", r.Findings)
	}
	if f.Save != 30 || !strings.Contains(f.Why, "4.0 times per request") {
		t.Errorf("loop finding = save %d, why %q", f.Save, f.Why)
	}
}

func TestConstantFieldAndVolume(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 50; i++ {
		b.WriteString("INFO Evicting cache for 1 partners\n")
		b.WriteString("INFO handled request number " + strings.Repeat("x", i%3+1) + "\n")
	}
	r := analyze(t, b.String())
	if f := find(r, ConstantField); f == nil || !strings.Contains(f.Why, "is always 1") {
		t.Errorf("constant field finding = %+v", f)
	}
	if f := find(r, HighVolume); f == nil {
		t.Errorf("no high-volume finding: %+v", r.Findings)
	}
}

func TestErrorsAreNeverNoise(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 100; i++ {
		b.WriteString("ERROR payment failed for order 77\n")
	}
	if r := analyze(t, b.String()); len(r.Findings) != 0 {
		t.Errorf("errors reported as noise: %+v", r.Findings)
	}
}
