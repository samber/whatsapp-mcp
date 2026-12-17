package wa

import (
	"errors"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

const (
	// recipientMinDigits and recipientMaxDigits bound the digits of a phone
	// number with its country code: E.164 allows at most 15, and the shortest
	// numbers in use have 7.
	recipientMinDigits = 7
	recipientMaxDigits = 15
	// e164Plus starts a phone number with its country code.
	e164Plus = "+"
	// intlPrefix is the international call prefix people type instead of "+".
	intlPrefix = "00"
	// recipientSeparators are the characters people type inside a phone number.
	recipientSeparators = " -.()"
	// groupIDSeparator joins the two parts of an older group id
	// ("<creator>-<time>@g.us").
	groupIDSeparator = '-'
)

// ErrInvalidRecipient means a recipient is neither a chat id nor a phone
// number with its country code. Its text never quotes the input.
var ErrInvalidRecipient = errors.New("wa: invalid recipient")

// Recipient is a parsed send target: a chat id as given, or a phone number
// turned into a person's chat id. It is not yet known to be a chat the user
// has (Session.ResolveRecipient checks that).
type Recipient struct {
	JID types.JID
}

// ParseRecipient reads a chat id ("<digits>@s.whatsapp.net", "<digits>@lid",
// "<id>@g.us") or a phone number with its country code, written "+..." or
// "00...", separators allowed. National numbers and bare digits are refused:
// the country code cannot be guessed.
func ParseRecipient(raw string) (Recipient, error) {
	s := strings.TrimSpace(raw)

	if strings.Contains(s, "@") {
		return parseRecipientJID(s)
	}

	var rest string

	switch {
	case strings.HasPrefix(s, e164Plus):
		rest = s[len(e164Plus):]
	case strings.HasPrefix(s, intlPrefix):
		rest = s[len(intlPrefix):]
	default:
		return Recipient{}, ErrInvalidRecipient
	}

	digits := strings.Map(func(r rune) rune {
		if strings.ContainsRune(recipientSeparators, r) {
			return -1
		}

		return r
	}, rest)

	if len(digits) < recipientMinDigits || len(digits) > recipientMaxDigits || !allDigits(digits) || digits[0] == '0' {
		return Recipient{}, ErrInvalidRecipient
	}

	return Recipient{JID: types.NewJID(digits, types.DefaultUserServer)}, nil
}

// parseRecipientJID accepts a person, privacy id or group chat id with no
// device part: a device JID addresses one phone, not a chat.
func parseRecipientJID(s string) (Recipient, error) {
	user, server, ok := strings.Cut(s, "@")
	if !ok || user == "" || strings.Contains(server, "@") {
		return Recipient{}, ErrInvalidRecipient
	}

	switch server {
	case types.DefaultUserServer, types.HiddenUserServer:
		if !allDigits(user) {
			return Recipient{}, ErrInvalidRecipient
		}
	case types.GroupServer:
		sep := string(groupIDSeparator)
		if !allDigits(strings.ReplaceAll(user, sep, "")) || strings.HasPrefix(user, sep) || strings.HasSuffix(user, sep) {
			return Recipient{}, ErrInvalidRecipient
		}
	default:
		return Recipient{}, ErrInvalidRecipient
	}

	return Recipient{JID: types.NewJID(user, server)}, nil
}

// ErrInvalidUser means a mention id is not a person's id. Its text never
// quotes the input.
var ErrInvalidUser = errors.New("wa: invalid user id")

// deviceSeparator splits a person's id from its device part in
// "<user>:<device>@<server>".
const deviceSeparator = ":"

// ParseUserJID reads a person's id, "<digits>@s.whatsapp.net" or
// "<digits>@lid". A device part ("<digits>:<device>@s.whatsapp.net", as
// read_chat's sender_id can carry) is dropped: a mention names the person, not
// one phone. A phone number, a group id or anything else is ErrInvalidUser.
func ParseUserJID(raw string) (types.JID, error) {
	s := strings.TrimSpace(raw)

	user, server, ok := strings.Cut(s, "@")
	if !ok {
		return types.JID{}, ErrInvalidUser
	}

	if base, device, hasDevice := strings.Cut(user, deviceSeparator); hasDevice {
		if !allDigits(device) {
			return types.JID{}, ErrInvalidUser
		}

		s = base + "@" + server
	}

	r, err := parseRecipientJID(s)
	if err != nil || r.JID.Server == types.GroupServer {
		return types.JID{}, ErrInvalidUser
	}

	return r.JID, nil
}

// allDigits reports whether s is non-empty and only ASCII digits.
func allDigits(s string) bool {
	if s == "" {
		return false
	}

	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}
