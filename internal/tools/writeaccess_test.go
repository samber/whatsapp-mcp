package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// allowedNumber is on the test allowlist; allowedJID is its paired account.
	allowedNumber = "+33612345678"
	allowedJID    = "33612345678@s.whatsapp.net"
	// otherJID is a paired account not on the allowlist.
	otherJID = "4915112345678@s.whatsapp.net"
	// userAllowed and userOther are the app user ids of the two accounts.
	userAllowed = "user-allowed"
	userOther   = "user-other"
)

// withTestUser puts userID where mcpauth.UserID reads it, by running go-sdk's
// own bearer check on a request carrying the user's test token (the SDK has
// no exported setter).
func withTestUser(ctx context.Context, userID string) context.Context {
	token := userTokenPrefix + userID
	if userID == testUserID {
		token = testToken
	}

	seen := make(chan context.Context, 1)

	check := auth.RequireBearerToken(fakeVerifier, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen <- r.Context()
	}))

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	check.ServeHTTP(httptest.NewRecorder(), req)

	select {
	case got := <-seen:
		return got
	default:
		panic("test: bearer check refused the test token")
	}
}

// testCallContext is the context of a call made by testUserID.
func testCallContext() context.Context { return withTestUser(context.Background(), testUserID) }

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()

	var names []string

	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}

		names = append(names, tool.Name)
	}

	return names
}

func TestToolsList_ShowsSendWhenNotReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if names := toolNames(t, h.session); !slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want send_messages", names)
	}
}

func TestToolsList_HidesSendWhenReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: allowedJID}))

	names := toolNames(t, h.session)
	if slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want no send_messages", names)
	}

	// Positive control: the other tools are listed.
	if !slices.Contains(names, toolReadChat) || !slices.Contains(names, toolUnlink) {
		t.Fatalf("tools = %v, want the read tools and unlink", names)
	}
}

func TestSendMessages_RefusedWhenReadOnly(t *testing.T) {
	t.Parallel()

	s := newServer(Deps{ReadOnly: true, clock: newFakeClock()}, nil)
	sess := &fakeSession{userID: testUserID}

	_, err := sendMessagesHandler(s)(testCallContext(), sess, sendMessagesIn{Items: []sendItemIn{{To: sendTo, Text: "x"}}})
	if err == nil || mapError(err).Error() != msgWritesDisabled {
		t.Fatalf("err = %v, want %q", err, msgWritesDisabled)
	}

	if len(sess.sent()) != 0 || len(sess.callNames()) != 0 {
		t.Fatalf("session calls = %v, want none", sess.callNames())
	}
}

// TestSendMessages_ReadOnlyNotAllowlisted_Refused checks a refused call from a
// cached tool list over the wire: the tool is registered for the allowlist,
// and the refusal comes before any WhatsApp session is opened.
func TestSendMessages_ReadOnlyNotAllowlisted_Refused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber), withOnlyTools(toolSendMessages))
	h.sessions.setErr(errors.New("session opened"))

	h.fail(toolSendMessages, map[string]any{keyItems: []any{item(sendTo, "x", "")}}, msgWritesDisabled)

	if len(h.sessions.sess.sent()) != 0 {
		t.Fatal("a message was sent")
	}
}

func TestSendMessages_ReadOnlyAllowlisted_Works(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: allowedJID}, allowedNumber),
		withOnlyTools(toolSendMessages), withClock(newFakeClock()))

	out := h.send(item(sendTo, "x", ""))
	if out.Results[0].Status != statusSent || len(h.sessions.sess.sent()) != 1 {
		t.Fatalf("result = %+v, want sent", out.Results)
	}
}

func TestSendMessages_ReadOnlyUnknownAccountRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{}, allowedNumber), withOnlyTools(toolSendMessages))

	h.fail(toolSendMessages, map[string]any{keyItems: []any{item(sendTo, "x", "")}}, msgWritesDisabled)
}

func TestUnlink_StillAvailableWhenReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: otherJID}))

	if names := toolNames(t, h.session); !slices.Contains(names, toolUnlink) {
		t.Fatalf("tools = %v, want unlink", names)
	}

	var out unlinkOut

	h.ok(toolUnlink, map[string]any{}, &out)

	if !out.Unlinked {
		t.Fatalf("unlink = %+v", out)
	}
}

func TestInstructions_SayReadOnly(t *testing.T) {
	t.Parallel()

	plain := instructionsFor(Deps{})
	if plain != serverInstructions || strings.Contains(plain, "disabled") {
		t.Fatalf("instructions when not read-only = %q, want the base text unchanged", plain)
	}

	ro := instructionsFor(Deps{ReadOnly: true})
	if !strings.HasPrefix(ro, serverInstructions) || !strings.Contains(ro, instructionsReadOnly) {
		t.Fatalf("read-only instructions = %q", ro)
	}

	withList := instructionsFor(Deps{ReadOnly: true, ReadOnlyAllowlist: mustAllowlist(allowedNumber)})
	if !strings.Contains(withList, instructionsMaybeReadOnly) || !strings.Contains(withList, "writes_enabled") ||
		!strings.Contains(withList, toolConnectionStatus) || strings.Contains(withList, allowedNumber) {
		t.Fatalf("allowlist instructions = %q", withList)
	}

	// Advertised at initialize.
	h := newHarness(t, withReadOnly(fakeAccountJIDs{}))
	if got := h.connect(protocolVersion20251125).InitializeResult().Instructions; got != ro {
		t.Fatalf("advertised instructions = %q, want the read-only text", got)
	}
}

// TestAllowlist_MatchesPairedJIDNotInput checks the allowlist is matched on
// the account JID the store holds for the caller, never on a typed value: a
// recipient equal to an allowlisted number grants nothing.
func TestAllowlist_MatchesPairedJIDNotInput(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber), withOnlyTools(toolSendMessages))

	for _, to := range []string{allowedNumber, allowedJID} {
		h.fail(toolSendMessages, map[string]any{keyItems: []any{item(to, allowedNumber, "33612345678")}}, msgWritesDisabled)
	}

	s := newServer(Deps{ReadOnly: true, ReadOnlyAllowlist: mustAllowlist(allowedNumber), AccountJIDs: fakeAccountJIDs{testUserID: otherJID}}, nil)

	for _, user := range []string{allowedNumber, allowedJID, "33612345678"} {
		// A user id that looks like an allowlisted number is still only an id.
		ok, err := s.deps.writesEnabled(context.Background(), user)
		if err != nil || ok {
			t.Errorf("writesEnabled(%q) = %v, %v; want false", user, ok, err)
		}
	}
}

func TestAllowlist_DeviceSuffixStripped(t *testing.T) {
	t.Parallel()

	allow := mustAllowlist(allowedNumber)

	match := []string{
		allowedJID,
		"33612345678:12@s.whatsapp.net",
		"33612345678.0:12@s.whatsapp.net",
	}

	for _, jid := range match {
		if !allow.matchesAccount(jid) {
			t.Errorf("%q does not match %s", jid, allowedNumber)
		}
	}

	nearMisses := []string{
		"",
		"33612345678@lid",             // a privacy id, even with the same digits
		"33612345678@g.us",            // a group
		"336123456789@s.whatsapp.net", // one more digit
		"3361234567@s.whatsapp.net",   // one digit fewer
		"033612345678@s.whatsapp.net",
		"+33612345678@s.whatsapp.net",
		"33612345678",
		"+33612345678",
		"33612345678@s.whatsapp.net.evil",
		"33612345679@s.whatsapp.net",
		"4915112345678@s.whatsapp.net",
	}

	for _, jid := range nearMisses {
		if allow.matchesAccount(jid) {
			t.Errorf("%q matches %s, want no match", jid, allowedNumber)
		}
	}
}

func TestAllowlist_NeverPrintsNumbers(t *testing.T) {
	t.Parallel()

	allow := mustAllowlist(allowedNumber, "+4915112345678")

	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(format, allow); strings.Contains(got, "612345678") || strings.Contains(got, "15112345678") {
			t.Errorf("Sprintf(%q) = %q, leaks a number", format, got)
		}
	}

	if got := fmt.Sprintf("%v", Deps{ReadOnlyAllowlist: allow}); strings.Contains(got, "612345678") {
		t.Errorf("Deps prints a number: %q", got)
	}

	if got := allow.LogValue().String(); strings.Contains(got, "612345678") || !strings.Contains(got, "2") {
		t.Errorf("LogValue = %q, want only the count", got)
	}
}

func TestToolsList_ReadOnlyAllowlisted_ShowsSend(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: allowedJID}, allowedNumber))

	if names := toolNames(t, h.session); !slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want send_messages for an allowlisted account", names)
	}
}

func TestToolsList_ReadOnlyNotAllowlisted_HidesSend(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber))

	names := toolNames(t, h.session)
	if slices.Contains(names, toolSendMessages) || !slices.Contains(names, toolReadChat) {
		t.Fatalf("tools = %v, want every tool but send_messages", names)
	}
}

// TestToolsList_PerUserListIsPrivate checks that a per-user tool list is
// never marked shareable between users by a cache.
func TestToolsList_PerUserListIsPrivate(t *testing.T) {
	t.Parallel()

	for _, opt := range []harnessOption{
		withReadOnly(fakeAccountJIDs{testUserID: allowedJID}, allowedNumber),
		withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber),
	} {
		h := newHarness(t, opt)

		res, err := h.session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}

		if res.CacheScope != cacheScopePrivate {
			t.Errorf("cache scope = %q, want %q", res.CacheScope, cacheScopePrivate)
		}
	}
}

// TestToolsList_LookupFailureHidesSend checks the list fails closed when the
// caller's account cannot be read.
func TestToolsList_LookupFailureHidesSend(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withReadOnly(fakeAccountJIDs{}, allowedNumber))

	if names := toolNames(t, h.session); slices.Contains(names, toolSendMessages) {
		t.Fatalf("tools = %v, want send_messages hidden", names)
	}
}

func TestToolsList_TwoUsersTwoViews(t *testing.T) {
	t.Parallel()

	accounts := fakeAccountJIDs{testUserID: otherJID, userAllowed: allowedJID, userOther: otherJID}
	h := newHarness(t, withReadOnly(accounts, allowedNumber))

	sessions := map[string]*mcp.ClientSession{userAllowed: h.connectAs(userAllowed), userOther: h.connectAs(userOther)}

	const rounds = 10

	var wg sync.WaitGroup

	for user, cs := range sessions {
		want := user == userAllowed

		for range rounds {
			wg.Go(func() {
				var names []string

				for tool, err := range cs.Tools(context.Background(), nil) {
					if err != nil {
						t.Errorf("%s: Tools: %v", user, err)
						return
					}

					names = append(names, tool.Name)
				}

				if got := slices.Contains(names, toolSendMessages); got != want {
					t.Errorf("%s sees send_messages = %v, want %v", user, got, want)
				}
			})
		}
	}

	wg.Wait()
}

func TestConnectionStatus_WritesEnabledFlag(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		opts []harnessOption
		want bool
	}{
		{"not read-only", nil, true},
		{"read-only allowlisted", []harnessOption{withReadOnly(fakeAccountJIDs{testUserID: allowedJID}, allowedNumber)}, true},
		{"read-only device suffix", []harnessOption{withReadOnly(fakeAccountJIDs{testUserID: "33612345678:3@s.whatsapp.net"}, allowedNumber)}, true},
		{"read-only not allowlisted", []harnessOption{withReadOnly(fakeAccountJIDs{testUserID: otherJID}, allowedNumber)}, false},
		{"read-only lid", []harnessOption{withReadOnly(fakeAccountJIDs{testUserID: "33612345678@lid"}, allowedNumber)}, false},
		{"read-only empty allowlist", []harnessOption{withReadOnly(fakeAccountJIDs{testUserID: allowedJID})}, false},
		{"read-only unknown account", []harnessOption{withReadOnly(fakeAccountJIDs{}, allowedNumber)}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, append(tc.opts, withOnlyTools(toolConnectionStatus))...)

			var out connectionStatusOut

			h.ok(toolConnectionStatus, map[string]any{}, &out)

			if out.WritesEnabled != tc.want {
				t.Fatalf("writes_enabled = %v, want %v", out.WritesEnabled, tc.want)
			}
		})
	}
}

// TestConnectionStatus_AccountLookupErrorIsInternal checks a failed account
// read is an error, not a silent false.
func TestConnectionStatus_AccountLookupErrorIsInternal(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolConnectionStatus), func(c *harnessConfig) {
		c.deps.ReadOnly = true
		c.deps.ReadOnlyAllowlist = mustAllowlist(allowedNumber)
		c.deps.AccountJIDs = failingAccounts{}
	})

	h.fail(toolConnectionStatus, map[string]any{}, msgInternal)
}

type failingAccounts struct{}

func (failingAccounts) AccountJID(context.Context, string) (string, error) {
	return "", fmt.Errorf("disk: %w", errNoAccountDisk)
}

var errNoAccountDisk = errors.New("io error")

// TestWritesEnabled_NotFoundIsFalse checks a user row deleted meanwhile
// (unlink, session death) reads as writes disabled, not as an error.
func TestWritesEnabled_NotFoundIsFalse(t *testing.T) {
	t.Parallel()

	d := Deps{ReadOnly: true, ReadOnlyAllowlist: mustAllowlist(allowedNumber), AccountJIDs: notFoundAccounts{}}

	ok, err := d.writesEnabled(context.Background(), testUserID)
	if ok || err != nil {
		t.Fatalf("writesEnabled = %v, %v; want false, nil", ok, err)
	}
}

type notFoundAccounts struct{}

func (notFoundAccounts) AccountJID(context.Context, string) (string, error) {
	return "", store.ErrNotFound
}

func TestRegistryHas7ToolsReadOnly(t *testing.T) {
	t.Parallel()

	d := offlineDeps()
	d.ReadOnly = true

	specs := NewServer(d).Specs()
	if len(specs) != readOnlyToolCount || slices.ContainsFunc(specs, func(s Spec) bool { return slices.Contains(writeTools, s.Name) }) {
		t.Fatalf("read-only catalog = %d tools, want %d without the write tools", len(specs), readOnlyToolCount)
	}
}

func TestRegistryReadOnlyAllowlist(t *testing.T) {
	t.Parallel()

	accounts := fakeAccountJIDs{testUserID: otherJID, userAllowed: allowedJID}
	h := newHarness(t, withReadOnly(accounts, allowedNumber))

	if n := len(toolNames(t, h.connectAs(userAllowed))); n != registeredToolCount+1 { // + the harness's echo tool
		t.Errorf("allowlisted user sees %d tools, want %d", n, registeredToolCount+1)
	}

	// Not allowlisted: every tool but the write ones, plus the echo tool.
	if n, want := len(toolNames(t, h.session)), readOnlyToolCount+1; n != want {
		t.Errorf("other user sees %d tools, want %d", n, want)
	}
}

// mustAllowlist builds an allowlist of valid test numbers.
func mustAllowlist(numbers ...string) Allowlist {
	a, err := NewAllowlist(numbers)
	if err != nil {
		panic(err)
	}

	return a
}
