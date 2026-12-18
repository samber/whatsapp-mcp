package tools

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// uriAllChats is the resource of every chat: it is updated when a message
	// from someone else arrives in any chat.
	uriAllChats = "whatsapp://chats"
	// uriChatPrefix starts the resource of one chat; the chat id follows,
	// percent-encoded.
	uriChatPrefix = uriAllChats + "/"
	// uriChatTemplate is uriChatPrefix as the URI template clients list.
	uriChatTemplate = uriChatPrefix + "{chat}"
	// mimeJSON types the signal resources' text.
	mimeJSON = "application/json"

	// metaKeyChat names, in the _meta of an update of uriAllChats, the chat
	// that got the message, so a client listening to every chat reads that chat
	// only. Reverse-DNS prefix: the unprefixed and modelcontextprotocol.io
	// prefixes belong to the protocol.
	metaKeyChat = "whatsapp-mcp.samber.dev/chat"

	// methodResourcesSubscribe is the legacy subscription method. It is refused:
	// a stateless server has no session to hold it, so only subscriptions/listen
	// is served.
	methodResourcesSubscribe = "resources/subscribe"

	// maxSubscriptionsPerUser bounds the open subscriptions of a user, all their
	// MCP clients together. One covers every chat, so 50 serves a client that
	// follows a few dozen chats while a runaway client cannot grow the registry
	// without limit.
	maxSubscriptionsPerUser = 50
	// defaultNotifyDelay is how long updates of one chat are gathered before one
	// notification goes out: a burst of messages (a busy group, the offline
	// queue at reconnect) then costs each listener one notification per chat,
	// and the client reads the chat once.
	defaultNotifyDelay = time.Second
	// notifyTimeout bounds one notification write, so a listener that stopped
	// reading cannot stall the others.
	notifyTimeout = 5 * time.Second

	// redactedValue replaces a resource URI in the SDK's logs: it holds a chat id.
	redactedValue = "[redacted]"
	// logKeyURI is the attribute key under which the SDK logs a resource URI.
	logKeyURI = "uri"

	// Text of the signal resources, and refusals of a subscription. Refusals
	// never quote the URI: it holds a chat id.
	msgSignalResource      = `{"note":"This resource only signals that a message arrived. It holds no message text: call read_chat with the chat id to read it."}`
	msgInvalidSubscription = "unknown resource: subscribe to whatsapp://chats for every chat, or to whatsapp://chats/{chat} for one chat, with the chat id from list_chats exactly as it is returned and percent-encoded (\"@\" is \"%40\")."
	msgTooManySubscribed   = "too many subscriptions open for this account: end one before subscribing to another, or use whatsapp://chats to follow every chat with one."
	msgLegacySubscribe     = "resources/subscribe is not served: open a subscriptions/listen stream and name the resource in notifications.resourceSubscriptions."
)

// Watcher opens the subscriptions of a user and reports incoming messages;
// *wa.Manager implements it.
type Watcher interface {
	// Watch keeps the user's session connected until the returned Watch closes.
	Watch(ctx context.Context, userID string) (wa.Watch, error)
	// OnActivity sets the function called for each incoming message of a user
	// who has a Watch.
	OnActivity(fn wa.ActivityFunc)
}

// chatURI is the resource URI of one chat. "@" is written %40 so the URI
// matches uriChatTemplate, whose expansion does not allow it.
func chatURI(chat string) string {
	return uriChatPrefix + strings.ReplaceAll(url.PathEscape(chat), "@", "%40")
}

// chatServers are the JID servers a chat id can have: a person, a group, a
// hidden-id person, a newsletter. Any other server is not a chat.
var chatServers = map[string]bool{
	types.DefaultUserServer: true,
	types.GroupServer:       true,
	types.HiddenUserServer:  true,
	types.NewsletterServer:  true,
}

// parseSubscriptionURI reads the chat of a subscription URI: "" for every chat.
// It accepts only the canonical form of a WhatsApp chat id (what chatURI
// writes), the one notifications use.
func parseSubscriptionURI(uri string) (chat string, ok bool) {
	if uri == uriAllChats {
		return "", true
	}

	escaped, found := strings.CutPrefix(uri, uriChatPrefix)
	if !found || escaped == "" {
		return "", false
	}

	chat, err := url.PathUnescape(escaped)
	if err != nil {
		return "", false
	}

	jid, err := types.ParseJID(chat)
	if err != nil || jid.User == "" || jid.Device != 0 || !chatServers[jid.Server] || jid.String() != chat || chatURI(chat) != uri {
		return "", false
	}

	return chat, true
}

// subscription is one resource a client listens to: one URI of one
// subscriptions/listen stream.
type subscription struct {
	sess *mcp.ServerSession
	uri  string
	// chat is the chat followed, "" for every chat.
	chat  string
	watch wa.Watch
}

// subscriptions is the registry of open subscriptions by user. The user comes
// from the bearer token, so a notification only reaches the listeners of the
// user whose message it is.
type subscriptions struct {
	mu     sync.Mutex
	byUser map[string][]*subscription
	// slots counts per user the subscriptions open plus those being opened, so
	// the cap holds while sessions connect.
	slots map[string]int
}

func newSubscriptions() *subscriptions {
	return &subscriptions{byUser: make(map[string][]*subscription), slots: make(map[string]int)}
}

// reserve takes one of the user's slots; false at the cap.
func (r *subscriptions) reserve(userID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.slots[userID] >= maxSubscriptionsPerUser {
		return false
	}

	r.slots[userID]++

	return true
}

// unreserve gives back a slot taken by reserve whose subscription never opened.
func (r *subscriptions) unreserve(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.dropSlotLocked(userID)
}

func (r *subscriptions) dropSlotLocked(userID string) {
	if r.slots[userID]--; r.slots[userID] <= 0 {
		delete(r.slots, userID)
	}
}

// add registers a subscription whose slot was reserved.
func (r *subscriptions) add(userID string, sub *subscription) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.byUser[userID] = append(r.byUser[userID], sub)
}

// remove unregisters sub and frees its slot; false when it was not registered
// (already ended).
func (r *subscriptions) remove(userID string, sub *subscription) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	subs := r.byUser[userID]

	i := slices.Index(subs, sub)
	if i < 0 {
		return false
	}

	if subs = slices.Delete(subs, i, i+1); len(subs) == 0 {
		delete(r.byUser, userID)
	} else {
		r.byUser[userID] = subs
	}

	r.dropSlotLocked(userID)

	return true
}

// find returns the user's first subscription of session sess to uri, nil when
// none.
func (r *subscriptions) find(userID string, sess *mcp.ServerSession, uri string) *subscription {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, sub := range r.byUser[userID] {
		if sub.sess == sess && sub.uri == uri {
			return sub
		}
	}

	return nil
}

// listeners returns the user's subscriptions a message of chat concerns.
func (r *subscriptions) listeners(userID, chat string) []*subscription {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []*subscription

	for _, sub := range r.byUser[userID] {
		if sub.chat == "" || sub.chat == chat {
			out = append(out, sub)
		}
	}

	return out
}

// end ends one subscription: unregistered, its Watch closed. Safe to call more
// than once and from concurrent paths (unsubscribe, end of the stream).
func (s *Server) endSubscription(userID string, sub *subscription) {
	s.subs.remove(userID, sub)
	sub.watch.Close()
}

// rpcError is err as the JSON-RPC error of a refused subscription: the message
// is one the assistant may see (built by this package, never quoting an id).
func rpcError(err error) error {
	te, ok := errors.AsType[*toolError](mapError(err))
	if !ok {
		return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: msgInternal}
	}

	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: te.msg}
}

func invalidSubscription(msg string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: msg}
}

// subscribeKind is the metric label of a subscription: every chat or one.
func subscribeKind(chat string) string {
	if chat == "" {
		return obs.SubscriptionKindAll
	}

	return obs.SubscriptionKindChat
}

// subscribe opens one URI of a subscriptions/listen stream: it checks the URI
// and the caller's read permission, charges one read call, and opens a Watch
// that keeps the user's session connected until the stream ends.
func (s *Server) subscribe(ctx context.Context, req *mcp.SubscribeRequest) error {
	userID, err := callerID(ctx)
	if err != nil {
		return s.refuseSubscription(ctx, "", obs.SubscriptionKindOther, err)
	}

	chat, ok := parseSubscriptionURI(req.Params.URI)
	if !ok {
		s.deps.Metrics.Subscribed(obs.SubscriptionKindOther, obs.SubscriptionRefused)

		return s.refuseSubscription(ctx, userID, obs.SubscriptionKindOther, nil)
	}

	kind := subscribeKind(chat)

	if err := s.openSubscription(ctx, req, userID, chat); err != nil {
		s.deps.Metrics.Subscribed(kind, obs.SubscriptionRefused)

		return err
	}

	s.deps.Metrics.Subscribed(kind, obs.SubscriptionOK)

	return nil
}

// refuseSubscription logs a subscription the client was refused and returns the
// JSON-RPC error it gets. The line holds the user, the subscription kind and the
// error class (nil err: the URI was not a subscribable one); never the URI,
// which holds a chat id, nor the text of an error.
func (s *Server) refuseSubscription(ctx context.Context, userID, kind string, err error) error {
	attrs := []slog.Attr{slog.String("user_id", userID), slog.String("kind", kind)}
	level := slog.LevelInfo

	if err == nil {
		s.deps.logger().LogAttrs(ctx, level, msgSubscribeRefusedLog, attrs...)

		return invalidSubscription(msgInvalidSubscription)
	}

	if te, ok := errors.AsType[*toolError](mapError(err)); ok {
		attrs = append(attrs, slog.String(keyErrorClass, te.logClass()))
		level = te.level()
	}

	s.deps.logger().LogAttrs(ctx, level, msgSubscribeRefusedLog, attrs...)

	return rpcError(err)
}

// openSubscription is subscribe once the URI is known good.
func (s *Server) openSubscription(ctx context.Context, req *mcp.SubscribeRequest, userID, chat string) error {
	// The scope and the rate limits are those of a read tool: opening a
	// subscription connects the account.
	kind := subscribeKind(chat)

	if err := admit(ctx, s.deps, userID, Spec{Access: Read}); err != nil {
		return s.refuseSubscription(ctx, userID, kind, err)
	}

	if !s.subs.reserve(userID) {
		s.deps.logger().LogAttrs(ctx, slog.LevelInfo, msgSubscribeRefusedLog,
			slog.String("user_id", userID), slog.String("kind", kind), slog.String(keyErrorClass, errorClassTooManySubscriptions))

		return invalidSubscription(msgTooManySubscribed)
	}

	w, err := s.deps.Watches.Watch(ctx, userID)
	if err != nil {
		s.subs.unreserve(userID)

		return s.refuseSubscription(ctx, userID, kind, err)
	}

	sub := &subscription{sess: req.Session, uri: req.Params.URI, chat: chat, watch: w}
	s.subs.add(userID, sub)

	// The stream ending ends the subscription, whether or not the SDK reports it
	// through unsubscribe.
	context.AfterFunc(ctx, func() { s.endSubscription(userID, sub) })

	// The Watch ending (session death, unlink, replacement, shutdown) ends the
	// stream, so the client reopens it and learns the state of the link.
	if end, ok := ctx.Value(listenEndKey{}).(*listenEnd); ok {
		go func() {
			select {
			case <-w.Done():
				end.cancel()
			case <-ctx.Done():
			}
		}()
	}

	return nil
}

// unsubscribe ends the caller's subscription to a URI. Unknown ones are not an
// error: the stream may have ended it already.
func (s *Server) unsubscribe(ctx context.Context, req *mcp.UnsubscribeRequest) error {
	userID, err := callerID(ctx)
	if err != nil {
		return rpcError(err)
	}

	if sub := s.subs.find(userID, req.Session, req.Params.URI); sub != nil {
		s.endSubscription(userID, sub)
	}

	return nil
}

// refuseLegacySubscribe answers resources/subscribe with method not found: a
// stateless server cannot hold that subscription, which would keep a session
// connected for a client that is gone.
func refuseLegacySubscribe(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == methodResourcesSubscribe {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: msgLegacySubscribe}
		}

		return next(ctx, method, req)
	}
}

// notifier gathers the updates of one chat of one user for delay, then fires
// once.
type notifier struct {
	delay time.Duration
	// after runs f once, after d; time.AfterFunc outside tests.
	after func(d time.Duration, f func())
	fire  func(userID, chat string)

	mu      sync.Mutex
	pending map[notifyKey]struct{}
}

type notifyKey struct{ userID, chat string }

// add schedules an update of the chat; false when one is already scheduled, so
// this message rides on it.
func (n *notifier) add(userID, chat string) bool {
	k := notifyKey{userID, chat}

	n.mu.Lock()

	if _, scheduled := n.pending[k]; scheduled {
		n.mu.Unlock()

		return false
	}

	n.pending[k] = struct{}{}
	n.mu.Unlock()

	n.after(n.delay, func() {
		n.mu.Lock()
		delete(n.pending, k)
		n.mu.Unlock()

		n.fire(userID, chat)
	})

	return true
}

// onActivity is the wa.ActivityFunc: it runs on the session's event goroutine,
// so it only schedules.
func (s *Server) onActivity(userID, chat string) {
	if !s.notify.add(userID, chat) {
		s.deps.Metrics.SubscriptionNotified(obs.NotificationCoalesced)
	}
}

// notifyListeners sends an update of chat to each listener of the user, one
// notification per subscription.
func (s *Server) notifyListeners(userID, chat string) {
	for _, sub := range s.subs.listeners(userID, chat) {
		params := &mcp.ResourceUpdatedNotificationParams{URI: sub.uri}
		if sub.chat == "" {
			params.Meta = mcp.Meta{metaKeyChat: chat}
		}

		ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
		err := sub.sess.NotifyResourceUpdated(ctx, params)

		cancel()

		if err != nil {
			s.deps.Metrics.SubscriptionNotified(obs.NotificationFailed)
			s.deps.logger().Warn("subscription notification failed", slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))

			continue
		}

		s.deps.Metrics.SubscriptionNotified(obs.NotificationSent)
	}
}

// listenEndKey keys, in a subscriptions/listen context, the listenEnd of the
// stream.
type listenEndKey struct{}

// listenEnd ends a subscriptions/listen stream: its context is canceled and
// go-sdk answers the stream with its graceful end result.
type listenEnd struct{ cancel context.CancelFunc }

// endListenStream returns a middleware that puts a listenEnd in the context of
// every subscriptions/listen call and ends the call once draining closes. Other
// methods pass through untouched.
func endListenStream(draining <-chan struct{}) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodSubscriptionsListen {
				return next(ctx, method, req)
			}

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			ctx = context.WithValue(ctx, listenEndKey{}, &listenEnd{cancel: cancel})

			if draining != nil {
				go func() {
					select {
					case <-draining:
						cancel()
					case <-ctx.Done():
					}
				}()
			}

			return next(ctx, method, req)
		}
	}
}

// signalResource answers a read of a signal resource: a note, never message
// text, so a read needs no session.
func signalResource(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if _, ok := parseSubscriptionURI(req.Params.URI); !ok {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}

	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: mimeJSON, Text: msgSignalResource}}}, nil
}

// registerResources adds the signal resources: every chat, and one chat.
func (s *Server) registerResources() {
	s.mcp.AddResource(&mcp.Resource{
		URI:      uriAllChats,
		Name:     "all_chats",
		Title:    "New messages in any chat",
		MIMEType: mimeJSON,
		Description: "Subscribe to be notified when a message from someone else arrives in any chat of the user. " +
			"The notification's _meta[\"" + metaKeyChat + "\"] is the id of that chat: call read_chat with it. " +
			"The resource holds no message text. Subscription keeps the user's WhatsApp connected.",
	}, signalResource)

	s.mcp.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: uriChatTemplate,
		Name:        "chat",
		Title:       "New messages in one chat",
		MIMEType:    mimeJSON,
		Description: "Subscribe to be notified when a message from someone else arrives in one chat. " +
			"{chat} is a chat id from list_chats, percent-encoded (\"@\" is \"%40\"). Then call read_chat. " +
			"The resource holds no message text. Subscription keeps the user's WhatsApp connected.",
	}, signalResource)
}

// subscriptionCapability is the resources capability served when subscriptions
// work: subscribe, no list-changed (the list is fixed).
func subscriptionCapability() *mcp.ResourceCapabilities {
	return &mcp.ResourceCapabilities{Subscribe: true}
}

// redactingHandler hides the resource URI of every record it passes on: the URI
// holds a chat id, which logs never carry.
type redactingHandler struct{ slog.Handler }

func redactURI(a slog.Attr) slog.Attr {
	if a.Key == logKeyURI {
		return slog.String(logKeyURI, redactedValue)
	}

	return a
}

func (h redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)

	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactURI(a))

		return true
	})

	return h.Handler.Handle(ctx, out)
}

func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = redactURI(a)
	}

	return redactingHandler{h.Handler.WithAttrs(redacted)}
}

func (h redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{h.Handler.WithGroup(name)}
}

// sdkLogger is l for go-sdk: its subscription logs name the resource URI.
func sdkLogger(l *slog.Logger) *slog.Logger { return slog.New(redactingHandler{l.Handler()}) }
