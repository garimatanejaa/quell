package ingest

import "testing"

func TestServiceName(t *testing.T) {
	for in, want := range map[string]string{
		"booking-service":                             "booking-service",
		"admin-dashboard-backend-7dbc898cb-jz4wb":     "admin-dashboard-backend",
		"booking-service-deployment-744c7d9f8b-x9k2p": "booking-service",
		"booking-service-deployment":                  "booking-service",
		"kafka-0":                                     "kafka",
		"admin-panel":                                 "admin-panel",
		"payments-api-5f6d8":                          "payments-api",
	} {
		if got := ServiceName(in); got != want {
			t.Errorf("ServiceName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestServiceFromJSON(t *testing.T) {
	for line, want := range map[string]string{
		`{"message":"hi","deployment_name":"booking-service"}`:                                                     "booking-service",
		`{"msg":"hi","kubernetes":{"labels":{"app":"orders"},"pod_name":"orders-6b7c9d8f5-abcde"}}`:                "orders",
		`{"msg":"hi","kubernetes":{"pod_name":"orders-6b7c9d8f5-xk2pz"}}`:                                          "orders",
		`{"msg":"hi","service.name":"cart"}`:                                                                       "cart",
		`{"msg":"hi","tag_key":"kubernetes.var.log.containers.payments-7dbc898cb-jz4wb_prod_payments-1a2b3c.log"}`: "payments",
		`{"msg":"hi"}`:    "",
		`plain text line`: "",
	} {
		if got := parse(line).Service; got != want {
			t.Errorf("%s: service %q, want %q", line, got, want)
		}
	}
}

// A line from another service is never glued onto a record as if it were
// part of its stack trace.
func TestStackTraceStaysWithItsService(t *testing.T) {
	in := `{"msg":"boom","app":"a","level":"error"}
{"msg":"\tat x.Y.z(Y.java:1)","app":"b"}
{"msg":"\tat x.Y.z(Y.java:2)","app":"a"}
`
	rs := read(t, in)
	if len(rs) < 2 || rs[0].Raw != "boom" || rs[0].Service != "a" || rs[1].Service != "b" {
		for _, r := range rs {
			t.Logf("%s: %q", r.Service, r.Raw)
		}
		t.Fatalf("got %d records", len(rs))
	}
}

func TestFindTraceID(t *testing.T) {
	for in, want := range map[string]string{
		"x trace_id=11f03529ca48a2d181c3da5b719e1647 span_id=6d7b": "11f03529ca48a2d181c3da5b719e1647",
		`{"traceId": "4bf92f3577b34da6"}`:                          "4bf92f3577b34da6",
		"X-Request-Id=req-1234abcd done":                           "req-1234abcd",
		"request.id: abcdefgh":                                     "abcdefgh",
		"retrace_id=abcdefgh123":                                   "",
		"trace_id=short":                                           "",
		"tracer started, traceid missing":                          "",
		"dd.trace_id=1234567890123":                                "1234567890123",
	} {
		if got := findTraceID(in); got != want {
			t.Errorf("findTraceID(%q) = %q, want %q", in, got, want)
		}
	}
}
