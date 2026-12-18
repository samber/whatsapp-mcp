package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

// Access says what a tool does to the user's WhatsApp account; it selects the
// rate-limit bucket, the write lock and the annotation hints.
type Access int

const (
	// Read tools never change anything: readOnlyHint true.
	Read Access = iota
	// Write tools add or change data: readOnlyHint false, destructiveHint false.
	Write
	// Destroy tools remove or clear data: readOnlyHint false, destructiveHint true.
	Destroy
)

// writeWarning ends the description of every Write and Destroy tool (spec §8).
const writeWarning = "This acts on the user's real WhatsApp account."

// Spec describes one tool.
type Spec struct {
	Name, Title, Description string
	Access                   Access
	// Input, when set, adjusts the input schema inferred from the tool's input
	// type: numeric bounds, enums and lengths that struct tags cannot express.
	Input func(*jsonschema.Schema)
	// NoSession hands the handler a nil session: the tool does not need the
	// user's WhatsApp connection, so it must not open one, and it still works
	// when the account is not linked.
	NoSession bool
	// Free takes no rate-limit token: the call sends nothing to WhatsApp, or
	// charges each request it sends itself.
	Free bool
	// Gate, when set, may refuse the call before any rate limit, lock or
	// session: a refusal it returns is final, and still costs one read token,
	// so refused calls cannot probe without limit.
	Gate func(ctx context.Context, userID string) error
	// Unscoped skips the scope check: the tool needs no permission the user
	// chose at pairing (connection_status, and unlink, the user's own data
	// deletion path). Every other tool needs "read", or "write" when its Access
	// writes, so a new tool is gated unless it says otherwise.
	Unscoped bool
	// NoWriteLock skips the user's write lock for a Write or Destroy tool that
	// must never wait behind another call of the user (unlink stops a running
	// send batch instead of queueing after it).
	NoWriteLock bool
}

// annotations returns the hints for a, all explicit: Claude's and OpenAI's
// directories reject tools without them. Every tool reaches WhatsApp, so every
// tool is open-world.
func (a Access) annotations(title string) *mcp.ToolAnnotations {
	hintTrue, hintFalse := true, false
	destructive := &hintFalse

	if a == Destroy {
		destructive = &hintTrue
	}

	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    a == Read,
		DestructiveHint: destructive,
		OpenWorldHint:   &hintTrue,
	}
}

func (a Access) writes() bool { return a == Write || a == Destroy }

// Tool error messages returned to the assistant (spec §8.6). They never carry
// tool arguments, message text or WhatsApp identifiers, since tool errors are
// logged.
const (
	// msgNeedsPairing answers a call of a user whose WhatsApp device is not
	// linked or was logged out from the phone.
	msgNeedsPairing = "WhatsApp is not linked any more. Call connection_status to confirm, then ask the user to open the connector page of this server and pair WhatsApp again."
	// msgShuttingDown answers a call that arrives while the server stops.
	msgShuttingDown = "the server is shutting down, retry later"
	// msgSessionCap answers a call refused because the server holds its
	// maximum number of live sessions.
	msgSessionCap = "the server is at capacity, retry later"
	// msgPhoneUnavailable answers a call the linked phone did not answer.
	msgPhoneUnavailable = "The phone did not answer. Ask the user to open WhatsApp on their phone, then retry."
	// msgClientOutdated answers a call while WhatsApp refuses this server's
	// client version: only a server update helps, so retrying is pointless.
	msgClientOutdated = "WhatsApp refuses this server's client version, so no WhatsApp tool works until the server is updated. Tell the user; retrying does not help."
	// msgChatNotLoaded answers read_chat for a chat with no message held, no
	// cursor and no stored anchor.
	msgChatNotLoaded = "No recent message of this chat is known to this server. Ask the user to send or receive a message in it, then retry read_chat, or pick a chat from list_chats."
	// msgInvalidChat answers a chat argument that is neither a WhatsApp id nor
	// a phone number.
	msgInvalidChat = "chat must be a WhatsApp id or a phone number that starts with \"+\" (or \"00\") and the country code, e.g. \"+33612345678\" or \"120363012345678901@g.us\". A national number such as \"0612345678\" is refused."
	// msgInvalidCursor answers a before cursor that is malformed or belongs to
	// another chat.
	msgInvalidCursor = "before must be the next_before value returned by read_chat for this same chat, unchanged. Omit it to read the newest messages."
	// Text around the end of a temporary ban.
	msgBanUntilPrefix = "WhatsApp has temporarily restricted this account until "
	msgBanUntilSuffix = ". Do not retry before then; the user can check the WhatsApp app."
	msgBanNoEnd       = "WhatsApp has temporarily restricted this account. Do not retry for a while; the user can check the WhatsApp app."
	// msgUnreachable covers timeouts: WhatsApp may already have applied a write,
	// so callers must re-read before retrying one.
	msgUnreachable = "WhatsApp is unreachable, retry later"
	// msgCanceled answers a call the client canceled; it rarely reaches the
	// client, which stopped waiting.
	msgCanceled = "canceled"
	// msgInternal replaces any error whose text was not built to be shown;
	// the middleware logs the real cause.
	msgInternal = "internal error"
	msgNoUser   = "internal error: no authenticated user"
	// msgInvalidInput is logged for a call the input schema refused; the
	// client got go-sdk's own validation message.
	msgInvalidInput = "invalid input"
	// msgRateLimitedNoDelay answers a refusal without a usable delay.
	msgRateLimitedNoDelay = "rate limited, retry later"
	// Prefixes completed with a field name or a delay.
	msgInvalidArgumentPrefix = "invalid argument: "
	msgRateLimitedPrefix     = "rate limited, retry after "
	msgRateLimitedSuffix     = " s"
)

// Tool call statuses, in logs and in the tool_calls metric.
const (
	statusOK          = "ok"
	statusError       = "error"
	statusRateLimited = "rate_limited"
	statusCanceled    = "canceled"
	// statusInvalidInput marks a call the input schema refused before any
	// handler ran.
	statusInvalidInput = "invalid_input"
)

// keyErrorClass is the log key of a failed call's error class: one of the
// errorClass* labels, never the raw error text, which may quote data.
const keyErrorClass = "error_class"

// Error classes of failed calls, in logs only.
const (
	errorClassPanic    = "panic"
	errorClassInternal = "internal"
	errorClassNoUser   = "no_user"
	errorClassTimeout  = "timeout"
	// errorClassPhone marks a call the linked phone did not answer.
	errorClassPhone = "phone_unavailable"
	// errorClassOutdated marks a call refused because WhatsApp rejects this
	// server's client version: an operator must update the server.
	errorClassOutdated = "client_outdated"
	// errorClassBan marks a call refused by a temporary ban of the account.
	errorClassBan = "temporary_ban"
	// errorClassSessionCap marks a call refused because the server holds its
	// maximum number of live sessions: an operator may need to raise it.
	errorClassSessionCap = "session_cap"
	// The classes below are expected outcomes, logged at info: the client got a
	// message telling it what to change, and nothing is wrong on the server.
	errorClassNeedsPairing  = "needs_pairing"
	errorClassChatNotLoaded = "chat_not_loaded"
	errorClassInvalidChat   = "invalid_chat"
	errorClassInvalidCursor = "invalid_cursor"
	errorClassInvalidGroup  = "invalid_group"
	errorClassNotMember     = "not_group_member"
	errorClassShuttingDown  = "shutting_down"
	errorClassRateLimited   = "rate_limited"
	errorClassBadInput      = "bad_input"
	// errorClassTooManySubscriptions marks a subscription refused by the per-user cap.
	errorClassTooManySubscriptions = "too_many_subscriptions"
	// errorClassNotAllowed marks a call the user's permissions or the server's
	// read-only mode refuse.
	errorClassNotAllowed = "not_allowed"
	errorClassCanceled   = "canceled"
	// errorClassClient labels an error built with a message and nothing else.
	errorClassClient = "client_error"
)

// expectedClasses are the classes of failures that need no action on the
// server: the client was told what to change. They log at info, any other class
// at error (warn when WhatsApp is unreachable).
var expectedClasses = map[string]struct{}{
	errorClassNeedsPairing: {}, errorClassChatNotLoaded: {}, errorClassInvalidChat: {}, errorClassInvalidCursor: {},
	errorClassInvalidGroup: {}, errorClassNotMember: {}, errorClassShuttingDown: {}, errorClassRateLimited: {},
	errorClassBadInput: {}, errorClassNotAllowed: {}, errorClassCanceled: {}, errorClassClient: {},
}

// Rate-limit kinds of the rate_limited metric: the per-user read and write
// buckets and the application-wide bucket.
const (
	rateKindRead   = "read"
	rateKindWrite  = "write"
	rateKindGlobal = "global"
)

// Register adds a tool to s. Every call goes through the same middleware, in
// order: resolve the user, touch it, take one token from the user's read or
// write bucket and one from the global bucket, take the user's write lock for
// Write and Destroy, get the user's WhatsApp session, run h, map errors to
// tool errors. The result carries structured content plus one text block with the
// same JSON. Every call ends with one log line and one metric sample.
//
// Register panics on an invalid spec, a name already registered (go-sdk
// would silently replace the earlier tool) or an output type without a JSON
// schema: all are programming errors caught by the registry tests.
func Register[In, Out any](s *Server, spec Spec, h func(ctx context.Context, sess wa.Session, in In) (Out, error)) {
	if spec.Name == "" || spec.Title == "" || spec.Description == "" || spec.Access < Read || spec.Access > Destroy {
		panic(fmt.Sprintf("tools: invalid spec %+v", spec))
	}

	if s.registered(spec.Name) {
		panic("tools: tool registered twice: " + spec.Name)
	}

	if s.deps.skipsTool(spec.Name) {
		return
	}

	if spec.Access.writes() && !strings.Contains(spec.Description, writeWarning) {
		spec.Description = strings.TrimSpace(spec.Description) + " " + writeWarning
	}

	tool := &mcp.Tool{
		Name:         spec.Name,
		Title:        spec.Title,
		Description:  spec.Description,
		Annotations:  spec.Access.annotations(spec.Title),
		OutputSchema: outputSchema[Out](),
	}

	if spec.Input != nil {
		in := inferSchema[In]()
		spec.Input(in)
		tool.InputSchema = in
	}

	mcp.AddTool(s.mcp, tool, handle(s.deps, spec, h))
	s.specs = append(s.specs, spec)
}

// outputSchemas maps each Out type to its inferred schema. go-sdk's schema
// cache keys provided schemas by pointer, so returning the same pointer per
// type is what lets schemaCache skip re-resolving it for every Server.
var outputSchemas sync.Map // reflect.Type -> *jsonschema.Schema

// outputSchema returns the schema of Out, inferring it once per type.
func outputSchema[Out any]() *jsonschema.Schema {
	rt := reflect.TypeFor[Out]()
	if cached, ok := outputSchemas.Load(rt); ok {
		if schema, isSchema := cached.(*jsonschema.Schema); isSchema {
			return schema
		}
	}

	// Another goroutine may have stored a schema first: keep that one, so
	// every caller shares one pointer.
	stored, _ := outputSchemas.LoadOrStore(rt, inferOutputSchema[Out]())

	schema, isSchema := stored.(*jsonschema.Schema)
	if !isSchema {
		panic(fmt.Sprintf("tools: cached output schema of %v has type %T", rt, stored))
	}

	return schema
}

// inferOutputSchema infers Out's schema; the go-sdk validates every output
// against it.
func inferOutputSchema[Out any]() *jsonschema.Schema { return inferSchema[Out]() }

// inferSchema infers the JSON schema of T.
func inferSchema[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Sprintf("tools: schema of %v: %v", reflect.TypeFor[T](), err))
	}

	return schema
}

// handle wraps a tool body with the per-call middleware described on Register.
func handle[In, Out any](deps Deps, spec Spec, h func(context.Context, wa.Session, In) (Out, error)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (res *mcp.CallToolResult, out Out, err error) {
		// runTool recovers a panic in the call itself; this recover covers
		// the call log, the metrics and the error mapping after it.
		defer func() {
			if r := recover(); r != nil {
				var zero Out

				res, out, err = nil, zero, deps.recoverHandler(ctx, spec.Name, r)
			}
		}()

		markHandlerRan(ctx)

		ctx, cancel := callContext(ctx)
		defer cancel()

		start := time.Now()
		// The send budget counts from here, so a wait for the write lock is in it.
		ctx = withCallStart(ctx, deps.sendClock().Now())
		userID, _ := mcpauth.UserID(ctx)
		ctx = wa.WithPhoneBudget(ctx, deps.phoneBudget(userID))
		res, out, err = runTool(ctx, deps, userID, spec, h, in)
		deps.finishCall(ctx, callRecord{
			tool:     spec.Name,
			userID:   userID,
			duration: time.Since(start),
			out:      out,
			err:      err,
		})

		if err != nil {
			var zero Out
			return nil, zero, publicError(err)
		}

		return res, out, nil
	}
}

// recoverHandler answers a call whose handler panicked after runTool returned:
// in the call log, the metrics or the error mapping. go-sdk runs handlers in
// goroutines without a recover, so the panic would otherwise crash the server
// for every user. Only the panic's type and stack are logged, never its value,
// which could embed arguments or results.
func (d Deps) recoverHandler(ctx context.Context, tool string, r any) error {
	d.logHandlerPanic(ctx, tool, r)

	return &toolError{msg: msgInternal}
}

// logHandlerPanic logs a panic recovered in handle. The logger may be what
// panicked: a panic while logging is dropped, as nothing is left to report it.
func (d Deps) logHandlerPanic(ctx context.Context, tool string, r any) {
	defer func() { _ = recover() }()

	d.logger().ErrorContext(ctx, msgHandlerPanicLog, slog.String("tool", tool),
		slog.String("panic_type", fmt.Sprintf("%T", r)), slog.String("stack", string(debug.Stack())))
}

// runTool is the body of handle. Its errors are mapped by mapError but may
// still carry an error class and a stack, which handle logs and strips.
//
// A panicking handler becomes msgInternal. go-sdk runs handlers on its own
// goroutine and never recovers, so without this one nil dereference in any
// tool would crash the instance for every user. The recover is deferred
// first, so it runs last: the write lock is already released when it runs.
func runTool[In, Out any](ctx context.Context, deps Deps, userID string, spec Spec, h func(context.Context, wa.Session, In) (Out, error), in In) (res *mcp.CallToolResult, out Out, err error) {
	defer func() {
		if r := recover(); r != nil {
			var zero Out

			// Only the value's type is kept: its text may quote arguments
			// or results.
			res, out, err = nil, zero, &toolError{
				msg:     msgInternal,
				class:   errorClassPanic,
				errType: fmt.Sprintf("%T", r),
				stack:   string(debug.Stack()),
			}
		}
	}()

	var zero Out
	if userID == "" {
		// Unreachable behind RequireBearerToken with our verifier.
		return nil, zero, &toolError{msg: msgNoUser, class: errorClassNoUser}
	}

	if err := deps.Store.TouchUser(ctx, userID); err != nil {
		// last_seen only drives retention; a failed update must not block
		// the user's call.
		deps.logger().WarnContext(ctx, "tools: touch user", slog.Any("error", err))
	}

	if err := admit(ctx, deps, userID, spec); err != nil {
		return nil, zero, err
	}

	if spec.Access.writes() && !spec.NoWriteLock {
		// WhatsApp writes of one user run one at a time (spec §7).
		unlock := deps.Limiter.WriteLock(userID)
		defer unlock()
	}

	var sess wa.Session

	if !spec.NoSession {
		var err error
		if sess, err = deps.Sessions.Session(ctx, userID); err != nil {
			return nil, zero, mapError(err)
		}
	}

	out, err = h(ctx, sess, in)
	if err != nil {
		return nil, zero, mapError(err)
	}

	// Clients such as claude.ai hand only `content` to the model and drop
	// `structuredContent`, so the serialized output travels in a text block
	// too (MCP 2025-06-18). Setting Content here keeps the result independent
	// of the SDK's fallback, which only applies while Content is nil.
	data, err := json.Marshal(out)
	if err != nil {
		return nil, zero, internalError(err)
	}

	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, out, nil
}

// admit runs the spec's gate, then takes the call's rate-limit tokens. The
// limits come before the write lock, so a refused write never waits. The
// user's bucket comes first, so one user cannot drain the global budget with
// calls their own bucket refuses; the price is that a call the global bucket
// refuses has spent the user's tokens.
func admit(ctx context.Context, deps Deps, userID string, spec Spec) error {
	gateErr := deps.scopeGate(ctx, userID, spec)
	if gateErr == nil && spec.Gate != nil {
		gateErr = spec.Gate(ctx, userID)
	}

	if gateErr != nil {
		if allowed, retry := deps.Limiter.AllowN(userID, false, callCost); !allowed {
			return &toolError{msg: rateLimitedMessage(retry), rateKind: rateKindRead}
		}

		return mapError(gateErr)
	}

	if spec.Free {
		return nil
	}

	writes := spec.Access.writes()

	if allowed, retry := deps.Limiter.AllowN(userID, writes, callCost); !allowed {
		kind := rateKindRead
		if writes {
			kind = rateKindWrite
		}

		return &toolError{msg: rateLimitedMessage(retry), rateKind: kind}
	}

	if allowed, retry := deps.Limiter.AllowGlobalN(callCost); !allowed {
		return &toolError{msg: rateLimitedMessage(retry), rateKind: rateKindGlobal}
	}

	return nil
}

// phoneBudget is the budget a session asks before each request it sends to the
// phone: one token from the user's read bucket and one from the global bucket,
// so the budget counts phone requests, whatever the tool calls. A refusal
// carries the delay and the bucket that ran out.
func (d Deps) phoneBudget(userID string) wa.PhoneBudget {
	return func() error {
		if allowed, retry := d.Limiter.AllowN(userID, false, callCost); !allowed {
			return &wa.ThrottledError{RetryAfter: retry, Scope: rateKindRead}
		}

		if allowed, retry := d.Limiter.AllowGlobalN(callCost); !allowed {
			return &wa.ThrottledError{RetryAfter: retry, Scope: rateKindGlobal}
		}

		return nil
	}
}

// callCost is the rate-limit tokens one tool call takes from each bucket.
const callCost = 1

// rateLimitedMessage tells the assistant how long to wait, in whole seconds
// rounded up so it never retries too early.
func rateLimitedMessage(retry time.Duration) string {
	if retry <= 0 {
		return msgRateLimitedNoDelay
	}

	secs := int64(math.Ceil(retry.Seconds()))

	return msgRateLimitedPrefix + strconv.FormatInt(secs, 10) + msgRateLimitedSuffix
}

// callRecord is everything logged about one finished tool call.
type callRecord struct {
	tool, userID string
	duration     time.Duration
	out          any
	err          error
}

// finishCall writes the call's one log line and records its metrics. The
// line holds only metadata, at every level: arguments and results are
// personal data (message text, names, phone numbers) and are never logged. A failure
// with an error class raises the line to error, or to warn for an
// unreachable WhatsApp (an outage to watch, not a bug in this server).
func (d Deps) finishCall(ctx context.Context, rec callRecord) {
	log := d.logger()
	status, count := callStatus(rec), resultCount(rec.out)

	if status != statusOK {
		count = 0
	}

	if status == statusRateLimited {
		if te, ok := errors.AsType[*toolError](rec.err); ok {
			d.Metrics.RateLimited(te.rateKind)
		}
	}

	attrs := []slog.Attr{
		slog.String("tool", rec.tool),
		slog.String("user_id", rec.userID),
		slog.Int64("duration_ms", rec.duration.Milliseconds()),
		slog.String("status", status),
		slog.Int("result_count", count),
	}

	level, failure := failureAttrs(rec.err)
	attrs = append(attrs, failure...)

	log.LogAttrs(ctx, level, msgToolCallLog, attrs...)
	d.Metrics.ToolCall(rec.tool, status, rec.duration)
}

// callStatus is the status label of a finished call.
func callStatus(rec callRecord) string {
	te, isToolError := errors.AsType[*toolError](rec.err)

	switch {
	case rec.err == nil:
		return statusOK
	case isToolError && te.rateKind != "":
		return statusRateLimited
	case isToolError && te.canceled:
		return statusCanceled
	case isToolError && te.invalidInput:
		return statusInvalidInput
	}

	return statusError
}

// failureAttrs returns the log level of a call that ended with err and the
// attributes describing its failure. Every failure carries its error class, the
// Go type of its cause and, for a panic, its stack: never the text of the error,
// which may quote data. The level is info for an expected outcome (a refusal, a
// rate limit: the client was told what to change), warn when WhatsApp is
// unreachable, error otherwise. A success has no attributes.
func failureAttrs(err error) (slog.Level, []slog.Attr) {
	if err == nil {
		return slog.LevelInfo, nil
	}

	te, ok := errors.AsType[*toolError](err)
	if !ok {
		return slog.LevelError, []slog.Attr{slog.String(keyErrorClass, errorClassInternal), slog.String(keyErrorType, fmt.Sprintf("%T", err))}
	}

	attrs := []slog.Attr{slog.String(keyErrorClass, te.logClass())}
	if te.errType != "" {
		attrs = append(attrs, slog.String(keyErrorType, te.errType))
	}

	if te.stack != "" {
		attrs = append(attrs, slog.String(keyStack, te.stack))
	}

	return te.level(), attrs
}

// Log messages of a finished call: msgToolCallLog is the one line each tool
// call writes, msgHandlerPanicLog the line of a panic that handle recovered
// after runTool returned.
const (
	msgToolCallLog     = "tool call"
	msgHandlerPanicLog = "tools: tool call handler panicked"
	// msgItemFailureLog is the line of one item of a batch that did not go.
	msgItemFailureLog = "tool item failed"
	// msgSubscribeRefusedLog is the line of a subscription the client was refused.
	msgSubscribeRefusedLog = "subscription refused"
)

// Log keys of a failed call besides keyErrorClass: the Go type of the
// underlying error or panic value (bounded by the code, never data), and a
// panic's stack trace (code locations only).
const (
	keyErrorType = "error_type"
	keyStack     = "stack"
)

// resultCounter is implemented by tool outputs that report how many items
// they return.
type resultCounter interface{ resultCount() int }

// resultCount is the number of items in a tool output, 0 for outputs that
// return none.
func resultCount(out any) int {
	if rc, ok := out.(resultCounter); ok {
		return rc.resultCount()
	}

	return 0
}

// toolError is an error whose message is final and safe for the assistant.
type toolError struct {
	msg string
	// class labels a failure worth logging above info (errorClass*); empty
	// for expected outcomes such as not found or a validation error.
	class string
	// errType is the Go type of the underlying error or panic value.
	errType string
	// stack is a panic's stack trace.
	stack string
	// rateKind is set when a rate limit refused the call.
	rateKind string
	// unreachable marks a call that got no answer from WhatsApp.
	unreachable bool
	// canceled marks a call whose context the client canceled.
	canceled bool
	// invalidInput marks a call the input schema refused.
	invalidInput bool
}

func (e *toolError) Error() string { return e.msg }

// logClass is the class a failure is logged under: the class set where the
// error was built, else one derived from its flags, so no failure goes to the
// log without one.
func (e *toolError) logClass() string {
	switch {
	case e.class != "":
		return e.class
	case e.rateKind != "":
		return errorClassRateLimited
	case e.canceled:
		return errorClassCanceled
	case e.invalidInput:
		return errorClassBadInput
	}

	return errorClassClient
}

// level is the log level of a failure: info for an expected outcome, warn when
// WhatsApp is unreachable, error otherwise.
func (e *toolError) level() slog.Level {
	if e.unreachable {
		return slog.LevelWarn
	}

	if _, expected := expectedClasses[e.logClass()]; expected {
		return slog.LevelInfo
	}

	return slog.LevelError
}

func newToolError(msg string) error { return &toolError{msg: msg} }

// notAllowed is a toolError for a call the permissions or the read-only mode refuse.
func notAllowed(msg string) error { return &toolError{msg: msg, class: errorClassNotAllowed} }

// banMessage tells the assistant when the temporary ban ends, when WhatsApp
// said so.
func banMessage(ban *wa.TemporaryBanError) string {
	if ban.Until.IsZero() {
		return msgBanNoEnd
	}

	return msgBanUntilPrefix + ban.Until.UTC().Format(time.RFC3339) + msgBanUntilSuffix
}

// internalError hides err behind msgInternal, keeping only its type for the
// log: its text may quote data.
func internalError(err error) error {
	return &toolError{msg: msgInternal, class: errorClassInternal, errType: fmt.Sprintf("%T", err)}
}

// invalidArgument names the rejected field without echoing its value.
func invalidArgument(field string) error {
	return &toolError{msg: msgInvalidArgumentPrefix + field, class: errorClassBadInput}
}

// publicError is err as the assistant sees it: a toolError without its log
// details, or err itself.
func publicError(err error) error {
	if te, ok := errors.AsType[*toolError](err); ok {
		return newToolError(te.msg)
	}

	return err
}

// publicSentinels are the errors whose fixed text is shown to the assistant
// as is.
var publicSentinels = []struct {
	err   error
	msg   string
	class string
}{
	{wa.ErrNeedsPairing, msgNeedsPairing, errorClassNeedsPairing},
	{wa.ErrChatNotLoaded, msgChatNotLoaded, errorClassChatNotLoaded},
	{wa.ErrInvalidChat, msgInvalidChat, errorClassInvalidChat},
	{wa.ErrInvalidCursor, msgInvalidCursor, errorClassInvalidCursor},
	{wa.ErrInvalidGroup, msgInvalidGroup, errorClassInvalidGroup},
	{wa.ErrNotGroupMember, msgNotGroupMember, errorClassNotMember},
	{wa.ErrShuttingDown, msgShuttingDown, errorClassShuttingDown},
	{wa.ErrSessionCapReached, msgSessionCap, errorClassSessionCap},
}

// mapError turns any error of a tool call into the message the assistant
// sees. WhatsApp failures are mapped by sentinel only, never by their message.
// Errors whose text was not built for the assistant become msgInternal.
func mapError(err error) error {
	if te, ok := errors.AsType[*toolError](err); ok {
		return te
	}

	if th, ok := errors.AsType[*wa.ThrottledError](err); ok {
		return &toolError{msg: rateLimitedMessage(th.RetryAfter), rateKind: th.Scope, class: errorClassRateLimited}
	}

	if ban, ok := errors.AsType[*wa.TemporaryBanError](err); ok {
		return &toolError{msg: banMessage(ban), class: errorClassBan}
	}

	for _, p := range publicSentinels {
		if errors.Is(err, p.err) {
			return &toolError{msg: p.msg, class: p.class}
		}
	}

	switch {
	case errors.Is(err, wa.ErrClientOutdated):
		return &toolError{msg: msgClientOutdated, class: errorClassOutdated}
	case errors.Is(err, wa.ErrPhoneUnavailable):
		return &toolError{msg: msgPhoneUnavailable, class: errorClassPhone, unreachable: true}
	case errors.Is(err, context.Canceled):
		return &toolError{msg: msgCanceled, canceled: true, class: errorClassCanceled}
	case errors.Is(err, context.DeadlineExceeded):
		// A deadline on the call's context means WhatsApp answered too slowly.
		return &toolError{msg: msgUnreachable, class: errorClassTimeout, unreachable: true}
	}

	return internalError(err)
}

// isPhoneUnavailable reports whether err says the linked phone did not answer.
func isPhoneUnavailable(err error) bool { return errors.Is(err, wa.ErrPhoneUnavailable) }
