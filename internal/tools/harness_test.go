package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/limits"
	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	// successContentBlocks is the text blocks of a successful result: the
	// serialized structured output only.
	successContentBlocks = 1

	testUserID = "user-1"
	testToken  = "good-token"
	// testMetadataURL is what the 401 header must point to.
	testMetadataURL = "https://mcp.example.com/.well-known/oauth-protected-resource"
	// testRateBudget is a per-minute budget no test reaches by accident.
	testRateBudget = 1000

	// keyStatus is the structured-log and metric label key holding the call outcome.
	keyStatus = "status"

	// toolEcho is a Read tool registered by tests only; it returns its input.
	toolEcho = "get_echo"
	// metricToolCalls is the tool-call counter family, with the namespace.
	metricToolCalls = "whatsapp_mcp_tool_calls_total"
	// metricRateLimited is the rate-limit counter family, with the namespace.
	metricRateLimited = "whatsapp_mcp_rate_limited_total"
)

// echoIn is the input of toolEcho.
type echoIn struct {
	Text string `json:"text"`
}

// echoOut is the output of the test tools.
type echoOut struct {
	Text string `json:"text"`
}

// echoTools registers toolEcho.
func echoTools(s *Server) {
	Register(s, Spec{Name: toolEcho, Title: "Echo", Description: "Returns its input.", Access: Read},
		func(_ context.Context, _ wa.Session, in echoIn) (echoOut, error) {
			return echoOut(in), nil
		})
}

// readCall is one recorded ReadChat call.
type readCall struct {
	chat, before string
	limit        int
}

// fakeSession is the wa.Session of testUserID. Each method runs the function
// the test set, or answers like a phone that does not reply.
type fakeSession struct {
	userID string

	chats    func(ctx context.Context, limit int) (wa.ChatList, error)
	readChat func(ctx context.Context, chat, before string, limit int) (wa.Page, error)
	contacts func(ctx context.Context, query string, limit int) ([]wa.Contact, error)
	groups   func(ctx context.Context, limit int) ([]wa.Group, error)
	// groupMembers answers GroupMembers; nil answers like a phone that does not reply.
	groupMembers func(ctx context.Context, group string) (wa.GroupMembers, error)
	// resolve answers ResolveRecipient; nil resolves every recipient as is.
	resolve func(ctx context.Context, r wa.Recipient) (types.JID, error)
	// send answers Send; nil answers a fresh message id.
	send func(ctx context.Context, to types.JID, text string) (wa.SendResult, error)
	// revoke and edit answer Revoke and Edit; nil answers a fresh id. A call the
	// fake accepts changes held like the live session changes its buffer.
	revoke func(ctx context.Context, chat types.JID, id string) (wa.SendResult, error)
	edit   func(ctx context.Context, chat types.JID, id, text string) (wa.SendResult, error)
	// held is the buffer HeldMessage reads, keyed by heldKey.
	held map[string]wa.Message

	mu          sync.Mutex
	calls       []string
	readCalls   []readCall
	chatLimits  []int
	contactArgs []string
	groupLimits []int
	memberArgs  []string
	contactLims []int
	sends       []sentMessage
	revokes     []changeCall
	edits       []changeCall
}

// changeCall is one recorded Revoke or Edit call; text is empty for a revoke.
type changeCall struct {
	chat, id, text string
}

// sentMessage is one recorded Send call.
type sentMessage struct {
	to   string
	text string
	opts wa.SendOptions
}

// heldKey keys fakeSession.held.
func heldKey(chat, id string) string { return chat + "|" + id }

// hold puts m in the fake's buffer.
func (f *fakeSession) hold(m wa.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.held == nil {
		f.held = map[string]wa.Message{}
	}

	f.held[heldKey(m.ChatJID, m.ID)] = m
}

func (f *fakeSession) HeldMessage(chat, id string) (wa.Message, bool) {
	f.record("HeldMessage")

	f.mu.Lock()
	defer f.mu.Unlock()

	m, ok := f.held[heldKey(chat, id)]

	return m, ok
}

func (f *fakeSession) record(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, name)
}

// callNames returns the recorded method names in call order.
func (f *fakeSession) callNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.calls)
}

func (f *fakeSession) UserID() string { return f.userID }

func (f *fakeSession) Chats(ctx context.Context, limit int) (wa.ChatList, error) {
	f.record("Chats")

	f.mu.Lock()
	f.chatLimits = append(f.chatLimits, limit)
	f.mu.Unlock()

	if f.chats == nil {
		return wa.ChatList{}, wa.ErrPhoneUnavailable
	}

	return f.chats(ctx, limit)
}

func (f *fakeSession) ReadChat(ctx context.Context, chat, before string, limit int) (wa.Page, error) {
	f.record("ReadChat")

	f.mu.Lock()
	f.readCalls = append(f.readCalls, readCall{chat: chat, before: before, limit: limit})
	f.mu.Unlock()

	if f.readChat == nil {
		return wa.Page{}, wa.ErrPhoneUnavailable
	}

	return f.readChat(ctx, chat, before, limit)
}

func (f *fakeSession) Contacts(ctx context.Context, query string, limit int) ([]wa.Contact, error) {
	f.record("Contacts")

	f.mu.Lock()
	f.contactArgs = append(f.contactArgs, query)
	f.contactLims = append(f.contactLims, limit)
	f.mu.Unlock()

	if f.contacts == nil {
		return nil, wa.ErrPhoneUnavailable
	}

	return f.contacts(ctx, query, limit)
}

func (f *fakeSession) Groups(ctx context.Context, limit int) ([]wa.Group, error) {
	f.record("Groups")

	f.mu.Lock()
	f.groupLimits = append(f.groupLimits, limit)
	f.mu.Unlock()

	if f.groups == nil {
		return nil, wa.ErrPhoneUnavailable
	}

	return f.groups(ctx, limit)
}

func (f *fakeSession) GroupMembers(ctx context.Context, group string) (wa.GroupMembers, error) {
	f.record("GroupMembers")

	f.mu.Lock()
	f.memberArgs = append(f.memberArgs, group)
	f.mu.Unlock()

	if f.groupMembers == nil {
		return wa.GroupMembers{}, wa.ErrPhoneUnavailable
	}

	return f.groupMembers(ctx, group)
}

func (f *fakeSession) ResolveRecipient(ctx context.Context, r wa.Recipient) (types.JID, error) {
	f.record("ResolveRecipient")

	if f.resolve == nil {
		return r.JID, nil
	}

	return f.resolve(ctx, r)
}

func (f *fakeSession) Send(ctx context.Context, to types.JID, text string, opts wa.SendOptions) (wa.SendResult, error) {
	f.record("Send")

	f.mu.Lock()
	f.sends = append(f.sends, sentMessage{to: to.String(), text: text, opts: opts})
	n := len(f.sends)
	f.mu.Unlock()

	if f.send == nil {
		return wa.SendResult{MessageID: fmt.Sprintf("MSG%d", n)}, nil
	}

	return f.send(ctx, to, text)
}

func (f *fakeSession) Revoke(ctx context.Context, chat types.JID, id string) (wa.SendResult, error) {
	f.record("Revoke")

	f.mu.Lock()
	f.revokes = append(f.revokes, changeCall{chat: chat.String(), id: id})
	n := len(f.revokes)
	f.mu.Unlock()

	res, err := wa.SendResult{MessageID: fmt.Sprintf("REV%d", n)}, error(nil)
	if f.revoke != nil {
		res, err = f.revoke(ctx, chat, id)
	}

	if err == nil {
		f.mu.Lock()
		delete(f.held, heldKey(chat.String(), id))
		f.mu.Unlock()
	}

	return res, err
}

func (f *fakeSession) Edit(ctx context.Context, chat types.JID, id, text string) (wa.SendResult, error) {
	f.record("Edit")

	f.mu.Lock()
	f.edits = append(f.edits, changeCall{chat: chat.String(), id: id, text: text})
	n := len(f.edits)
	f.mu.Unlock()

	res, err := wa.SendResult{MessageID: fmt.Sprintf("EDT%d", n)}, error(nil)
	if f.edit != nil {
		res, err = f.edit(ctx, chat, id, text)
	}

	if err == nil {
		f.mu.Lock()

		key := heldKey(chat.String(), id)
		if m, ok := f.held[key]; ok {
			m.Text = text
			f.held[key] = m
		}

		f.mu.Unlock()
	}

	return res, err
}

// revoked returns the recorded Revoke calls.
func (f *fakeSession) revoked() []changeCall {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.revokes)
}

// edited returns the recorded Edit calls.
func (f *fakeSession) edited() []changeCall {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.edits)
}

// sent returns the recorded Send calls.
func (f *fakeSession) sent() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.sends)
}

// lastRead returns the last recorded ReadChat call; the test fails when none.
func (f *fakeSession) lastRead(t *testing.T) readCall {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.readCalls) == 0 {
		t.Fatal("ReadChat was not called")
	}

	return f.readCalls[len(f.readCalls)-1]
}

// fakeSessions hands out one fakeSession for testUserID, plus the sessions of
// other users set in others.
type fakeSessions struct {
	mu     sync.Mutex
	err    error
	sess   *fakeSession
	others map[string]*fakeSession
}

func (f *fakeSessions) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.err = err
}

func (f *fakeSessions) Session(_ context.Context, userID string) (wa.Session, error) {
	f.mu.Lock()
	err := f.err
	f.mu.Unlock()

	if err != nil {
		return nil, err
	}

	if userID != testUserID {
		f.mu.Lock()
		other, ok := f.others[userID]
		f.mu.Unlock()

		if !ok {
			return nil, fmt.Errorf("unexpected user %q", userID)
		}

		return other, nil
	}

	return f.sess, nil
}

// fakeAccounts is the Accounts of the tests.
type fakeAccounts struct {
	mu         sync.Mutex
	status     wa.Status
	statusErr  error
	unlinkRes  wa.UnlinkResult
	unlinkErr  error
	unlinkedBy []string
	statusFor  []string
	// onUnlink, when set, runs inside Unlink.
	onUnlink func()
}

func (f *fakeAccounts) Status(_ context.Context, userID string) (wa.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.statusFor = append(f.statusFor, userID)

	return f.status, f.statusErr
}

func (f *fakeAccounts) Unlink(_ context.Context, userID string) (wa.UnlinkResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.unlinkedBy = append(f.unlinkedBy, userID)

	if f.onUnlink != nil {
		f.onUnlink()
	}

	return f.unlinkRes, f.unlinkErr
}

// statusReads is the number of Status calls so far: a tool handler ran for
// each one.
func (f *fakeAccounts) statusReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.statusFor)
}

func (f *fakeAccounts) unlinked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.unlinkedBy)
}

type fakeToucher struct {
	mu      sync.Mutex
	touched []string
}

func (f *fakeToucher) TouchUser(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.touched = append(f.touched, id)

	return nil
}

func (f *fakeToucher) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.touched)
}

// mcpauthUserIDKey is the TokenInfo.Extra key mcpauth's verifier writes and
// mcpauth.UserID reads; the package does not export it.
const mcpauthUserIDKey = "mcpauth.user_id"

// mcpauthClientIDKey is the TokenInfo.Extra key mcpauth.ClientID reads.
const mcpauthClientIDKey = "mcpauth.client_id"

// testClientID is the OAuth client of every test token but the
// clientTokenPrefix ones.
const testClientID = "test-client"

// clientTokenPrefix starts the test tokens of testUserID issued to another
// client: "client-token:<client id>".
const clientTokenPrefix = "client-token:"

// userTokenPrefix starts the test tokens of other users: "token-for:<user id>".
const userTokenPrefix = "token-for:"

// fakeVerifier accepts testToken for testUserID and userTokenPrefix tokens for
// the user they name, with the user id where mcpauth.UserID reads it.
func fakeVerifier(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	userID, clientID := testUserID, testClientID

	if other, ok := strings.CutPrefix(token, userTokenPrefix); ok && other != "" {
		userID = other
	} else if client, ok := strings.CutPrefix(token, clientTokenPrefix); ok && client != "" {
		clientID = client
	} else if token != testToken {
		return nil, fmt.Errorf("%w: unknown token", auth.ErrInvalidToken)
	}

	return &auth.TokenInfo{
		Scopes:     []string{"whatsapp"},
		Expiration: time.Now().Add(time.Hour),
		UserID:     userID,
		Extra:      map[string]any{mcpauthUserIDKey: userID, mcpauthClientIDKey: clientID},
	}, nil
}

// syncBuffer is a goroutine-safe log sink: the MCP handler logs from server
// goroutines while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// lines decodes every JSON log record whose msg is msg.
func (b *syncBuffer) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()

	var out []map[string]any

	for raw := range strings.SplitSeq(strings.TrimSpace(b.String()), "\n") {
		if raw == "" {
			continue
		}

		var rec map[string]any
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", raw, err)
		}

		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}

	return out
}

// toolLine returns the "tool call" log line of tool.
func toolLine(t *testing.T, buf *syncBuffer, tool string) map[string]any {
	t.Helper()

	for _, rec := range buf.lines(t, "tool call") {
		if rec["tool"] == tool {
			return rec
		}
	}

	t.Fatalf("no tool call line for %s in:\n%s", tool, buf.String())

	return nil
}

type harness struct {
	t        *testing.T
	sessions *fakeSessions
	accounts *fakeAccounts
	toucher  *fakeToucher
	logs     *syncBuffer
	reg      *prometheus.Registry
	srv      *httptest.Server
	session  *mcp.ClientSession
	// server is the Server behind srv.
	server *Server
	// acks counts the subscriptions/listen acknowledgments the server sent: it
	// sends one once the SDK holds the subscriptions of the stream.
	acks atomic.Int64
}

// harnessConfig is what options may change before the server is built.
type harnessConfig struct {
	deps Deps
	// extra tool groups registered after the catalog.
	extra []func(*Server)
	// wrap, when set, wraps the MCP handler.
	wrap     func(http.Handler) http.Handler
	logLevel slog.Level
	// logHandler, when set, wraps the JSON log handler.
	logHandler func(slog.Handler) slog.Handler
}

type harnessOption func(*harnessConfig)

func withLimiter(l *limits.Limiter) harnessOption {
	return func(c *harnessConfig) { c.deps.Limiter = l }
}

func withTools(groups ...func(*Server)) harnessOption {
	return func(c *harnessConfig) { c.extra = append(c.extra, groups...) }
}

// withLimiterReads gives every user a read budget of n per minute and an
// ample write budget.
func withLimiterReads(n int) harnessOption {
	return withLimiter(limits.New(n, testRateBudget))
}

// withOnlyTools registers just the named catalog tools.
func withOnlyTools(names ...string) harnessOption {
	return func(c *harnessConfig) {
		c.deps.onlyTools = make(map[string]struct{}, len(names))
		for _, n := range names {
			c.deps.onlyTools[n] = struct{}{}
		}
	}
}

func withLogLevel(level slog.Level) harnessOption {
	return func(c *harnessConfig) { c.logLevel = level }
}

func withLogHandler(wrap func(slog.Handler) slog.Handler) harnessOption {
	return func(c *harnessConfig) { c.logHandler = wrap }
}

func withWrap(wrap func(http.Handler) http.Handler) harnessOption {
	return func(c *harnessConfig) { c.wrap = wrap }
}

// newHarness serves the MCP endpoint over httptest with a fake session
// provider, metrics on a private registry and JSON logs in a buffer. toolEcho
// is always registered.
func newHarness(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()

	h := &harness{
		t: t, sessions: &fakeSessions{sess: &fakeSession{userID: testUserID}}, accounts: &fakeAccounts{status: wa.StatusLinked},
		toucher: &fakeToucher{}, logs: &syncBuffer{}, reg: prometheus.NewRegistry(),
	}
	cfg := harnessConfig{logLevel: slog.LevelInfo, extra: []func(*Server){echoTools}}
	cfg.deps = Deps{
		Sessions:            h.sessions,
		Accounts:            h.accounts,
		Store:               h.toucher,
		Limiter:             limits.New(testRateBudget, testRateBudget),
		Verifier:            fakeVerifier,
		ResourceMetadataURL: testMetadataURL,
		Version:             "test",
		Metrics:             obs.NewMetrics(h.reg),
	}

	for _, o := range opts {
		o(&cfg)
	}

	var logHandler slog.Handler = slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: cfg.logLevel})
	if cfg.logHandler != nil {
		logHandler = cfg.logHandler(logHandler)
	}

	cfg.deps.Logger = slog.New(logHandler)

	h.server = newServer(cfg.deps, append(slices.Clone(catalog), cfg.extra...))
	h.server.mcp.AddSendingMiddleware(h.countAcks)

	handler := serverHandler(cfg.deps, h.server)
	if cfg.wrap != nil {
		handler = cfg.wrap(handler)
	}

	h.srv = httptest.NewServer(handler)
	t.Cleanup(h.srv.Close)
	h.session = h.connect("")

	return h
}

// bearerTransport adds the test bearer token to every request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)

	return http.DefaultTransport.RoundTrip(r)
}

func (h *harness) connect(version string) *mcp.ClientSession {
	h.t.Helper()

	return h.connectWith(version, testToken)
}

// connectAs opens a client session of userID.
func (h *harness) connectAs(userID string) *mcp.ClientSession {
	h.t.Helper()

	return h.connectWith("", userTokenPrefix+userID)
}

// connectAsClient opens a client session of testUserID through the OAuth
// client clientID.
func (h *harness) connectAsClient(clientID string) *mcp.ClientSession {
	h.t.Helper()

	return h.connectWith("", clientTokenPrefix+clientID)
}

func (h *harness) connectWith(version, token string) *mcp.ClientSession {
	h.t.Helper()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             h.srv.URL,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}

	cs, err := client.Connect(context.Background(), transport, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		h.t.Fatalf("Connect(%q): %v", version, err)
	}

	h.t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			h.t.Logf("close session: %v", err)
		}
	})

	return cs
}

// call runs a tool and returns its result; protocol errors fail the test.
func (h *harness) call(name string, args any) *mcp.CallToolResult {
	h.t.Helper()

	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatalf("CallTool(%s): %v", name, err)
	}

	return res
}

// ok runs a tool, requires success and decodes its structured output.
func (h *harness) ok(name string, args, out any) *mcp.CallToolResult {
	h.t.Helper()

	res := h.call(name, args)
	if res.IsError {
		h.t.Fatalf("%s: tool error %q", name, resultText(res))
	}

	requireSerializedOutput(h.t, name, res)

	if out != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			h.t.Fatalf("marshal structured content: %v", err)
		}

		if err := json.Unmarshal(raw, out); err != nil {
			h.t.Fatalf("decode %s output %s: %v", name, raw, err)
		}
	}

	return res
}

// fail runs a tool and requires a tool error with exactly want.
func (h *harness) fail(name string, args any, want string) {
	h.t.Helper()

	res := h.call(name, args)
	if !res.IsError {
		h.t.Fatalf("%s: IsError = false, want %q", name, want)
	}

	if got := resultText(res); got != want {
		h.t.Fatalf("%s: error = %q, want %q", name, got, want)
	}
}

func resultText(res *mcp.CallToolResult) string {
	var parts []string

	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}

	return strings.Join(parts, "\n")
}

// requireSerializedOutput fails unless a successful result carries exactly one
// text block holding the JSON of its structured content, the only part of a
// result some clients hand to the model.
func requireSerializedOutput(t *testing.T, name string, res *mcp.CallToolResult) {
	t.Helper()

	if len(res.Content) != successContentBlocks {
		t.Fatalf("%s: %d content blocks, want %d", name, len(res.Content), successContentBlocks)
	}

	var fromText, fromStructured any
	if err := json.Unmarshal([]byte(resultText(res)), &fromText); err != nil {
		t.Fatalf("%s: content JSON %q: %v", name, resultText(res), err)
	}

	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("%s: marshal structured content: %v", name, err)
	}

	if err := json.Unmarshal(raw, &fromStructured); err != nil {
		t.Fatalf("%s: decode structured content %s: %v", name, raw, err)
	}

	if !reflect.DeepEqual(fromText, fromStructured) {
		t.Errorf("%s: content JSON %s differs from structured content %s", name, resultText(res), raw)
	}
}

// metricValue returns the counter value of the first series of the named
// family whose labels match, or 0 when none does.
func metricValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	for _, f := range families {
		if f.GetName() != name {
			continue
		}

	next:
		for _, metric := range f.GetMetric() {
			for _, l := range metric.GetLabel() {
				if labels[l.GetName()] != l.GetValue() {
					continue next
				}
			}

			return metric.GetCounter().GetValue()
		}
	}

	return 0
}

// unlabeledMetricValue returns the value of the one series of a gauge or
// counter family that has no label; it fails the test when the family is not
// exposed.
func unlabeledMetricValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	for _, family := range families {
		if family.GetName() != name {
			continue
		}

		sample := family.GetMetric()[0]
		if g := sample.GetGauge(); g != nil {
			return g.GetValue()
		}

		return sample.GetCounter().GetValue()
	}

	t.Fatalf("metric %s not found", name)

	return 0
}

// listTools returns every tool the server advertises, over an in-memory
// transport.
func listTools(t *testing.T, srv *Server) map[string]*mcp.Tool {
	t.Helper()

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()

	ss, err := srv.MCP().Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	t.Cleanup(func() {
		if err := ss.Close(); err != nil {
			t.Logf("close: %v", err)
		}
	})

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}

	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Logf("close: %v", err)
		}
	})

	got := map[string]*mcp.Tool{}

	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}

		got[tool.Name] = tool
	}

	return got
}

// offlineDeps are deps for a server that is only listed, never called.
func offlineDeps() Deps {
	return Deps{
		Sessions: &fakeSessions{sess: &fakeSession{userID: testUserID}},
		Accounts: &fakeAccounts{},
		Store:    &fakeToucher{},
		Limiter:  limits.New(testRateBudget, testRateBudget),
		Version:  "test",
	}
}

// methodSubscriptionsAck is the notification that opens a listen stream.
const methodSubscriptionsAck = "notifications/subscriptions/acknowledged"

// countAcks is a sending middleware counting listen acknowledgments.
func (h *harness) countAcks(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == methodSubscriptionsAck {
			h.acks.Add(1)
		}

		return next(ctx, method, req)
	}
}
