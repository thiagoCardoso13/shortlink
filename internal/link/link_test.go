package link

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNewCodeLengthAndAlphabet(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		c, err := NewCode(CodeLength)
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != CodeLength {
			t.Fatalf("length %d", len(c))
		}
		for _, r := range c {
			if !strings.ContainsRune(alphabet, r) {
				t.Fatalf("char %q outside alphabet", r)
			}
		}
		seen[c] = true
	}
	if len(seen) < 1990 {
		t.Fatalf("too many repeats: %d distinct of 2000", len(seen))
	}
}

// Rejection sampling must keep the distribution flat: no character more than 25% off the mean.
func TestNewCodeIsUniform(t *testing.T) {
	counts := map[rune]int{}
	total := 0
	for i := 0; i < 20000; i++ {
		c, _ := NewCode(CodeLength)
		for _, r := range c {
			counts[r]++
			total++
		}
	}
	mean := float64(total) / float64(len(alphabet))
	for _, r := range alphabet {
		d := float64(counts[r]) / mean
		if d < 0.9 || d > 1.1 {
			t.Fatalf("char %q frequency %.2f of mean", r, d)
		}
	}
}

func TestValidateAlias(t *testing.T) {
	good := []string{"abc", "My-Link_1", strings.Repeat("a", 32)}
	for _, a := range good {
		if err := ValidateAlias(a); err != nil {
			t.Errorf("%q: %v", a, err)
		}
	}
	bad := []string{"", "ab", strings.Repeat("a", 33), "has space", "ñandú", "a/b", "API", "Healthz", "a.b"}
	for _, a := range bad {
		if err := ValidateAlias(a); !errors.Is(err, ErrBadAlias) {
			t.Errorf("%q: want ErrBadAlias, got %v", a, err)
		}
	}
}

func TestValidateURL(t *testing.T) {
	ok := map[string]string{
		"https://example.com":              "https://example.com",
		"  HTTP://Example.com/a?b=1#c  ":   "http://Example.com/a?b=1#c",
		"https://example.com:8080/x y":     "https://example.com:8080/x%20y",
		"https://sub.example.co.uk/p/q?r=": "https://sub.example.co.uk/p/q?r=",
	}
	for in, want := range ok {
		got, err := ValidateURL(in, "short.test")
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "   ", "example.com", "javascript:alert(1)", "data:text/html,hi", "ftp://example.com", "file:///etc/passwd",
		"https://", "http:///path", "https://user:pw@example.com", "https://short.test/abc", "https://SHORT.test",
		"https://example.com/\x00", "https://example.com/" + strings.Repeat("a", MaxURLLen), "http://[::1",
	}
	for _, in := range bad {
		if _, err := ValidateURL(in, "short.test"); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("%q: want ErrInvalidURL, got %v", in, err)
		}
	}
}

func TestTargetExpired(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Second), now.Add(time.Second)
	cases := []struct {
		exp  *time.Time
		want bool
	}{{nil, false}, {&past, true}, {&now, true}, {&future, false}}
	for i, c := range cases {
		if got := (Target{ExpiresAt: c.exp}).Expired(now); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}
