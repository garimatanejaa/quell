package codemap

import (
	"strings"
	"testing"
)

func TestFind(t *testing.T) {
	ix, err := Build("testdata/repo")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		template, logger, file string
		line                   int
	}{
		{"[PartnerBookingCacheService] Evicted cache for partnerId: <num>", "PartnerBookingCacheService",
			"src/main/java/app/PartnerBookingCacheService.java", 8},
		{"[PartnerBookingCacheService] Evicting cache for <num> partners", "", "src/main/java/app/PartnerBookingCacheService.java", 5},
		// Values the pattern shows (bookingId, false) aren't in the code; the call spans two lines.
		{"Admin getAdminBookings called: searchType=bookingId, hasSearch=false", "", "src/main/java/app/PartnerBookingCacheService.java", 14},
		{"payment timeout for order <num> after <num>ms", "", "svc/pay.go", 5},
		{"Fetching user <num> from cache", "", "svc/jobs.py", 2},
		// The method signature above the log call has the same words; the call wins.
		{"[PartnerController] [getPartnerPendingRequests] Request | partnerId=<num>", "", "src/main/java/app/PartnerController.java", 6},
		{"[PartnerController] [getPartnerPendingRequests] Response | partnerId=<num> | response=null", "", "src/main/java/app/PartnerController.java", 8},
		// A message split over three concatenated pieces.
		{"BOOKING_SLOT_SUMMARY_BATCH_COMPLETE hubId=<num>, skillId=<num>, durationCount=<num>, summaryRowCount=<num>", "",
			"src/main/java/app/PartnerController.java", 14},
	}
	for _, c := range cases {
		locs := ix.Find(c.template, c.logger, 3)
		if len(locs) == 0 {
			t.Errorf("%q: nothing found", c.template)
			continue
		}
		if locs[0].File != c.file || locs[0].Line != c.line {
			t.Errorf("%q: best match %s:%d (%q), want %s:%d", c.template, locs[0].File, locs[0].Line, locs[0].Text, c.file, c.line)
		}
	}
}

func TestOnlyCloseCandidates(t *testing.T) {
	ix, _ := Build("testdata/repo")
	// "Evicting cache for … partners" and "Evicted cache for partnerId" share words;
	// each should come back alone.
	for _, tmpl := range []string{
		"[PartnerBookingCacheService] Evicted cache for partnerId: <num>",
		"[PartnerBookingCacheService] Evicting cache for <num> partners",
		"[PartnerController] [getPartnerPendingRequests] Request | partnerId=<num>",
	} {
		if locs := ix.Find(tmpl, "", 3); len(locs) != 1 {
			t.Errorf("%q: %d candidates %+v, want just the right one", tmpl, len(locs), locs)
		}
	}
}

func TestSkipsVendoredCode(t *testing.T) {
	ix, _ := Build("testdata/repo")
	for _, l := range ix.Find("Evicted cache for partnerId: <num>", "", 10) {
		if l.File == "node_modules/x/index.js" {
			t.Error("searched node_modules")
		}
	}
}

func TestNoMatchForUnrelatedPattern(t *testing.T) {
	ix, _ := Build("testdata/repo")
	if locs := ix.Find("kafka consumer rebalanced partitions <num>", "", 3); len(locs) != 0 {
		t.Errorf("unrelated pattern matched %+v", locs)
	}
}

func TestRankSnippets(t *testing.T) {
	// Two hits from a code-search server for the same words; the second is
	// the statement that writes the pattern, starting at line 112 of its file.
	hits := []Snippet{
		{Repo: "booking-service", File: "src/Cache.java", Line: 150,
			Code: "public void warm() {\n    log.info(\"Evicted cache stats ready for partner group {}\", g);\n}"},
		{Repo: "booking-service", File: "src/PartnerBookingCacheService.java", Line: 112,
			Code: "for (Long id : ids) {\n    cache.remove(id);\n    log.info(\"[PartnerBookingCacheService] Evicted cache for partnerId: {}\", id);\n}"},
	}
	locs := Rank("[PartnerBookingCacheService] Evicted cache for partnerId: <num>", "", hits, 3)
	if len(locs) == 0 {
		t.Fatal("no match")
	}
	if locs[0].File != "booking-service:src/PartnerBookingCacheService.java" || locs[0].Line != 114 {
		t.Errorf("best = %s:%d, want booking-service:src/PartnerBookingCacheService.java:114", locs[0].File, locs[0].Line)
	}
}

func TestQuery(t *testing.T) {
	q := Query("[PartnerBookingCacheService] Evicted cache for partnerId: <num>", "service.cache.PartnerBookingCacheService")
	if !strings.HasPrefix(q, "PartnerBookingCacheService ") || !strings.Contains(q, "Evicted") || strings.Contains(q, "num") {
		t.Errorf("Query = %q", q)
	}
}
