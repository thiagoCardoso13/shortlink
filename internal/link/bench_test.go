package link

import "testing"

func BenchmarkNewCode(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := NewCode(CodeLength); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateURL(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ValidateURL("https://example.com/a/path?with=query#frag", "short.test"); err != nil {
			b.Fatal(err)
		}
	}
}
