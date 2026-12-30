package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// msgWritesDisabled answers send_messages, revoke_messages and edit_messages
	// for an account that may not write (spec "Read-only mode"): verbatim, it
	// names no tool, no account and no list.
	msgWritesDisabled = "Sending, editing and deleting messages is disabled on this server for now."
	// msgNoScope answers any scoped tool of a user who allowed nothing: the
	// choice page after pairing was never completed.
	msgNoScope = "The user has not allowed this server to do anything yet. Ask the user to open the connector page of this server and pair WhatsApp again, then choose what to allow."
	// msgReadNotAllowed and msgWriteNotAllowed answer a tool whose scope the
	// user did not grant at pairing.
	msgReadNotAllowed  = "The user did not allow reading WhatsApp. Ask the user to pair WhatsApp again and choose Read only or Read and write."
	msgWriteNotAllowed = "The user did not allow sending messages. Tell the user: to allow it, pair WhatsApp again and choose Read and write."
	// methodToolsList is the JSON-RPC method listing the tools.
	methodToolsList = "tools/list"
	// cacheScopePrivate marks a tools/list answer as valid for the requesting
	// user only: with an allowlist the list differs per account.
	cacheScopePrivate = "private"
	// allowlistPlus starts an allowlist entry, which is E.164 with its "+".
	allowlistPlus = "+"
	// redactedAllowlist is how an Allowlist prints: its count only.
	redactedAllowlistPrefix = "allowlist[redacted, "
	redactedAllowlistSuffix = " numbers]"
)

// ScopeReader reads what a user allowed an MCP client at pairing;
// *store.Store implements it. A client with no saved choice reads as no
// scope. ErrNotFound (store) means the user is gone.
type ScopeReader interface {
	Scopes(ctx context.Context, userID, clientID string) ([]string, error)
}

// AccountJIDs reads the WhatsApp account JID a user paired; *store.Store
// implements it. ErrNotFound (store) means the user is gone.
type AccountJIDs interface {
	AccountJID(ctx context.Context, userID string) (string, error)
}

// Allowlist holds the E.164 numbers whose accounts keep sending in read-only
// mode. Phone numbers are personal data: it prints, formats and logs as its
// count only.
type Allowlist struct {
	numbers map[string]struct{}
}

// errInvalidAllowlist refuses a malformed entry; the error names its position
// only, never the value, which may be a phone number.
var errInvalidAllowlist = errors.New("tools: invalid allowlist entry")

// e164 matches an E.164 number with its plus: a first digit 1-9, 7 to 15
// digits in all (the same rule as config's READ_ONLY_ALLOWLIST).
var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// NewAllowlist builds the set from numbers, each E.164 with its "+". It
// validates every entry itself, so the set only ever holds numbers a paired
// account can match, whoever builds it.
func NewAllowlist(numbers []string) (Allowlist, error) {
	if len(numbers) == 0 {
		return Allowlist{}, nil
	}

	set := make(map[string]struct{}, len(numbers))

	for i, n := range numbers {
		if !e164.MatchString(n) {
			return Allowlist{}, fmt.Errorf("%w: entry %d is not an E.164 number such as +15551234567", errInvalidAllowlist, i+1)
		}

		set[n] = struct{}{}
	}

	return Allowlist{numbers: set}, nil
}

// Len is the number of entries.
func (a Allowlist) Len() int { return len(a.numbers) }

// String implements fmt.Stringer with the count only.
func (a Allowlist) String() string {
	return redactedAllowlistPrefix + strconv.Itoa(a.Len()) + redactedAllowlistSuffix
}

// GoString implements fmt.GoStringer with the count only.
func (a Allowlist) GoString() string { return a.String() }

// LogValue implements slog.LogValuer with the count only.
func (a Allowlist) LogValue() slog.Value { return slog.IntValue(a.Len()) }

// matchesAccount reports whether the paired account JID belongs to an
// allowlisted number: a phone-number JID (never a privacy id or a group),
// device and agent parts stripped, whose user part with "+" is in the set.
// The set holds only E.164 numbers (config validates them), so a user part
// with anything but digits never matches.
func (a Allowlist) matchesAccount(accountJID string) bool {
	if a.Len() == 0 || accountJID == "" {
		return false
	}

	jid, err := types.ParseJID(accountJID)
	if err != nil || jid.Server != types.DefaultUserServer {
		return false
	}

	_, ok := a.numbers[allowlistPlus+jid.ToNonAD().User]

	return ok
}

// Allows reports whether the account JID belongs to an allowlisted number
// (see matchesAccount).
func (a Allowlist) Allows(accountJID string) bool { return a.matchesAccount(accountJID) }

// writeTools are the tools that send an outbound message: they are registered,
// listed and refused together, by the same rule.
var writeTools = []string{toolSendMessages, toolRevokeMessages, toolEditMessages, toolScheduleMessages, toolListScheduled, toolCancelScheduled}

// sendRegistered reports whether the write tools are registered at all: always
// outside read-only mode, and in read-only mode only for an allowlist, whose
// accounts may call them.
func (d Deps) sendRegistered() bool { return !d.ReadOnly || d.ReadOnlyAllowlist.Len() > 0 }

// filtersToolsPerUser reports whether tools/list differs per account.
func (d Deps) filtersToolsPerUser() bool {
	return d.ReadOnly && d.ReadOnlyAllowlist.Len() > 0 || d.Scopes != nil && d.sendRegistered()
}

// callerClient is the OAuth client the call's bearer token was issued to,
// empty without one: a client the store knows no choice for, so no scope.
func callerClient(ctx context.Context) string {
	id, _ := mcpauth.ClientID(ctx)

	return id
}

// scopeGate refuses a call whose scope the user did not grant its client at pairing:
// "write" for a tool that writes, "read" for the others, nothing for an
// Unscoped tool. Without a ScopeReader (nullable) no scope is enforced.
func (d Deps) scopeGate(ctx context.Context, userID string, spec Spec) error {
	if d.Scopes == nil || spec.Unscoped {
		return nil
	}

	need, denied := store.ScopeRead, msgReadNotAllowed
	if spec.Access.writes() {
		need, denied = store.ScopeWrite, msgWriteNotAllowed
	}

	granted, err := d.Scopes.Scopes(ctx, userID, callerClient(ctx))
	if errors.Is(err, store.ErrNotFound) {
		return &toolError{msg: msgNeedsPairing, class: errorClassNeedsPairing}
	}

	if err != nil {
		return internalError(err)
	}

	switch {
	case len(granted) == 0:
		return notAllowed(msgNoScope)
	case !slices.Contains(granted, need):
		return notAllowed(denied)
	}

	return nil
}

// writesEnabled reports whether userID may send now: outside read-only mode
// everyone may; in read-only mode only an account whose paired number is on
// the allowlist. It is decided at every call from the startup set, with no
// cache. A user row that is gone reads as false.
func (d Deps) writesEnabled(ctx context.Context, userID string) (bool, error) {
	return d.writesEnabledFor(ctx, userID, callerClient(ctx))
}

// writesEnabledFor is writesEnabled for the OAuth client clientID, which need
// not be the caller's: the scheduled-message sender asks it for the client that
// scheduled the message, long after that client's call ended.
func (d Deps) writesEnabledFor(ctx context.Context, userID, clientID string) (bool, error) {
	if d.Scopes != nil {
		granted, err := d.Scopes.Scopes(ctx, userID, clientID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}

		if err != nil {
			return false, err
		}

		if !slices.Contains(granted, store.ScopeWrite) {
			return false, nil
		}
	}

	if !d.ReadOnly {
		return true, nil
	}

	if d.ReadOnlyAllowlist.Len() == 0 || d.AccountJIDs == nil || userID == "" {
		return false, nil
	}

	jid, err := d.AccountJIDs.AccountJID(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return d.ReadOnlyAllowlist.matchesAccount(jid), nil
}

// writeGate refuses a send of an account that may not send, before any
// session opens.
func (d Deps) writeGate(ctx context.Context, userID string) error {
	ok, err := d.writesEnabled(ctx, userID)
	if err != nil {
		return internalError(err)
	}

	if !ok {
		return notAllowed(msgWritesDisabled)
	}

	return nil
}

// filterToolsList returns a middleware hiding the write tools from the
// tools/list answer of an account that may not send, and marking every answer
// private, since it differs per account. A failed account read hides the
// tools: the handler refuses the call anyway.
func (d Deps) filterToolsList() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if method != methodToolsList || err != nil {
				return res, err
			}

			list, ok := res.(*mcp.ListToolsResult)
			if !ok {
				return res, nil
			}

			list.CacheScope = cacheScopePrivate

			userID, _ := mcpauth.UserID(ctx)

			allowed, aerr := d.writesEnabled(ctx, userID)
			if aerr != nil {
				d.logger().WarnContext(ctx, "tools: write access lookup failed, write tools hidden",
					slog.String("user_id", userID), slog.String(keyErrorType, logerr.Type(aerr)))
			}

			if !allowed {
				list.Tools = slices.DeleteFunc(slices.Clone(list.Tools), func(t *mcp.Tool) bool { return slices.Contains(writeTools, t.Name) })
			}

			return list, nil
		}
	}
}
