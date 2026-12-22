package text

import "testing"

func TestTrimmingKeepsValidUTF8(t *testing.T) {
	tests := []struct{ name, got, want string }{
		{"head cuts inside a character", Head("aşb", 2), "a"},
		{"tail cuts inside a character", Tail("aşb", 2), "b"},
		{"head keeps short text", Head("ab", 5), "ab"},
		{"tail keeps short text", Tail("ab", 5), "ab"},
		{"head counts characters", HeadRunes("şşab", 2), "şş"},
		{"tail counts characters", TailRunes("abşş", 2), "şş"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func TestRedactSkipsEmptySecrets(t *testing.T) {
	if got := Redact("a tok b tok", "", "tok"); got != "a [redacted] b [redacted]" {
		t.Fatalf("got %q", got)
	}
}
