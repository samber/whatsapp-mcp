package tools

import (
	"context"
	"errors"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	toolConnectionStatus = "connection_status"
	toolUnlink           = "unlink"

	// Messages of connection_status: each tells the assistant what to do next.
	msgStatusLinked      = "WhatsApp is linked. The chat tools can be used."
	msgStatusConnecting  = "The server is connecting to WhatsApp. Retry in a few seconds."
	msgStatusNeedsPair   = "WhatsApp is not linked. Ask the user to open the connector page of this server and pair WhatsApp."
	msgStatusBanned      = "WhatsApp has temporarily restricted this account. Do not retry for a while; the user can check the WhatsApp app."
	msgUnknownStatusText = "unrecognized connection status"

	// Messages of unlink, by what happened on WhatsApp's side.
	msgUnlinkLoggedOut = "Unlinked. The server logged this device out of WhatsApp and deleted its data for this user. The user must connect again to use this server."
	msgUnlinkAlready   = "Unlinked. The phone had already removed this device. The server deleted its data for this user, who must connect again to use this server."
	msgUnlinkNoLogout  = "The server deleted its data for this user, but could not log the device out of WhatsApp (no connection, or no answer in time). " +
		"The phone may still list the device: ask the user to remove it under Linked devices in WhatsApp. The user must connect again to use this server."
)

// accountTools registers connection_status and unlink, which work on the
// user's link and run without opening a WhatsApp session.
func accountTools(s *Server) {
	Register(s, Spec{
		Name:  toolConnectionStatus,
		Title: "Check the WhatsApp connection",
		Description: "Reports whether this server's link to the user's WhatsApp works: linked, connecting, needs_pairing or temporarily_banned, with what to do next. " +
			"Use it when another tool says WhatsApp is not linked, or before telling the user to reconnect. " +
			"writes_enabled says whether send_messages, schedule_messages, revoke_messages and edit_messages may act from this account. " +
			"It does not connect to WhatsApp and costs no request budget.",
		Access:    Read,
		NoSession: true,
		Free:      true,
		Unscoped:  true,
	}, connectionStatusHandler(s))

	Register(s, Spec{
		Name:  toolUnlink,
		Title: "Unlink WhatsApp",
		Description: "Disconnects the user's WhatsApp from this server: logs the linked device out of WhatsApp, then deletes the session, the user's data (including the chat ids and last-message ids kept for read_chat) and the user's sign-in with this server, and clears the messages held in memory. " +
			"It acts at once and cannot be undone: the user must connect again to use any tool. Ask the user to confirm before calling it. " +
			"If WhatsApp could not be reached, the data is still deleted and the result says the phone may still list the device under Linked devices.",
		Access:    Destroy,
		NoSession: true,
		Unscoped:  true,
		// A spent budget must never block deleting one's own data.
		Free: true,
		// Never queued behind a send batch of the user: the session ends at
		// once, so the batch stops at its next item.
		NoWriteLock: true,
	}, unlinkHandler(s))
}

type connectionStatusIn struct{}

type connectionStatusOut struct {
	Status  string `json:"status" jsonschema:"linked, connecting, needs_pairing or temporarily_banned."`
	Message string `json:"message" jsonschema:"What the status means and what to do next."`
	// WritesEnabled is false when this server disables sending for the caller.
	WritesEnabled bool `json:"writes_enabled" jsonschema:"True when send_messages, schedule_messages, revoke_messages and edit_messages may act from this account; false when sending is disabled for it on this server."`
}

// connectionMessage is the advice for status, or "" for a status it does not
// know.
func connectionMessage(status wa.Status) string {
	switch status {
	case wa.StatusLinked:
		return msgStatusLinked
	case wa.StatusConnecting:
		return msgStatusConnecting
	case wa.StatusNeedsPairing:
		return msgStatusNeedsPair
	case wa.StatusTemporarilyBanned:
		return msgStatusBanned
	}

	return ""
}

func connectionStatusHandler(s *Server) func(context.Context, wa.Session, connectionStatusIn) (connectionStatusOut, error) {
	return func(ctx context.Context, _ wa.Session, _ connectionStatusIn) (connectionStatusOut, error) {
		userID, err := callerID(ctx)
		if err != nil {
			return connectionStatusOut{}, err
		}

		status, err := s.deps.Accounts.Status(ctx, userID)
		if err != nil {
			return connectionStatusOut{}, err
		}

		msg := connectionMessage(status)
		if msg == "" {
			return connectionStatusOut{}, errors.New(msgUnknownStatusText)
		}

		writes, err := s.deps.writesEnabled(ctx, userID)
		if err != nil {
			return connectionStatusOut{}, internalError(err)
		}

		return connectionStatusOut{Status: string(status), Message: msg, WritesEnabled: writes}, nil
	}
}

type unlinkIn struct{}

type unlinkOut struct {
	Unlinked        bool   `json:"unlinked" jsonschema:"True: the user's data on this server is deleted."`
	DeviceLoggedOut bool   `json:"device_logged_out" jsonschema:"True when this call logged the device out of WhatsApp."`
	AlreadyUnlinked bool   `json:"already_unlinked" jsonschema:"True when the phone had already removed the device."`
	Message         string `json:"message"`
}

func unlinkHandler(s *Server) func(context.Context, wa.Session, unlinkIn) (unlinkOut, error) {
	return func(ctx context.Context, _ wa.Session, _ unlinkIn) (unlinkOut, error) {
		userID, err := callerID(ctx)
		if err != nil {
			return unlinkOut{}, err
		}

		res, err := s.deps.Accounts.Unlink(ctx, userID)
		if err != nil {
			return unlinkOut{}, err
		}

		out := unlinkOut{Unlinked: true, DeviceLoggedOut: res.DeviceLoggedOut, AlreadyUnlinked: res.AlreadyUnlinked}

		switch {
		case res.DeviceLoggedOut:
			out.Message = msgUnlinkLoggedOut
		case res.AlreadyUnlinked:
			out.Message = msgUnlinkAlready
		default:
			out.Message = msgUnlinkNoLogout
		}

		return out, nil
	}
}
