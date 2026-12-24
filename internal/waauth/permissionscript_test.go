package waauth

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

// TestPermissionPage_ShowsLoaderScript: the permission page carries
// permissionScript once, allowed by its hash alone, and the markup the script
// drives (the form flag, the button label, the hidden status note).
func TestPermissionPage_ShowsLoaderScript(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	b, page, f := h.pairPage()
	f.succeed(testDeviceUser, 1)

	perm := h.permissionAt(b, pairPath(stepForm(t, page)))

	_, afterOpen, ok := strings.Cut(perm.Body, "<script>")
	script, _, closed := strings.Cut(afterOpen, "</script>")

	if !ok || !closed || script != permissionScript {
		t.Fatalf("permission page script = %q, want permissionScript", script)
	}

	csp := perm.Header.Get("Content-Security-Policy")
	sum := sha256.Sum256([]byte(script))

	if want := "script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; !strings.Contains(csp, want) {
		t.Errorf("permission page CSP %q lacks %q", csp, want)
	}

	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("permission page CSP %q allows unsafe script", csp)
	}

	for _, want := range []string{`data-busy>`, `data-busy-label=`, `data-busy-note hidden`} {
		if !strings.Contains(perm.Body, want) {
			t.Errorf("permission page lacks %q", want)
		}
	}
}

// TestPermissionScript_LocksTheFormWithoutLosingTheChoice pins what keeps the
// loader safe: a second submit is refused, the radios are never disabled (a
// disabled radio drops out of the form data, so the choice would be lost), and
// the page restored from the back-forward cache is reset.
func TestPermissionScript_LocksTheFormWithoutLosingTheChoice(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"if (busy) { event.preventDefault(); return; }", "event.persisted", "button.disabled = on"} {
		if !strings.Contains(permissionScript, want) {
			t.Errorf("permissionScript lacks %q", want)
		}
	}

	if strings.Contains(permissionScript, "radio") || strings.Contains(permissionScript, "fieldset") {
		t.Error("permissionScript touches the choices: a disabled radio is not submitted")
	}

	if strings.Contains(permissionScript, "`") {
		t.Error("permissionScript holds a backtick: it sits in a Go raw string")
	}
}
