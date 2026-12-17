package wa

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// Fixed values of the upstream request metric: what a request to WhatsApp did
// (op) and how it ended (result). They are the only values a metric label
// carries for these requests, never an id.
const (
	OpConnect     = "connect"
	OpSend        = "send"
	OpRevoke      = "revoke"
	OpEdit        = "edit"
	OpHistory     = "history"
	OpRecentChats = "recent_chats"
	OpGroups      = "groups"
	OpLogout      = "logout"

	ResultOK    = "ok"
	ResultError = "error"
)

// meteredClient reports every request its client makes to WhatsApp through
// report. Reads of the local session store (Contacts, Contact) are not
// requests to WhatsApp and stay unreported.
type meteredClient struct {
	client
	report func(op, result string)
}

// meter returns c reporting through report; c itself when report is nil.
func meter(c client, report func(op, result string)) client {
	if report == nil {
		return c
	}

	return meteredClient{client: c, report: report}
}

// meterClients wraps build so every client it returns reports through report;
// build itself when report is nil.
func meterClients(build func(*wastore.Device) (client, error), report func(op, result string)) func(*wastore.Device) (client, error) {
	if report == nil {
		return build
	}

	return func(d *wastore.Device) (client, error) {
		c, err := build(d)
		if err != nil {
			return nil, err
		}

		return meter(c, report), nil
	}
}

func (m meteredClient) done(op string, err error) {
	if err != nil {
		m.report(op, ResultError)

		return
	}

	m.report(op, ResultOK)
}

func (m meteredClient) Connect(ctx context.Context) error {
	err := m.client.Connect(ctx)
	m.done(OpConnect, err)

	return err
}

func (m meteredClient) Logout(ctx context.Context) error {
	err := m.client.Logout(ctx)
	m.done(OpLogout, err)

	return err
}

func (m meteredClient) SendText(ctx context.Context, to types.JID, text string, ci *waE2E.ContextInfo) (string, time.Time, error) {
	id, at, err := m.client.SendText(ctx, to, text, ci)
	m.done(OpSend, err)

	return id, at, err
}

func (m meteredClient) Revoke(ctx context.Context, chat types.JID, id string) (string, time.Time, error) {
	rid, at, err := m.client.Revoke(ctx, chat, id)
	m.done(OpRevoke, err)

	return rid, at, err
}

func (m meteredClient) Edit(ctx context.Context, chat types.JID, id, text string) (string, time.Time, error) {
	eid, at, err := m.client.Edit(ctx, chat, id, text)
	m.done(OpEdit, err)

	return eid, at, err
}

func (m meteredClient) RequestHistory(ctx context.Context, anchor *types.MessageInfo, count int) error {
	err := m.client.RequestHistory(ctx, anchor, count)
	m.done(OpHistory, err)

	return err
}

func (m meteredClient) RequestRecentChats(ctx context.Context, count int) error {
	err := m.client.RequestRecentChats(ctx, count)
	m.done(OpRecentChats, err)

	return err
}

func (m meteredClient) JoinedGroups(ctx context.Context) ([]*types.GroupInfo, error) {
	groups, err := m.client.JoinedGroups(ctx)
	m.done(OpGroups, err)

	return groups, err
}

// GroupInfo is reported as a groups request: it is one group request to
// WhatsApp, and the metric's op values stay fixed.
func (m meteredClient) GroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
	info, err := m.client.GroupInfo(ctx, jid)
	m.done(OpGroups, err)

	return info, err
}
