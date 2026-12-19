package mcpauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestBoundToBrowser_OneBindingCookieOnly sends the binding value in every
// way a request can carry it. Only one cookie under the host-only name binds:
// the name without the __Host- prefix is one another host of the same site
// can set, and two cookies of one name mean one of them was planted.
func TestBoundToBrowser_OneBindingCookieOnly(t *testing.T) {
	t.Parallel()

	const (
		csrf  = "the-binding-value"
		other = "another-value"
	)

	name := bindingCookie(KindMCP)

	cases := []struct {
		title  string
		header string
		want   bool
	}{
		{"the binding cookie", name + "=" + csrf, true},
		{"no cookie", "", false},
		{"a wrong value", name + "=" + other, false},
		{"the name without the prefix", "mcpauth_csrf=" + csrf, false},
		{"twice, the right value first", name + "=" + csrf + "; " + name + "=" + other, false},
		{"twice, the right value last", name + "=" + other + "; " + name + "=" + csrf, false},
		{"twice, the same value", name + "=" + csrf + "; " + name + "=" + csrf, false},
	}

	for _, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/oauth/callback", nil)
			if tc.header != "" {
				r.Header.Set("Cookie", tc.header)
			}

			if got := boundToBrowser(r, &Pending{Kind: KindMCP, csrf: csrf}); got != tc.want {
				t.Errorf("boundToBrowser = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestBindingCookie_NamesCarryTheHostPrefix checks the name of every kind:
// an app's own kind must get the prefix too.
func TestBindingCookie_NamesCarryTheHostPrefix(t *testing.T) {
	t.Parallel()

	for kind, want := range map[string]string{
		KindMCP: "__Host-mcpauth_csrf",
		"web":   "__Host-mcpauth_csrf_web",
	} {
		if got := bindingCookie(kind); got != want {
			t.Errorf("bindingCookie(%q) = %q, want %q", kind, got, want)
		}
	}
}
