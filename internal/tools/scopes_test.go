package tools

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

// fakeScopes maps user ids to the scopes they allowed at pairing; others are
// unknown users, as the store answers.
type fakeScopes map[string][]string

func (f fakeScopes) Scopes(_ context.Context, userID, _ string) ([]string, error) {
	scopes, ok := f[userID]
	if !ok {
		return nil, store.ErrNotFound
	}

	return scopes, nil
}

// errScopes fails every lookup, like a database that is down.
type errScopes struct{}

func (errScopes) Scopes(context.Context, string, string) ([]string, error) {
	return nil, errors.New("database down")
}

func withScopes(s ScopeReader) harnessOption {
	return func(h *harnessConfig) { h.deps.Scopes = s }
}

var (
	scopesRead      = []string{store.ScopeRead}
	scopesWrite     = []string{store.ScopeWrite}
	scopesReadWrite = []string{store.ScopeRead, store.ScopeWrite}
)

// withChats makes list_chats answer with one chat.
func withChats(h *harness) {
	h.sessions.sess.chats = func(context.Context, int) (wa.ChatList, error) {
		return wa.ChatList{Chats: []wa.ChatSummary{{JID: testChatID, Title: nameClub}}}, nil
	}
}

func sendArgs() map[string]any {
	return map[string]any{keyItems: []any{item(sendTo, "x", "")}}
}

// TestScopes_NoScopeRefusesEveryScopedTool: a user who completed no choice
// page can run nothing but the tools that are Unscoped.
func TestScopes_NoScopeRefusesEveryScopedTool(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(fakeScopes{testUserID: nil}),
		withOnlyTools(toolListChats, toolReadChat, toolListContacts, toolListGroups, toolSendMessages, toolConnectionStatus))
	h.sessions.setErr(errors.New("session opened"))

	h.fail(toolListChats, map[string]any{}, msgNoScope)
	h.fail(toolListContacts, map[string]any{}, msgNoScope)
	h.fail(toolListGroups, map[string]any{}, msgNoScope)
	h.fail(toolSendMessages, sendArgs(), msgNoScope)

	if len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a message was sent")
	}

	// Positive control: an Unscoped tool still answers.
	h.ok(toolConnectionStatus, map[string]any{}, nil)
}

func TestScopes_ReadOnlyChoiceReadsButNeverSends(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(fakeScopes{testUserID: scopesRead}),
		withOnlyTools(toolListChats, toolSendMessages))

	if names := toolNames(t, h.session); slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want no send_messages for a read-only choice", names)
	}

	withChats(h)
	h.ok(toolListChats, map[string]any{}, nil)

	// A call from a cached list is refused before any session opens.
	h.sessions.setErr(errors.New("session opened"))
	h.fail(toolSendMessages, sendArgs(), msgWriteNotAllowed)

	if len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a message was sent")
	}
}

func TestScopes_ReadAndWriteChoiceSends(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(fakeScopes{testUserID: scopesReadWrite}),
		withOnlyTools(toolListChats, toolSendMessages), withClock(newFakeClock()))

	if names := toolNames(t, h.session); !slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want send_messages", names)
	}

	withChats(h)
	h.ok(toolListChats, map[string]any{}, nil)

	if out := h.send(item(sendTo, "x", "")); out.Results[0].Status != statusSent {
		t.Fatalf("result = %+v, want sent", out.Results)
	}
}

// TestScopes_WriteWithoutReadRefusesReads: each scope stands alone.
func TestScopes_WriteWithoutReadRefusesReads(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(fakeScopes{testUserID: scopesWrite}), withOnlyTools(toolListChats))

	h.fail(toolListChats, map[string]any{}, msgReadNotAllowed)
}

func TestScopes_UnknownUserMustPairAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(fakeScopes{}), withOnlyTools(toolListChats))

	h.fail(toolListChats, map[string]any{}, msgNeedsPairing)
}

// TestScopes_LookupFailureRefusesWithInternalError: a scope read that fails
// never lets a call through.
func TestScopes_LookupFailureRefusesWithInternalError(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(errScopes{}), withOnlyTools(toolListChats, toolSendMessages))
	h.fail(toolListChats, map[string]any{}, msgInternal)

	if names := toolNames(t, h.session); slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want send_messages hidden when the scope read fails", names)
	}
}

// TestScopes_ServerReadOnlyStillWinsOverWriteScope: both layers must allow a
// send. The user's write scope does not lift the server's read-only mode.
func TestScopes_ServerReadOnlyStillWinsOverWriteScope(t *testing.T) {
	t.Parallel()

	h := newHarness(t,
		withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber),
		withScopes(fakeScopes{testUserID: scopesReadWrite}),
		withOnlyTools(toolSendMessages))
	h.sessions.setErr(errors.New("session opened"))

	h.fail(toolSendMessages, sendArgs(), msgWritesDisabled)
}

// TestScopes_AllowlistedButReadOnlyChoiceRefused: the server allows the
// account, the user did not: no send.
func TestScopes_AllowlistedButReadOnlyChoiceRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t,
		withReadOnly(fakeAccountJIDs{testUserID: allowedJID}, allowedNumber),
		withScopes(fakeScopes{testUserID: scopesRead}),
		withOnlyTools(toolSendMessages))
	h.sessions.setErr(errors.New("session opened"))

	h.fail(toolSendMessages, sendArgs(), msgWriteNotAllowed)
}

// TestScopes_EveryToolIsScopedUnlessUnscoped pins the fail-closed default: the
// only tools that skip the scope check are the account tools.
func TestScopes_EveryToolIsScopedUnlessUnscoped(t *testing.T) {
	t.Parallel()

	s := NewServer(Deps{})

	var unscoped []string

	for _, spec := range s.specs {
		if spec.Unscoped {
			unscoped = append(unscoped, spec.Name)
		}
	}

	slices.Sort(unscoped)

	if want := []string{toolConnectionStatus, toolUnlink}; !slices.Equal(unscoped, want) {
		t.Fatalf("unscoped tools = %v, want %v", unscoped, want)
	}
}
