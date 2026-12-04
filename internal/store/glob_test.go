package store

import "testing"

func TestPatternsOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"internal/auth/jwt.go", `internal\auth\jwt.go`, true},
		{"internal/auth/**", "internal/auth/sub/token.go", true},
		{"internal/auth/sub/token.go", "internal/auth/**", true},
		{"internal/auth/*.go", "internal/auth/jwt.go", true},
		{"internal/auth/*.go", "internal/auth/sub/jwt.go", false},
		{"internal/auth/**", "internal/broker/**", false},
		{"cmd/agora/main.go", "internal/store/sqlite.go", false},
	}
	for _, tc := range cases {
		got := PatternsOverlap(tc.a, tc.b)
		if got != tc.want {
			t.Errorf("PatternsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
