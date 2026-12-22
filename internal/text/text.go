// Package text trims and redacts diagnostic text.
package text

import "strings"

// Redacted replaces a secret in captured text.
const Redacted = "[redacted]"

// Head returns at most the first n bytes of s as valid UTF-8.
func Head(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}

// Tail returns at most the last n bytes of s as valid UTF-8.
func Tail(s string, n int) string {
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return strings.ToValidUTF8(s, "")
}

// HeadRunes returns at most the first n characters of s.
func HeadRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// TailRunes returns at most the last n characters of s.
func TailRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[len(r)-n:])
	}
	return s
}

// Redact replaces every secret in s. Redact before trimming: a secret cut in half no longer matches.
func Redact(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, Redacted)
		}
	}
	return s
}
