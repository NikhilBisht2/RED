package store

import (
	"strings"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	tests := []struct {
		pattern, s string
		want       bool
	}{
		// literals and empties
		{"hello", "hello", true},
		{"hello", "hellO", false},
		{"hello", "hell", false},
		{"", "", true},
		{"", "a", false},
		{"a", "", false},

		// ? matches exactly one byte
		{"h?llo", "hello", true},
		{"h?llo", "hllo", false},
		{"?", "", false},
		{"???", "abc", true},

		// * matches anything, including nothing
		{"*", "", true},
		{"*", "anything", true},
		{"h*llo", "hllo", true},
		{"h*llo", "heeeello", true},
		{"h*llo", "hellox", false},
		{"*llo", "hello", true},
		{"hel*", "hello", true},
		{"**a", "bbba", true},
		{"a*b*c", "aXXbYYc", true},
		{"a*b*c", "aXXcYYb", false},

		// bug fixed: '*' used to be treated as a literal when s also had a '*'
		{"*b", "*xb", true},
		{"a*c", "a*xc", true},

		// [] classes
		{"h[ae]llo", "hello", true},
		{"h[ae]llo", "hallo", true},
		{"h[ae]llo", "hillo", false},
		{"h[^e]llo", "hallo", true},
		{"h[^e]llo", "hello", false},
		{"h[a-b]llo", "hallo", true},
		{"h[a-b]llo", "hbllo", true},
		{"h[a-b]llo", "hcllo", false},
		{"[z-a]", "m", true}, // reversed range is accepted
		{"[a-]", "-", true},  // trailing '-' is a literal
		{"[a-]", "a", true},
		{"[a-]", "b", false},
		{"[0-9][0-9]", "42", true},
		{"[0-9][0-9]", "4x", false},
		{"[\\]]", "]", true},   // escaped ] inside a class
		{"[abc", "[abc", true}, // unclosed bracket: '[' is literal
		{"[abc", "a", false},

		// escapes
		{"\\*", "*", true},
		{"\\*", "abc", false}, // bug fixed: an escaped * must never act as a wildcard
		{"\\*", "", false},
		{"a\\?b", "a?b", true},
		{"a\\?b", "axb", false},
		{"\\[a\\]", "[a]", true},
		{"a\\", "a\\", true}, // trailing backslash is a literal backslash

		// keys with prefixes, the typical real use
		{"user:*", "user:42", true},
		{"user:*", "users:42", false},
		{"*:session", "abc:session", true},
	}
	for _, tc := range tests {
		if got := Match(tc.pattern, tc.s); got != tc.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

// The classic exponential-blowup input for recursive matchers. Ours is O(n*m).
func TestMatchPathologicalIsFast(t *testing.T) {
	pattern := strings.Repeat("a*", 12) + "b"
	s := strings.Repeat("a", 5000)

	done := make(chan bool, 1)
	go func() { done <- Match(pattern, s) }()

	select {
	case got := <-done:
		if got {
			t.Error("no 'b' in s, must not match")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Match took over 2s: the algorithm is not linear-time")
	}
}

func escapeGlob(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Run with: go test -fuzz=FuzzMatch -fuzztime=20s
// Properties: never panics, and a string with every special byte escaped
// always matches itself (and "*" always matches).
func FuzzMatch(f *testing.F) {
	f.Add("h*llo", "hello")
	f.Add("[a-z]?\\*", "q1*")
	f.Add("[", "[")
	f.Add("\\", "\\")
	f.Add("[^", "x")

	f.Fuzz(func(t *testing.T, pattern, s string) {
		_ = Match(pattern, s) // must not panic or hang
		if !Match(escapeGlob(s), s) {
			t.Fatalf("escaped %q (%q) must match itself", s, escapeGlob(s))
		}
		if !Match("*", s) {
			t.Fatalf("* must match %q", s)
		}
	})
}

func BenchmarkMatch(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Match("user:*:session:[0-9]?", "user:12345:session:42")
	}
}
