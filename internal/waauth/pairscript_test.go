package waauth

import (
	"strings"
	"testing"
)

// TestPairScriptStopsPollingOnReload pins the one-reload rule: the reload
// claims a finished pairing and can outlast one poll period, so a later tick
// must not start a second reload that cancels the redirect.
func TestPairScriptStopsPollingOnReload(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"clearInterval(timer)", "if (reloading) { return; }", "timer = setInterval("} {
		if !strings.Contains(pairScript, want) {
			t.Errorf("pairScript lacks %q", want)
		}
	}

	if strings.Count(pairScript, "location.reload()") != 1 {
		t.Errorf("pairScript calls location.reload() %d times, want 1 (inside the guarded reload)", strings.Count(pairScript, "location.reload()"))
	}
}

// TestPairScriptKeepsTheFormOnStateChange pins the fix for the phone field
// being wiped: a change between the preparing and the code state is copied
// into the data-slot blocks, never answered with a reload, and the script
// replaces nothing outside them. Only a failed page, a 204 or a gone step
// reloads; a rate limit or a server error is retried at the next tick.
func TestPairScriptKeepsTheFormOnStateChange(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		`'[data-slot="' + name + '"]'`,
		"=== 'failed'",
		"res.status === 429 || res.status >= 500",
	} {
		if !strings.Contains(pairScript, want) {
			t.Errorf("pairScript lacks %q", want)
		}
	}

	for _, banned := range []string{"phone-form", "#phone", "getAttribute('data-state') !== section"} {
		if strings.Contains(pairScript, banned) {
			t.Errorf("pairScript mentions %q: a state change must not reload or touch the form", banned)
		}
	}
}
