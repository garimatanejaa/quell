package ingest

import (
	"strings"
	"testing"
	"time"
)

func TestSplitHeader(t *testing.T) {
	cases := []struct {
		name, in, logger, msg string
		ok                    bool
	}{
		{"logback with trace ids",
			"2026-12-23:59:59.201 [http-nio-8080-exec-104] - , with.app.SlotAdapter trace_id=22161c311bfa span_id=734d5c761adb trace_flags=01 INFO service.SlotAdapter - Fetched 12 slots",
			"service.SlotAdapter", "Fetched 12 slots", true},
		{"spring boot default",
			"2026-12-08T10:00:00.123+05:30  INFO 4242 --- [main] com.example.App : Started App in 2.1 seconds",
			"com.example.App", "Started App in 2.1 seconds", true},
		{"python logging",
			"2026-12-08 10:00:00,123 - ERROR - app.payments - charge failed",
			"", "", false},
		{"message that only looks like one",
			"ERROR payment failed - retrying in 5s",
			"", "", false},
		{"no level", "just some text - with a dash", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logger, msg, ok := splitHeader(c.in)
			if ok != c.ok || (ok && (logger != c.logger || msg != c.msg)) {
				t.Errorf("splitHeader = (%q, %q, %v), want (%q, %q, %v)", logger, msg, ok, c.logger, c.msg, c.ok)
			}
		})
	}
}

// A line as it arrives from Fluent Bit on Kubernetes: JSON around a
// container-runtime prefix around a colored logback line.
const k8sLine = `{"msg":"2026-12-06T23:59:59.201681404Z stdout F 2026-12-23:59:59.201 [http-nio-8080-exec-104] - , with.app.SlotAdapter trace_id=22161c311bfaee2c span_id=734d5c761adb9d15 trace_flags=01 \u001b[32mINFO\u001b[m service.SlotAdapter - Evicted cache for partnerId: 4821","deployment_name":"booking-service"}`

func TestKubernetesSpringLine(t *testing.T) {
	r := parse(k8sLine)
	if r.Message != "Evicted cache for partnerId: 4821" {
		t.Errorf("Message = %q", r.Message)
	}
	if r.TraceID != "22161c311bfaee2c" {
		t.Errorf("TraceID = %q", r.TraceID)
	}
	if r.Level != "INFO" || r.Logger != "service.SlotAdapter" {
		t.Errorf("Level %q, Logger %q", r.Level, r.Logger)
	}
	want := time.Date(2026, 12, 6, 23, 59, 59, 201681404, time.UTC)
	if !r.Time.Equal(want) {
		t.Errorf("Time = %v, want the container runtime's %v", r.Time, want)
	}
}

func TestRawHasNoColorCodes(t *testing.T) {
	var recs []Record
	j := NewJoiner(func(r Record) { recs = append(recs, r) })
	j.Push(k8sLine)
	j.Flush()
	if len(recs) != 1 || strings.Contains(recs[0].Raw, "\x1b") || strings.Contains(recs[0].Raw, "stdout F") {
		t.Errorf("Raw = %q", recs[0].Raw)
	}
}

func TestStackTraceInsideContainerPrefix(t *testing.T) {
	log := "2026-12-06T23:59:59.1Z stdout F 2026-12-06 23:59:59 ERROR app.Pay - charge failed\n" +
		"2026-12-06T23:59:59.1Z stdout F java.lang.IllegalStateException: boom\n" +
		"2026-12-06T23:59:59.1Z stdout F \tat app.Pay.charge(Pay.java:88)\n" +
		"2026-12-06T23:59:59.2Z stdout F 2026-12-06 23:59:59 INFO app.Pay - next\n"
	var recs []Record
	if err := Read(strings.NewReader(log), func(r Record) { recs = append(recs, r) }); err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || !strings.Contains(recs[0].Raw, "Pay.java:88") {
		t.Fatalf("records = %+v", recs)
	}
}
