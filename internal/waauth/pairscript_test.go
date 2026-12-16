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
