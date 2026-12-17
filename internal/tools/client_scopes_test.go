package tools

import (
	"context"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	clientReadWrite = "client-read-write"
	clientReadOnly  = "client-read-only"
	clientUnknown   = "client-without-choice"
)

// fakeClientScopes maps client ids to what the user allowed them; the user is
// the one account of the test. A client with no entry has no saved choice.
type fakeClientScopes map[string][]string

func (f fakeClientScopes) Scopes(_ context.Context, _, clientID string) ([]string, error) {
	return f[clientID], nil
}

// callTool runs a tool on session cs and returns its result.
func callTool(t *testing.T, cs *mcp.ClientSession, name string) *mcp.CallToolResult {
	t.Helper()

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}

	return res
}

// TestScopes_FollowTheCallingClient: one user, one phone, three OAuth
// clients. Each call is judged by the choice saved for the client whose token
// carried it, so a read-only client never sends while the read-and-write
// client of the same user does.
func TestScopes_FollowTheCallingClient(t *testing.T) {
	t.Parallel()

	h := newHarness(t,
		withScopes(fakeClientScopes{clientReadWrite: scopesReadWrite, clientReadOnly: scopesRead}),
		withOnlyTools(toolListChats, toolSendMessages), withClock(newFakeClock()))
	withChats(h)

	sessions := map[string]*mcp.ClientSession{
		clientReadWrite: h.connectAsClient(clientReadWrite),
		clientReadOnly:  h.connectAsClient(clientReadOnly),
		clientUnknown:   h.connectAsClient(clientUnknown),
	}

	wantSends := map[string]bool{clientReadWrite: true, clientReadOnly: false, clientUnknown: false}
	wantReads := map[string]bool{clientReadWrite: true, clientReadOnly: true, clientUnknown: false}

	for client, cs := range sessions {
		if got := slices.Contains(toolNames(t, cs), toolSendMessages); got != wantSends[client] {
			t.Errorf("%s sees send_messages = %v, want %v", client, got, wantSends[client])
		}

		res := callTool(t, cs, toolListChats)
		if got := !res.IsError; got != wantReads[client] {
			t.Errorf("%s list_chats allowed = %v, want %v (%q)", client, got, wantReads[client], resultText(res))
		}
	}

	// A client with no saved choice is told it has no scope at all.
	if got, want := resultText(callTool(t, sessions[clientUnknown], toolListChats)), msgNoScope; got != want {
		t.Errorf("client without a choice: error = %q, want %q", got, want)
	}
}
