package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ory/fosite"
	"golang.org/x/sync/singleflight"
)

// maxDocumentStaleness caps how long past its expiry a cached CIMD document is
// still served when its host cannot be reached: a week rides out an outage
// without trusting a dead client forever.
const maxDocumentStaleness = 7 * 24 * time.Hour

const (
	// refusedDocumentTTL is how long a definitive refusal of a CIMD document
	// is remembered: a client retrying a refused id gets the same answer
	// without a fetch, and a fixed document works again within a minute.
	refusedDocumentTTL = time.Minute
	// maxRefusedDocuments bounds the refusals remembered: client ids come
	// from unauthenticated requests.
	maxRefusedDocuments = 4096
)

// refusedDocuments remembers definitive refusals of CIMD documents, in
// memory only: a restart forgets them. The zero value is ready to use.
type refusedDocuments struct {
	mu      sync.Mutex
	entries map[string]refusedDocument
}

// refusedDocument is one remembered refusal: the fetch error, and when it
// stops answering for the document.
type refusedDocument struct {
	err     error
	expires time.Time
}

// remember keeps err as id's refusal until now + refusedDocumentTTL. A full
// memory first drops its expired refusals; if it is still full, it keeps
// nothing, and id's next use fetches as if nothing were remembered.
func (m *refusedDocuments) remember(id string, err error, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.entries == nil {
		m.entries = map[string]refusedDocument{}
	}

	if _, known := m.entries[id]; !known && len(m.entries) >= maxRefusedDocuments {
		for k, e := range m.entries {
			if !now.Before(e.expires) {
				delete(m.entries, k)
			}
		}

		if len(m.entries) >= maxRefusedDocuments {
			return
		}
	}

	m.entries[id] = refusedDocument{err: err, expires: now.Add(refusedDocumentTTL)}
}

// lookup returns id's remembered refusal while it lasts, else nil.
func (m *refusedDocuments) lookup(id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	e, ok := m.entries[id]
	if !ok {
		return nil
	}

	if !now.Before(e.expires) {
		delete(m.entries, id)

		return nil
	}

	return e.err
}

// Operations a clientStoreError names; fixed texts, safe to log.
const (
	storeOpReadClient       = "read client"
	storeOpSaveClient       = "save client"
	storeOpReadClientTokens = "read client tokens"
)

// clientStoreError marks a failure of the client store itself, as opposed to
// an unknown client or a refused document: the server, not the client, is at
// fault, and callers answer it as a server error.
type clientStoreError struct {
	op  string
	err error
}

func (e *clientStoreError) Error() string { return e.err.Error() }

func (e *clientStoreError) Unwrap() error { return e.err }

// isClientStoreFailure reports whether err, from ClientResolver.GetClient, is
// a failure of the client store.
func isClientStoreFailure(err error) bool {
	_, ok := errors.AsType[*clientStoreError](err)

	return ok
}

// ClientResolver resolves fosite clients: https ids through the CIMD cache
// and fetcher, every other id from the registered (DCR) clients.
type ClientResolver struct {
	st      *Store
	docs    *cimdFetcher
	log     *slog.Logger
	metrics Metrics
	now     func() time.Time
	flight  singleflight.Group
	refused refusedDocuments
}

func newClientResolver(st *Store, docs *cimdFetcher, log *slog.Logger, m Metrics, now func() time.Time) *ClientResolver {
	return &ClientResolver{st: st, docs: docs, log: log, metrics: m, now: now}
}

// GetClient implements fosite.ClientManager's lookup. An unknown registered
// id returns fosite.ErrNotFound; a failure of the store is a clientStoreError.
func (r *ClientResolver) GetClient(ctx context.Context, id string) (fosite.Client, error) {
	if strings.HasPrefix(id, cimdIDPrefix) {
		return r.cimdClient(ctx, id)
	}

	c, err := r.st.ClientByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, fosite.ErrNotFound
	}

	if err != nil {
		return nil, &clientStoreError{op: storeOpReadClient, err: err}
	}

	if c.Source != ClientSourceDCR {
		return nil, fosite.ErrNotFound
	}

	return c, nil
}

// cimdClient returns the cached document of id while it is fresh, and
// fetches it otherwise.
func (r *ClientResolver) cimdClient(ctx context.Context, id string) (fosite.Client, error) {
	if err := validateClientIDURL(id); err != nil {
		return nil, err
	}

	cached, err := r.st.ClientByID(ctx, id)

	switch {
	case errors.Is(err, ErrNotFound):
		cached = nil
	case err != nil:
		return nil, &clientStoreError{op: storeOpReadClient, err: err}
	case cached.Source != ClientSourceCIMD:
		cached = nil
	case r.now().Before(cached.ExpiresAt):
		return cached, nil
	}

	// A refusal remembered from a recent fetch answers again, unfetched and
	// uncounted: a client retrying a refused id costs no fetch budget.
	if refusal := r.refused.lookup(id, r.now()); refusal != nil {
		r.log.DebugContext(ctx, "mcpauth: client metadata refusal remembered, not refetched",
			slog.String("client_id", id), slog.String("reason", fetchErrorClass(refusal)))

		return nil, fmt.Errorf("mcpauth: client metadata refused: %w", refusal)
	}

	// Concurrent lookups of one client share a single fetch. The shared fetch
	// must not die with whichever caller started it; the guard's own timeout
	// still bounds it.
	v, err, _ := r.flight.Do(id, func() (any, error) {
		c, ferr := r.docs.fetch(context.WithoutCancel(ctx), id)
		if ferr != nil {
			return nil, ferr
		}

		if serr := r.st.SaveClient(context.WithoutCancel(ctx), c); serr != nil {
			return nil, &clientStoreError{op: storeOpSaveClient, err: serr}
		}

		c.Scope = r.st.scope
		r.noteAuthMethodChange(ctx, cached, c)

		return c, nil
	})
	// A store failure is the server's, not the document host's: it neither
	// drops nor serves the cached document.
	if isClientStoreFailure(err) {
		return nil, err
	}

	if err != nil {
		return r.afterFetchFailure(ctx, id, cached, err)
	}

	c, ok := v.(*Client)
	if !ok {
		return nil, fmt.Errorf("mcpauth: resolve client: unexpected %T", v)
	}

	return c, nil
}

// noteAuthMethodChange warns when a refetched document changed its token
// endpoint auth method: the sign of a reconfigured, or hijacked, document host.
func (r *ClientResolver) noteAuthMethodChange(ctx context.Context, cached, fetched *Client) {
	if cached == nil || cached.GetTokenEndpointAuthMethod() == fetched.GetTokenEndpointAuthMethod() {
		return
	}

	r.log.WarnContext(ctx, "mcpauth: client metadata changed its token endpoint auth method",
		slog.String("client_id", fetched.ID),
		slog.String("old_method", cached.GetTokenEndpointAuthMethod()),
		slog.String("new_method", fetched.GetTokenEndpointAuthMethod()))
}

// afterFetchFailure decides what a failed fetch yields. A final answer from
// the client's host, or a host that now resolves to a forbidden address
// (refusedByOwner), drops the cached document and fails the lookup; the
// refusal is remembered for refusedDocumentTTL. A passing failure (outage,
// timeout, spent budget) is never remembered: it serves the cached document
// up to maxDocumentStaleness past its expiry, so connected users keep
// working. Logs carry the error class only above debug: the error text can
// quote the document.
func (r *ClientResolver) afterFetchFailure(ctx context.Context, id string, cached *Client, err error) (fosite.Client, error) {
	class := fetchErrorClass(err)
	r.log.DebugContext(ctx, "mcpauth: client metadata fetch failed detail",
		slog.String("client_id", id), slog.Any("error", err))

	if refusedByOwner(err) {
		r.refused.remember(id, err, r.now())
		r.dropRefused(ctx, id, cached, class)

		return nil, fmt.Errorf("mcpauth: client metadata refused: %w", err)
	}

	if cached != nil && r.now().Before(cached.ExpiresAt.Add(maxDocumentStaleness)) {
		r.log.WarnContext(ctx, "mcpauth: serving stale client metadata after a failed fetch",
			slog.String("client_id", id), slog.String("reason", class))

		return cached, nil
	}

	r.log.InfoContext(ctx, "mcpauth: client metadata unavailable",
		slog.String("client_id", id), slog.String("reason", class))

	return nil, fmt.Errorf("mcpauth: client metadata unavailable: %w", err)
}

// dropRefused deletes the cached document of a refused client, never its
// tokens: they fail while the client does not resolve, and work again once
// its document is valid. A refusal that drops a working client warns; one
// for a client never seen is only noted.
func (r *ClientResolver) dropRefused(ctx context.Context, id string, cached *Client, class string) {
	if cached != nil {
		if err := r.st.DeleteCachedDocument(context.WithoutCancel(ctx), id); err != nil {
			r.log.ErrorContext(ctx, "mcpauth: delete refused client metadata",
				slog.String("client_id", id), slog.Any("error", err))
		}
	}

	r.metrics.DocumentRefused(class)

	level := slog.LevelInfo
	if cached != nil {
		level = slog.LevelWarn
	}

	r.log.Log(ctx, level, "mcpauth: client metadata refused",
		slog.String("client_id", id), slog.String("reason", class), slog.Bool("had_cached_copy", cached != nil))
}
