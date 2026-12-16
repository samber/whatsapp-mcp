package tools

import (
	"strings"
	"unicode/utf8"
)

const (
	// truncationMark ends a bounded text so the model knows it was cut.
	truncationMark = "…"
)

// NonNil returns s, or an empty slice when s is nil, so a list is never
// JSON null in a tool output.
func NonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}

	return s
}

// boundText returns s as valid UTF-8 of at most n runes, ending with
// truncationMark when it was cut.
func boundText(s string, n int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "")
	if utf8.RuneCountInString(s) <= n {
		return s
	}

	keep := n - utf8.RuneCountInString(truncationMark)

	return strings.TrimSpace(string([]rune(s)[:keep])) + truncationMark
}
