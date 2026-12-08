package mask

import "testing"

func BenchmarkLine(b *testing.B) {
	s := "2026-12-08T10:00:13.013Z INFO GET /api/v1/users/7101/orders 200 11ms"
	for i := 0; i < b.N; i++ {
		Line(s)
	}
}
