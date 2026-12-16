package tools

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

func TestConnectionStatus_EachState(t *testing.T) {
	t.Parallel()

	states := []wa.Status{wa.StatusLinked, wa.StatusConnecting, wa.StatusNeedsPairing, wa.StatusTemporarilyBanned}
	seen := map[string]wa.Status{}

	for _, state := range states {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()

			h := onlyChatTools(t)
			h.accounts.status = state

			var out connectionStatusOut

			h.ok(toolConnectionStatus, map[string]any{}, &out)

			if out.Status != string(state) || out.Message == "" {
				t.Errorf("output = %+v, want status %q and a message", out, state)
			}

			if got := h.accounts.statusFor; !slices.Equal(got, []string{testUserID}) {
				t.Errorf("Status asked for %v, want the calling user only", got)
			}
		})
	}

	// Each state tells the assistant something different to do.
	for _, state := range states {
		msg := connectionMessage(state)
		if other, dup := seen[msg]; dup {
			t.Errorf("states %q and %q share the message %q", other, state, msg)
		}

		seen[msg] = state
	}

	if !strings.Contains(connectionMessage(wa.StatusNeedsPairing), "connector page") {
		t.Errorf("needs_pairing message = %q, want it to point the user to the connector page", connectionMessage(wa.StatusNeedsPairing))
	}
}

func TestConnectionStatus_WorksWithoutASessionAndCostsNothing(t *testing.T) {
	t.Parallel()

	// One read token, and every session request fails: the tool must open no
	// session and take no token, or the second call would fail.
	h := onlyChatTools(t, withLimiterReads(1))
	h.sessions.setErr(wa.ErrNeedsPairing)
	h.accounts.status = wa.StatusNeedsPairing

	for range 3 {
		var out connectionStatusOut

		h.ok(toolConnectionStatus, map[string]any{}, &out)

		if out.Status != string(wa.StatusNeedsPairing) {
			t.Fatalf("status = %q, want needs_pairing", out.Status)
		}
	}

	if got := h.sessions.sess.callNames(); len(got) != 0 {
		t.Errorf("session methods called: %v", got)
	}
}

func TestConnectionStatus_StoreErrorIsInternal(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.accounts.statusErr = errors.New("sqlite: locked")
	h.fail(toolConnectionStatus, map[string]any{}, msgInternal)
}

func TestConnectionStatus_UnknownStateIsInternal(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.accounts.status = "mystery"
	h.fail(toolConnectionStatus, map[string]any{}, msgInternal)
}

func TestConnectionStatus_NoArguments(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)

	if res := h.call(toolConnectionStatus, map[string]any{"verbose": true}); !res.IsError {
		t.Error("an undeclared argument was accepted")
	}
}
