package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

// whatsmeowModule names whatsmeow's lines in the logs.
const whatsmeowModule = "whatsmeow"

// client is the narrow seam over *whatsmeow.Client the Manager uses; the
// watest fake implements it. It carries no read-state or presence method
// (MarkRead, SendPresence, SendChatPresence, SubscribePresence, SetPassive,
// SetForceActiveDeliveryReceipts, SendAppState): code behind the seam cannot
// mark a message read or show the user online. Events reach the handler
// already translated (events.go).
type client interface {
	// Connect opens the connection; ctx bounds the dial and also lives as
	// long as the connection's background loops.
	Connect(ctx context.Context) error
	Disconnect()
	Logout(ctx context.Context) error
	SendText(ctx context.Context, to types.JID, text string) (id string, at time.Time, err error)
	// RequestHistory asks the phone for count messages before anchor, in
	// anchor's chat; the answer arrives later as a history event.
	RequestHistory(ctx context.Context, anchor *types.MessageInfo, count int) error
	// RequestRecentChats asks the phone for its count most recent chats with
	// their last message (request type 15). Unverified: whether the phone
	// answers a companion, and in which form.
	RequestRecentChats(ctx context.Context, count int) error
	Contacts(ctx context.Context) (map[types.JID]types.ContactInfo, error)
	// Contact reads one row of the session store's contacts; Found is false
	// when it has none.
	Contact(ctx context.Context, jid types.JID) (types.ContactInfo, error)
	JoinedGroups(ctx context.Context) ([]*types.GroupInfo, error)
	AddEventHandler(h func(any)) uint32
}

// OpenContainer returns the whatsmeow device container of st, wrapped so every
// device it loads or saves seals its secret columns with kr. It is the only
// way the app reaches whatsmeow's store (TestOnlyWrappedWhatsmeowContainer). It
// also installs libsignal's logger before any device is created.
func OpenContainer(st *store.Store, kr *crypto.Keyring, log *slog.Logger) (*securestore.Container, error) {
	setupSignalLogger(log)

	inner, err := st.WhatsmeowContainer(newWALogger(log, whatsmeowModule).Sub("store"))
	if err != nil {
		return nil, err
	}

	return securestore.WrapContainer(inner, kr), nil
}

// NewClient builds the whatsmeow client of dev, the one constructor the app
// uses (Manager and pairing). It makes dev's stores and container seal with kr
// first, and leaves EnableDecryptedEventBuffer and UseRetryMessageStore off:
// both write message text to disk.
func NewClient(dev *wastore.Device, kr *crypto.Keyring, log *slog.Logger) (*whatsmeow.Client, error) {
	setupSignalLogger(log)

	if err := securestore.Apply(dev, kr); err != nil {
		return nil, fmt.Errorf("wa: wrap device store: %w", err)
	}

	cli := whatsmeow.NewClient(dev, newWALogger(log, whatsmeowModule).Sub("client"))
	cli.EnableDecryptedEventBuffer = false
	cli.UseRetryMessageStore = false
	// WhatsApp deletes a queued message once it is acknowledged. By default
	// whatsmeow acknowledges before the event handlers run, so a message the
	// session had not yet buffered (a crash, a shutdown) would be gone for good.
	// Acknowledging after the handlers return keeps it queued until it is held.
	cli.SynchronousAck = true

	return cli, nil
}

// whatsmeowClient adapts *whatsmeow.Client to the client seam.
type whatsmeowClient struct{ cli *whatsmeow.Client }

var _ client = whatsmeowClient{}

func (w whatsmeowClient) Connect(ctx context.Context) error { return w.cli.ConnectContext(ctx) }
func (w whatsmeowClient) Disconnect()                       { w.cli.Disconnect() }
func (w whatsmeowClient) Logout(ctx context.Context) error  { return w.cli.Logout(ctx) }

func (w whatsmeowClient) SendText(ctx context.Context, to types.JID, text string) (string, time.Time, error) {
	// SendMessage sends the message node only: whatsmeow sets no presence and
	// sends no receipt on this path.
	resp, err := w.cli.SendMessage(ctx, to, &waE2E.Message{Conversation: new(text)})
	if errors.Is(err, whatsmeow.ErrMessageTimedOut) {
		// The node left, but the server's acknowledgement did not arrive.
		return "", time.Time{}, ErrSendUnconfirmed
	}

	if err != nil {
		return "", time.Time{}, err
	}

	return resp.ID, resp.Timestamp, nil
}

func (w whatsmeowClient) RequestHistory(ctx context.Context, anchor *types.MessageInfo, count int) error {
	_, err := w.cli.SendPeerMessage(ctx, w.cli.BuildHistorySyncRequest(anchor, count))
	return err
}

// recentMessagesPerChat is the messages per chat of the recent-chats request:
// one, the shape of the phone's own pairing-time chat list (INITIAL_BOOTSTRAP).
const recentMessagesPerChat = 1

func (w whatsmeowClient) RequestRecentChats(ctx context.Context, count int) error {
	msg := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
		PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
			PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_RECENT_CONVERSATIONS_ON_DEMAND_REQUEST.Enum(),
			RecentConversationsOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_RecentConversationsOnDemandRequest{
				ConversationCount:       new(uint32(count)), //nolint:gosec // G115: count is at most MaxChatsLimit
				MessagesPerConversation: new(uint32(recentMessagesPerChat)),
			},
		},
	}}

	_, err := w.cli.SendPeerMessage(ctx, msg)

	return err
}

func (w whatsmeowClient) Contacts(ctx context.Context) (map[types.JID]types.ContactInfo, error) {
	return w.cli.Store.Contacts.GetAllContacts(ctx)
}

func (w whatsmeowClient) Contact(ctx context.Context, jid types.JID) (types.ContactInfo, error) {
	return w.cli.Store.Contacts.GetContact(ctx, jid)
}

func (w whatsmeowClient) JoinedGroups(ctx context.Context) ([]*types.GroupInfo, error) {
	return w.cli.GetJoinedGroups(ctx)
}

func (w whatsmeowClient) AddEventHandler(h func(any)) uint32 {
	return w.cli.AddEventHandler(func(evt any) {
		for _, e := range translate(evt) {
			h(e)
		}
	})
}

// whatsmeowClients returns the Manager's default client factory.
func whatsmeowClients(kr *crypto.Keyring, log *slog.Logger) func(*wastore.Device) (client, error) {
	return func(dev *wastore.Device) (client, error) {
		cli, err := NewClient(dev, kr, log)
		if err != nil {
			return nil, err
		}

		return whatsmeowClient{cli: cli}, nil
	}
}
