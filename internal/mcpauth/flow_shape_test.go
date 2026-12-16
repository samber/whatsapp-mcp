package mcpauth

import (
	"net/url"
	"strings"
	"testing"
)

// TestAuthorizeShapeOffender checks that the refused parameter is named, at
// each cap boundary.
func TestAuthorizeShapeOffender(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		query url.Values
		want  string
	}{
		{"empty", url.Values{}, ""},
		{"state at cap", url.Values{paramState: {strings.Repeat("a", maxStateBytes)}}, ""},
		{"chatgpt state of 765 bytes", url.Values{paramState: {strings.Repeat("a", 765)}}, ""},
		{"state over cap", url.Values{paramState: {strings.Repeat("a", maxStateBytes+1)}}, paramState},
		{"scope at cap", url.Values{paramScope: {strings.Repeat("a", maxAuthorizeParamBytes)}}, ""},
		{"scope over cap", url.Values{paramScope: {strings.Repeat("a", maxAuthorizeParamBytes+1)}}, paramScope},
		{"scope repeated", url.Values{paramScope: {"a", "b"}}, paramScope},
		{"resource at max values", url.Values{paramResource: make([]string, maxResourceValues)}, ""},
		{"resource over max values", url.Values{paramResource: make([]string, maxResourceValues+1)}, paramResource},
		{"unknown param ignored", url.Values{"extra": {strings.Repeat("a", maxAuthorizeParamBytes+1)}}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := authorizeShapeOffender(tt.query); got != tt.want {
				t.Errorf("authorizeShapeOffender = %q, want %q", got, tt.want)
			}
		})
	}
}
