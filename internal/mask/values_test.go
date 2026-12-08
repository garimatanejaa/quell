package mask

import (
	"reflect"
	"testing"
)

func texts(vs []Value) []string {
	var out []string
	for _, v := range vs {
		out = append(out, v.Kind+"="+v.Text)
	}
	return out
}

func TestValues(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"ERROR payment failed for user 42 order 9917", []string{"num=42", "num=9917"}},
		{"2026-12-08 10:15:30,123 INFO took 11ms for bob@example.com",
			[]string{"time=2026-12-08 10:15:30,123", "num=11", "email=bob@example.com"}},
		{"GET /api/v1/users/7101/orders from 10.0.0.12:443", []string{"num=7101", "ip=10.0.0.12:443"}},
		{"request 550e8400-e29b-41d4-a716-446655440000 commit 9fceb02d0ae5 ptr 0xdeadbeef",
			[]string{"uuid=550e8400-e29b-41d4-a716-446655440000", "hex=9fceb02d0ae5", "hex=0xdeadbeef"}},
		{"calling stripe with token=sk_live_abcdefghijklmnop1234 for user 5", []string{"secret=", "num=5"}},
		{"slots for date=2026-12-07 from 2026-12-07T06:00", []string{"date=2026-12-07", "time=2026-12-07T06:00"}},
		{"no values here", nil},
	}
	for _, c := range cases {
		got := texts(Values(c.in, Line(c.in)))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("Values(%q)\n got  %v\n want %v", c.in, got, c.want)
		}
	}
}

func TestValuesOffsets(t *testing.T) {
	in := "user 42 paid"
	masked := Line(in)
	vs := Values(in, masked)
	if len(vs) != 1 || masked[vs[0].At:vs[0].At+5] != "<num>" {
		t.Errorf("offset %v doesn't point at the placeholder in %q", vs, masked)
	}
}

func TestValuesNeverKeepSecrets(t *testing.T) {
	in := "card 4111 1111 1111 1111 charged, password=hunter2 ok"
	vs := Values(in, Line(in))
	if len(vs) != 2 {
		t.Fatalf("got %d values, want 2: %+v", len(vs), vs)
	}
	for _, v := range vs {
		if v.Kind == "card" || v.Kind == "secret" {
			if v.Text != "" {
				t.Errorf("secret value kept: %+v", v)
			}
		}
	}
}
