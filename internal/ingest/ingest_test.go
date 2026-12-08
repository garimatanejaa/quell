package ingest

import (
	"strings"
	"testing"
)

func read(t *testing.T, s string) []Record {
	t.Helper()
	var out []Record
	if err := Read(strings.NewReader(s), func(r Record) { out = append(out, r) }); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPlainTextLevels(t *testing.T) {
	recs := read(t, "2026-12-08 10:00:00 INFO server started\n[ERROR] db down\nno level here\n")
	want := []string{"INFO", "ERROR", ""}
	if len(recs) != len(want) {
		t.Fatalf("got %d records, want %d", len(recs), len(want))
	}
	for i, r := range recs {
		if r.Level != want[i] {
			t.Errorf("record %d level %q, want %q", i, r.Level, want[i])
		}
	}
}

func TestJSONLines(t *testing.T) {
	recs := read(t, `{"level":"warn","msg":"slow query","ms":812}
{"level":50,"time":1,"msg":"crashed"}
{"severity":"INFO","message":"hello"}
`)
	want := []struct{ msg, lvl string }{{"slow query", "WARN"}, {"crashed", "ERROR"}, {"hello", "INFO"}}
	for i, w := range want {
		if recs[i].Message != w.msg || recs[i].Level != w.lvl {
			t.Errorf("record %d = (%q, %q), want (%q, %q)", i, recs[i].Message, recs[i].Level, w.msg, w.lvl)
		}
	}
}

func TestStackTracesJoin(t *testing.T) {
	log := `ERROR request failed
java.lang.NullPointerException: boom
	at com.shop.Cart.add(Cart.java:42)
	at com.shop.Api.handle(Api.java:10)
Caused by: java.io.IOException
	... 3 more
INFO next request
ERROR checkout crashed
Traceback (most recent call last):
  File "app.py", line 3, in <module>
ValueError: bad
INFO after python
panic: boom

goroutine 1 [running]:
main.main()
	/app/main.go:9 +0x1d
INFO after go
`
	recs := read(t, log)
	for _, r := range recs {
		t.Logf("line %d: %q", r.Line, r.Raw)
	}
	if len(recs) != 6 {
		t.Fatalf("got %d records, want 6", len(recs))
	}
	if !strings.Contains(recs[0].Raw, "NullPointerException") || !strings.Contains(recs[0].Raw, "... 3 more") {
		t.Errorf("java trace not joined to its log line: %q", recs[0].Raw)
	}
	if recs[1].Message != "INFO next request" || recs[1].Line != 7 {
		t.Errorf("record after java trace = %+v", recs[1])
	}
	if !strings.HasSuffix(recs[2].Raw, "ValueError: bad") {
		t.Errorf("python traceback not joined: %q", recs[2].Raw)
	}
	if recs[3].Message != "INFO after python" {
		t.Errorf("record after python trace = %+v", recs[3])
	}
	if !strings.HasPrefix(recs[4].Raw, "panic: boom") || !strings.HasSuffix(recs[4].Raw, "main.go:9 +0x1d") {
		t.Errorf("go panic not joined: %q", recs[4].Raw)
	}
	if recs[5].Message != "INFO after go" {
		t.Errorf("record after go panic = %+v", recs[5])
	}
}

func TestSkipsBlankLines(t *testing.T) {
	if recs := read(t, "\n\n  \nhello\n\n"); len(recs) != 1 {
		t.Errorf("got %d records, want 1", len(recs))
	}
}
