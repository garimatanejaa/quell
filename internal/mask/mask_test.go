package mask

import (
	"strings"
	"testing"
)

func TestLine(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Fetching user 4821 from cache", "Fetching user <num> from cache"},
		{"request 550e8400-e29b-41d4-a716-446655440000 done in 88ms", "request <uuid> done in <num>ms"},
		{"login from 10.0.0.12:443 for bob@example.com", "login from <ip> for <email>"},
		{"GET /api/v1/users/42/orders 200", "GET /api/v1/users/<num>/orders <num>"},
		{"commit 9fceb02d0ae598e95dc970b74767f19372d61af8 pushed", "commit <hex> pushed"},
		{"ptr 0xdeadbeef", "ptr <hex>"},
		{"2026-12-08T10:15:30.123Z started", "<time> started"},
		{"2026-12-08 10:15:30,123 INFO ok", "<time> INFO ok"},
		{"[10:15:30] tick 7", "[<time>] tick <num>"},
		{"at 2026-12-08T10:15:30+05:30 done", "at <time> done"},
		{"took 1:02 min", "took <num>:<num> min"},
		{"date=2026-12-07, startTime=2026-12-07T06:00", "date=<date>, startTime=<time>"},
		{"we added a decade of data", "we added a decade of data"},
	}
	for _, c := range cases {
		if got := Line(c.in); got != c.want {
			t.Errorf("Line(%q)\n got  %q\n want %q", c.in, got, c.want)
		}
	}
}

func TestSecretsNeverSurvive(t *testing.T) {
	secrets := []string{
		"Authorization: Bearer abc.def-ghi_123",
		"token=supersecretvalue123",
		`{"api_key": "AbCdEf123456"}`,
		"password: hunter2",
		"key AKIAIOSFODNN7EXAMPLE used",
		"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl",
		"stripe sk_live_abcdefghijklmnop1234",
		"gh ghp_abcdefghijklmnopqrstuvwxyz0123",
		"card 4111 1111 1111 1111 charged",
	}
	leaks := []string{"abc.def-ghi_123", "supersecretvalue123", "AbCdEf123456", "hunter2",
		"AKIAIOSFODNN7EXAMPLE", "eyJhbGciOiJIUzI1NiJ9", "sk_live_abcdefghijklmnop1234",
		"ghp_abcdefghijklmnopqrstuvwxyz0123", "4111 1111 1111 1111"}
	for i, s := range secrets {
		for _, f := range []func(string) string{Line, Secrets} {
			if got := f(s); strings.Contains(got, leaks[i]) {
				t.Errorf("secret leaked: %q -> %q", s, got)
			}
		}
	}
}

func TestLongIDsAreNotCards(t *testing.T) {
	// 4111111111111112 fails the Luhn check, so it's an ID, not a card.
	for _, in := range []string{"order 4111111111111112 shipped", "tweet 1866103521234567890 liked"} {
		if got := Secrets(in); got != in {
			t.Errorf("Secrets(%q) = %q; long IDs should stay searchable", in, got)
		}
	}
	if got := Secrets("card 4111-1111-1111-1111 ok"); got != "card <card> ok" {
		t.Errorf("real card number not masked: %q", got)
	}
}

func TestSecretsKeepsOrdinaryValues(t *testing.T) {
	in := "user 42 at 10.0.0.1 ordered 3 items"
	if got := Secrets(in); got != in {
		t.Errorf("Secrets changed a line without secrets: %q", got)
	}
}
