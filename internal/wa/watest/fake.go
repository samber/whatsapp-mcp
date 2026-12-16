// Package watest holds a fake WhatsApp client for the session manager's tests.
// It records every call by method name and lets a test deliver events to the
// registered handlers. It does not import package wa, so wa's own tests can
// use it.
package watest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Method names recorded by Calls.
const (
	CallConnect            = "Connect"
	CallDisconnect         = "Disconnect"
	CallLogout             = "Logout"
	CallSendText           = "SendText"
	CallRequestHistory     = "RequestHistory"
	CallRequestRecentChats = "RequestRecentChats"
	CallContacts           = "Contacts"
	CallContact            = "Contact"
	CallJoinedGroups       = "JoinedGroups"
	CallAddEventHandler    = "AddEventHandler"
)

// ErrNotConfigured is returned by SendText when the test set no answer.
var ErrNotConfigured = errors.New("watest: no answer configured")

// SentText is one recorded SendText call.
type SentText struct {
	To   types.JID
	Text string
}

// HistoryRequest is one recorded history request.
type HistoryRequest struct {
	Anchor types.MessageInfo
	Count  int
}

// Client is a fake WhatsApp client. Its zero value is ready to use; set the
// exported fields before handing it to the code under test.
type Client struct {
	// ConnectErr, LogoutErr, ContactsErr, GroupsErr and RequestErr are returned
	// by the matching methods (RequestErr by both phone requests).
	ConnectErr, LogoutErr, ContactsErr, GroupsErr, RequestErr error
	// ConnectDelay makes Connect block that long, so concurrent callers overlap.
	ConnectDelay time.Duration
	// BlockConnect makes Connect block until its context ends, like a dial
	// into a network that drops every packet.
	BlockConnect bool
	// ContactsMap and Groups are what Contacts and JoinedGroups return.
	ContactsMap map[types.JID]types.ContactInfo
	Groups      []*types.GroupInfo
	// OnHistory and OnRecent run after a phone request is recorded, outside the
	// fake's lock: a test answers the request from there by calling Emit.
	OnHistory func(HistoryRequest)
	OnRecent  func(count int)
	// OnConnect runs after a successful Connect: a test emits the Connected
	// event from there.
	OnConnect func()
	// OnLogout runs inside Logout, before it returns: a test checks there what
	// was already done when the device was logged out.
	OnLogout func()
	// SendID and SendAt are what a successful SendText returns. A non-nil
	// SendErr is returned instead; with neither set, SendText returns
	// ErrNotConfigured.
	SendID  string
	SendAt  time.Time
	SendErr error
	// OnSend runs after a SendText call is recorded, outside the fake's lock.
	OnSend func(ctx context.Context, to types.JID, text string)

	mu       sync.Mutex
	calls    []string
	handlers []func(any)
	history  []HistoryRequest
	sent     []SentText
}

func (c *Client) record(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls = append(c.calls, name)
}

// Calls returns the recorded method names, in call order.
func (c *Client) Calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.calls...)
}

// Count returns how many times the method name was called.
func (c *Client) Count(name string) int {
	n := 0

	for _, call := range c.Calls() {
		if call == name {
			n++
		}
	}

	return n
}

// HistoryRequests returns the recorded history requests.
func (c *Client) HistoryRequests() []HistoryRequest {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]HistoryRequest(nil), c.history...)
}

// Emit delivers evt to every registered handler, synchronously.
func (c *Client) Emit(evt any) {
	c.mu.Lock()
	hs := slices.Clone(c.handlers)
	c.mu.Unlock()

	for _, h := range hs {
		h(evt)
	}
}

// Connect records the call, waits ConnectDelay (or until ctx ends with
// BlockConnect) and returns ConnectErr.
func (c *Client) Connect(ctx context.Context) error {
	c.record(CallConnect)

	if c.BlockConnect {
		<-ctx.Done()
		return ctx.Err()
	}

	if c.ConnectDelay > 0 {
		time.Sleep(c.ConnectDelay)
	}

	if c.ConnectErr != nil {
		return c.ConnectErr
	}

	if c.OnConnect != nil {
		c.OnConnect()
	}

	return nil
}

// Disconnect records the call.
func (c *Client) Disconnect() { c.record(CallDisconnect) }

// Logout records the call and returns LogoutErr.
func (c *Client) Logout(context.Context) error {
	c.record(CallLogout)

	if c.OnLogout != nil {
		c.OnLogout()
	}

	return c.LogoutErr
}

// SendText records the call and the text, runs OnSend, then answers SendID
// and SendAt, or SendErr. The fake sends nothing.
func (c *Client) SendText(ctx context.Context, to types.JID, text string) (string, time.Time, error) {
	c.mu.Lock()
	c.calls = append(c.calls, CallSendText)
	c.sent = append(c.sent, SentText{To: to, Text: text})
	id, at, err := c.SendID, c.SendAt, c.SendErr
	onSend := c.OnSend
	c.mu.Unlock()

	if onSend != nil {
		onSend(ctx, to, text)
	}

	switch {
	case err != nil:
		return "", time.Time{}, err
	case id == "":
		return "", time.Time{}, ErrNotConfigured
	}

	return id, at, nil
}

// Sent returns the recorded SendText calls, in call order.
func (c *Client) Sent() []SentText {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]SentText(nil), c.sent...)
}

// RequestHistory records the request, then runs OnHistory.
func (c *Client) RequestHistory(_ context.Context, anchor *types.MessageInfo, count int) error {
	req := HistoryRequest{Anchor: *anchor, Count: count}

	c.mu.Lock()
	c.calls = append(c.calls, CallRequestHistory)
	c.history = append(c.history, req)
	c.mu.Unlock()

	if c.RequestErr != nil {
		return c.RequestErr
	}

	if c.OnHistory != nil {
		c.OnHistory(req)
	}

	return nil
}

// RequestRecentChats records the request, then runs OnRecent.
func (c *Client) RequestRecentChats(_ context.Context, count int) error {
	c.record(CallRequestRecentChats)

	if c.RequestErr != nil {
		return c.RequestErr
	}

	if c.OnRecent != nil {
		c.OnRecent(count)
	}

	return nil
}

// Contacts returns ContactsMap and ContactsErr.
func (c *Client) Contacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	c.record(CallContacts)
	return c.ContactsMap, c.ContactsErr
}

// Contact returns the ContactsMap row of jid (Found set) and ContactsErr; a
// JID with no row is the zero ContactInfo, as whatsmeow answers.
func (c *Client) Contact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	c.record(CallContact)

	if c.ContactsErr != nil {
		return types.ContactInfo{}, c.ContactsErr
	}

	ci, ok := c.ContactsMap[jid]
	ci.Found = ok

	return ci, nil
}

// JoinedGroups returns Groups and GroupsErr.
func (c *Client) JoinedGroups(context.Context) ([]*types.GroupInfo, error) {
	c.record(CallJoinedGroups)
	return c.Groups, c.GroupsErr
}

// AddEventHandler registers h for Emit.
func (c *Client) AddEventHandler(h func(any)) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls = append(c.calls, CallAddEventHandler)
	c.handlers = append(c.handlers, h)

	return uint32(len(c.handlers)) //nolint:gosec // G115: a handful of handlers, never near the uint32 limit
}
