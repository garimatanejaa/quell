package noise

import (
	"fmt"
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

func TestCallerAndCalleeLogTheSameEvent(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		tr := "trace_id=" + strings.Repeat(string(rune('a'+i%26)), 8) + string(rune('0'+i/26))
		b.WriteString(`{"msg":"Creating payment for order 1` + string(rune('0'+i%10)) + ` ` + tr + `","app":"checkout","level":"info"}` + "\n")
		b.WriteString(`{"msg":"Creating payment for order 1` + string(rune('0'+i%10)) + ` amount 20 ` + tr + `","app":"payments","level":"info"}` + "\n")
		b.WriteString(`{"msg":"payments health ok ` + tr + `","app":"payments","level":"info"}` + "\n")
	}
	r := analyze(t, b.String())
	f := find(r, Duplicate)
	if f == nil {
		t.Fatalf("no duplicate; findings: %+v", r.Findings)
	}
	if f.Service != "checkout" || f.Title() != "Logged by both caller and callee" || !strings.Contains(f.Why, "checkout and then by payments") {
		t.Errorf("finding: service %q title %q why %q", f.Service, f.Title(), f.Why)
	}
	if len(r.Services) != 2 || r.Services[0].Service != "payments" || r.Services[1].Cut != 40 {
		t.Errorf("services: %+v", r.Services)
	}
}

func TestVolumeIsPerService(t *testing.T) {
	var b strings.Builder
	// A big service with many kinds of lines, and a small one where one
	// line is most of its output.
	for i := 0; i < 2000; i++ {
		b.WriteString(`{"msg":"big event kind` + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + ` done","app":"big","level":"info"}` + "\n")
	}
	for i := 0; i < 30; i++ {
		b.WriteString(`{"msg":"small poll tick","app":"small","level":"info"}` + "\n")
	}
	r := analyze(t, b.String())
	for _, f := range r.Findings {
		if f.Kind == HighVolume && f.Service == "small" && strings.Contains(f.Why, "the lines from small") {
			return
		}
	}
	t.Fatalf("small's line not flagged (it is under 2%% of all lines, but all of small's): %+v", r.Findings)
}

func TestSampleLinesThatCarryIDs(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&b, "INFO payment captured for order %d\n", 100000+i)
		fmt.Fprintf(&b, "INFO cache warm region=ap-south-%d\n", i%2)
		if i%10 == 0 {
			fmt.Fprintf(&b, "INFO nightly job %d step done\n", i)
		}
	}
	// A pattern with any WARN among its lines is never touched.
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "INFO POST /orders 201 %dms\n", i)
	}
	b.WriteString("WARN POST /orders 502 31ms\n")
	r := analyze(t, b.String())
	var sampled, demoted bool
	for _, f := range r.Findings {
		tmpl := f.Patterns[0].Template
		switch {
		case strings.Contains(tmpl, "payment captured"):
			sampled = f.SampleOneIn > 0 && f.Save == 3000-3000/f.SampleOneIn && strings.Contains(f.Fix, "log 1 in")
		case strings.Contains(tmpl, "cache warm"):
			demoted = f.SampleOneIn == 0 && strings.Contains(f.Fix, "DEBUG")
		case strings.Contains(tmpl, "POST"):
			t.Errorf("pattern with a WARN line flagged: %+v", f)
		}
	}
	if !sampled || !demoted {
		t.Errorf("sampled=%v demoted=%v: %+v", sampled, demoted, r.Findings)
	}
}
