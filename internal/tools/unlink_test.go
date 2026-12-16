package tools

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

func TestUnlink_CallsManagerOnceForTheCaller(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.accounts.unlinkRes = wa.UnlinkResult{DeviceLoggedOut: true}

	var out unlinkOut

	h.ok(toolUnlink, map[string]any{}, &out)

	if got := h.accounts.unlinked(); !slices.Equal(got, []string{testUserID}) {
		t.Errorf("Unlink called for %v, want the caller once", got)
	}

	if !out.Unlinked || !out.DeviceLoggedOut || out.AlreadyUnlinked {
		t.Errorf("output = %+v, want unlinked and logged out", out)
	}
}

func TestUnlink_ReportsEachOutcomeTruthfully(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		res                wa.UnlinkResult
		loggedOut, already bool
		mustSay            []string
		mustNotSay         []string
	}{
		"logged out": {
			res: wa.UnlinkResult{DeviceLoggedOut: true}, loggedOut: true,
			mustSay: []string{"logged this device out"}, mustNotSay: []string{"may still list"},
		},
		"already removed on the phone": {
			res: wa.UnlinkResult{AlreadyUnlinked: true}, already: true,
			mustSay: []string{"had already removed"}, mustNotSay: []string{"may still list", "logged this device out"},
		},
		"logout failed": {
			res:        wa.UnlinkResult{},
			mustSay:    []string{"could not log the device out", "may still list", "Linked devices"},
			mustNotSay: []string{"logged this device out", "had already removed"},
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := onlyChatTools(t)
			h.accounts.unlinkRes = c.res

			var out unlinkOut

			h.ok(toolUnlink, map[string]any{}, &out)

			if !out.Unlinked || out.DeviceLoggedOut != c.loggedOut || out.AlreadyUnlinked != c.already {
				t.Errorf("output = %+v, want logged out %v, already %v", out, c.loggedOut, c.already)
			}

			for _, s := range c.mustSay {
				if !strings.Contains(out.Message, s) {
					t.Errorf("message %q lacks %q", out.Message, s)
				}
			}

			for _, s := range c.mustNotSay {
				if strings.Contains(out.Message, s) {
					t.Errorf("message %q must not say %q", out.Message, s)
				}
			}
		})
	}
}

func TestUnlink_RunsWithoutASession(t *testing.T) {
	t.Parallel()

	// The account may already be unlinked on the phone, so no session can open.
	h := onlyChatTools(t)
	h.sessions.setErr(wa.ErrNeedsPairing)

	h.ok(toolUnlink, map[string]any{}, nil)

	if got := h.sessions.sess.callNames(); len(got) != 0 {
		t.Errorf("session methods called: %v", got)
	}
}

func TestUnlink_FailureIsAnErrorNotASuccess(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.accounts.unlinkErr = errors.New("sqlite: database is locked")
	h.fail(toolUnlink, map[string]any{}, msgInternal)

	rec := toolLine(t, h.logs, toolUnlink)
	if rec[keyStatus] != statusError {
		t.Errorf("status = %v, want error", rec[keyStatus])
	}

	h2 := onlyChatTools(t)
	h2.accounts.unlinkErr = wa.ErrShuttingDown
	h2.fail(toolUnlink, map[string]any{}, msgShuttingDown)
}

func TestUnlink_AnnotationsAndDescription(t *testing.T) {
	t.Parallel()

	tool := listTools(t, NewServer(offlineDeps()))[toolUnlink]
	if tool == nil {
		t.Fatalf("%s not registered", toolUnlink)
	}

	a := tool.Annotations
	if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint || a.OpenWorldHint == nil || !*a.OpenWorldHint {
		t.Errorf("annotations = %+v, want readOnly false, destructive true, openWorld true", a)
	}

	for _, want := range []string{"confirm", "deletes", "connect"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("description lacks %q:\n%s", want, tool.Description)
		}
	}

	schema, ok := tool.InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("input schema is %T", tool.InputSchema)
	}

	if props, _ := schema["properties"].(map[string]any); len(props) != 0 {
		t.Errorf("input properties = %v, want none: unlink takes no argument", props)
	}
}

// TestUnlink_WorksWithADrainedBudget: deleting one's data is never blocked by
// a spent write or global budget.
func TestUnlink_WorksWithADrainedBudget(t *testing.T) {
	t.Parallel()

	lim := limits.New(testRateBudget, 1, limits.WithGlobal(1))
	if ok, _ := lim.AllowN(testUserID, true, 1); !ok {
		t.Fatal("could not spend the write token")
	}

	if ok, _ := lim.AllowGlobalN(1); !ok {
		t.Fatal("could not spend the global token")
	}

	// Positive control: with both budgets empty, a charged call is refused.
	if ok, _ := lim.AllowN(testUserID, true, 1); ok {
		t.Fatal("the write budget is not drained")
	}

	h := onlyChatTools(t, withLimiter(lim))
	h.ok(toolUnlink, map[string]any{}, nil)

	if got := h.accounts.unlinked(); !slices.Equal(got, []string{testUserID}) {
		t.Errorf("Unlink called for %v, want the caller", got)
	}
}
