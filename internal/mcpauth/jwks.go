package mcpauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
	"golang.org/x/sync/singleflight"
)

const (
	// maxJWKSURIBytes bounds a jwks_uri; real URLs are under 100 bytes.
	maxJWKSURIBytes = 2 << 10
	// maxJWKSKeys bounds the keys of one set: rotation needs 2 or 3, and the
	// cap bounds parse and verification cost.
	maxJWKSKeys = 20
	// minRSAKeyBits is the NIST floor for RSA signatures.
	minRSAKeyBits = 2048
	// maxRSAKeyBits bounds verification cost: real clients use 2048 to 4096
	// bits, and a larger modulus only slows every assertion check.
	maxRSAKeyBits = 4096
	// useSig is the JWK use of a signature key: fosite verifies assertions
	// only with keys that declare it.
	useSig = "sig"
	// maxKeyIDBytes bounds a kid: real ones are thumbprints or short names,
	// and a long one only grows the stored set.
	maxKeyIDBytes = 256
	// maxInlineKeySetBytes bounds a normalized inline key set (DCR jwks, CIMD
	// document jwks), stored in its client row: 3 RSA-4096 keys take about
	// 2.3 KiB, and unauthenticated rows must stay small.
	maxInlineKeySetBytes = 8 << 10

	// maxJWKSBytes bounds a key set body; real key sets are a few KiB.
	maxJWKSBytes int64 = 64 << 10
	// minJWKSCacheTTL is the shortest a fetched set is cached, whatever its
	// Cache-Control: below it every assertion of a busy client would refetch.
	minJWKSCacheTTL = 5 * time.Minute
	// maxJWKSCacheTTL caps Cache-Control so a withdrawn key stops working within a day.
	maxJWKSCacheTTL = 24 * time.Hour
	// maxJWKSStaleness is how long past its TTL a cached set may be served
	// when a refetch fails, so a rotated-out key stops working within a day.
	maxJWKSStaleness = 24 * time.Hour
	// minJWKSRefetchInterval allows one refetch forced by an unknown kid per
	// URL in this window, counted from the last fetch attempt (failed ones
	// included), so random kid values cannot make this server fetch on every
	// request.
	minJWKSRefetchInterval = time.Minute
	// maxJWKSCacheEntries bounds memory fed by unauthenticated CIMD documents.
	maxJWKSCacheEntries = 1000
	// mediaTypeJWKSet is the RFC 7517 section 8.5 media type of a key set.
	mediaTypeJWKSet = "application/jwk-set+json"

	// Results reported to Metrics.KeySetFetch.
	jwksResultOK        = "ok"
	jwksResultError     = "error"
	jwksResultStale     = "stale"
	jwksResultThrottled = "refetch_throttled"
)

// errKeysUnavailable is what fosite gets when a client's key set cannot be
// used. The hint is generic on purpose: the cause is logged, never shown to
// the caller.
var errKeysUnavailable = fosite.ErrInvalidClient.WithHint("The client keys are unavailable.")

// ValidateKeySet checks a client key set and normalizes it in place. It
// refuses a set with more than maxJWKSKeys keys, an invalid, private or
// symmetric key, a kid longer than maxKeyIDBytes, or a weak or oversize key
// (RSA outside 2048 to 4096 bits, EC other than P-256). It drops, without
// failing, keys whose use is not sig and keys whose alg is not allowed, and
// it rewrites an empty use to sig. Kept keys lose their certificate fields
// (x5c, x5u, x5t, x5t#S256): no assertion check reads them, and a chain only
// grows the stored set. A set with no signature key left is refused. Error
// texts are fixed: they never quote the set.
func ValidateKeySet(set *jose.JSONWebKeySet) error {
	if set == nil {
		return errors.New("mcpauth: jwks: no key set")
	}

	if len(set.Keys) > maxJWKSKeys {
		return fmt.Errorf("mcpauth: jwks: more than %d keys", maxJWKSKeys)
	}

	kept := make([]jose.JSONWebKey, 0, len(set.Keys))

	for _, k := range set.Keys {
		if !k.Valid() {
			return errors.New("mcpauth: jwks: a key is invalid")
		}

		// Private material in public metadata means the client leaked its key.
		if !k.IsPublic() {
			return errors.New("mcpauth: jwks: a key is private or symmetric")
		}

		if len(k.KeyID) > maxKeyIDBytes {
			return fmt.Errorf("mcpauth: jwks: a key id is longer than %d bytes", maxKeyIDBytes)
		}

		if k.Use != "" && k.Use != useSig {
			continue
		}

		if k.Algorithm != "" && !slices.Contains(allowedSigningAlgs, k.Algorithm) {
			continue
		}

		if err := checkKeyStrength(k.Key); err != nil {
			return err
		}

		k.Use = useSig
		k.Certificates, k.CertificatesURL = nil, nil
		k.CertificateThumbprintSHA1, k.CertificateThumbprintSHA256 = nil, nil
		kept = append(kept, k)
	}

	if len(kept) == 0 {
		return errors.New("mcpauth: jwks: no usable signature key")
	}

	set.Keys = kept

	return nil
}

// checkKeyStrength refuses RSA keys outside minRSAKeyBits to maxRSAKeyBits,
// EC keys other than P-256, and every other key type.
func checkKeyStrength(key any) error {
	switch pub := key.(type) {
	case *rsa.PublicKey:
		if bits := pub.N.BitLen(); bits < minRSAKeyBits || bits > maxRSAKeyBits {
			return fmt.Errorf("mcpauth: jwks: RSA key outside %d to %d bits", minRSAKeyBits, maxRSAKeyBits)
		}
	case *ecdsa.PublicKey:
		if pub.Curve != elliptic.P256() {
			return errors.New("mcpauth: jwks: EC key is not on P-256")
		}
	default:
		return errors.New("mcpauth: jwks: key type is not RSA or EC")
	}

	return nil
}

// parseKeySet decodes raw and applies ValidateKeySet.
func parseKeySet(raw []byte) (*jose.JSONWebKeySet, error) {
	var set jose.JSONWebKeySet
	// The decoder's error text can echo the document (an unknown kty, for
	// one), so a fixed text replaces it.
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil, errors.New("mcpauth: jwks: not a valid JSON Web Key Set")
	}

	if err := ValidateKeySet(&set); err != nil {
		return nil, err
	}

	return &set, nil
}

// errInlineKeySetTooLarge refuses an inline key set whose normalized form
// is larger than maxInlineKeySetBytes.
var errInlineKeySetTooLarge = fmt.Errorf("mcpauth: jwks: inline key set larger than %d bytes", maxInlineKeySetBytes)

// checkInlineKeySetSize refuses a normalized inline key set (DCR jwks, CIMD
// document jwks) larger than maxInlineKeySetBytes once serialized, as its
// client row stores it. A set fetched from a jwks_uri is cached in memory
// only, bounded by maxJWKSBytes, and never goes through it.
func checkInlineKeySetSize(set *jose.JSONWebKeySet) error {
	b, err := json.Marshal(set)
	if err != nil {
		return errors.New("mcpauth: jwks: key set does not serialize")
	}

	if len(b) > maxInlineKeySetBytes {
		return errInlineKeySetTooLarge
	}

	return nil
}

// validateJWKSURI checks that raw is a usable jwks_uri: https on any host, an
// ASCII host, no userinfo or fragment, at most maxJWKSURIBytes, and when the
// host is an IP literal, one literalHost lets through.
func validateJWKSURI(raw string, literalHost func(*url.URL) error) error {
	u, err := parseJWKSURI(raw)
	if err != nil {
		return err
	}

	return literalHost(u)
}

// parseJWKSURI applies the address-independent rules of validateJWKSURI.
func parseJWKSURI(raw string) (*url.URL, error) {
	if len(raw) > maxJWKSURIBytes {
		return nil, fmt.Errorf("mcpauth: jwks_uri longer than %d bytes", maxJWKSURIBytes)
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil, errInvalidJWKSURI
	}

	switch {
	case u.Scheme != schemeHTTPS:
		return nil, errors.New("mcpauth: jwks_uri must use https")
	case u.Hostname() == "":
		return nil, errors.New("mcpauth: jwks_uri has no host")
	case u.User != nil:
		return nil, errors.New("mcpauth: jwks_uri must not contain userinfo")
	// The Contains check catches an empty fragment ("...#"), which url.Parse drops.
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return nil, errors.New("mcpauth: jwks_uri must not contain a fragment")
	case !isASCII(u.Hostname()):
		// A lookalike host reads as the real one in a log or on a consent page.
		return nil, errors.New("mcpauth: jwks_uri host must be ASCII")
	}

	return u, nil
}

// isASCII reports whether s holds only ASCII bytes.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

// jwksEntry is one cached key set.
type jwksEntry struct {
	set     *jose.JSONWebKeySet
	expires time.Time
	// attemptedAt is when a fetch of the set was last attempted, successful
	// or not; it throttles forced refetches.
	attemptedAt time.Time
	// seq orders entries by insertion, for eviction of the oldest.
	seq uint64
}

// jwksFetcher fetches, validates and caches client key sets. It implements
// fosite.JWKSFetcherStrategy.
type jwksFetcher struct {
	guard   *guardedClient
	log     *slog.Logger
	metrics Metrics
	now     func() time.Time

	flight singleflight.Group

	mu    sync.Mutex
	cache map[string]*jwksEntry
	seq   uint64
}

var _ fosite.JWKSFetcherStrategy = (*jwksFetcher)(nil)

func newJWKSFetcher(guard *guardedClient, log *slog.Logger, m Metrics, now func() time.Time) *jwksFetcher {
	return &jwksFetcher{guard: guard, log: log, metrics: m, now: now, cache: map[string]*jwksEntry{}}
}

// Resolve returns the key set at location. A cached set is returned until it
// expires. ignoreCache asks for a refetch (fosite did not find the kid),
// which runs only when the last fetch of location is minJWKSRefetchInterval
// old.
func (f *jwksFetcher) Resolve(ctx context.Context, location string, ignoreCache bool) (*jose.JSONWebKeySet, error) {
	u, err := parseJWKSURI(location)
	if err != nil {
		return nil, f.refuseEarly(ctx, location, &documentError{class: docClassInvalidKeys, err: err})
	}

	if err := f.guard.checkLiteralHost(u); err != nil {
		return nil, f.refuseEarly(ctx, location, err)
	}

	if set, ok := f.fresh(location, ignoreCache); ok {
		return set, nil
	}

	v, err, _ := f.flight.Do(location, func() (any, error) {
		// A flight that finished just before this one started has filled the
		// cache already.
		if set, ok := f.fresh(location, ignoreCache); ok {
			return set, nil
		}

		// The fetch outlives this caller: others wait on the same flight.
		return f.refresh(context.WithoutCancel(ctx), location)
	})
	if err != nil {
		return nil, err
	}

	set, ok := v.(*jose.JSONWebKeySet)
	if !ok {
		return nil, f.refuseEarly(ctx, location, fmt.Errorf("mcpauth: jwks: unexpected flight result %T", v))
	}

	return set, nil
}

// refuseEarly reports a lookup refused before any fetch: a bad URI or a
// refused literal host.
func (f *jwksFetcher) refuseEarly(ctx context.Context, location string, cause error) error {
	f.log.WarnContext(ctx, "mcpauth: jwks uri refused",
		slog.String("url", location), slog.String("reason", fetchErrorClass(cause)))
	f.log.DebugContext(ctx, "mcpauth: jwks uri refused detail", slog.String("url", location), slog.Any("error", cause))
	f.metrics.KeySetFetch(jwksResultError)

	return errKeysUnavailable.WithWrap(cause)
}

// fresh returns the cached set when it answers the call without a fetch: it
// has not expired, and the call is not a forced refetch allowed by the
// throttle.
func (f *jwksFetcher) fresh(location string, forced bool) (*jose.JSONWebKeySet, bool) {
	now := f.now()

	f.mu.Lock()
	defer f.mu.Unlock()

	e := f.cache[location]
	if e == nil || !now.Before(e.expires) {
		return nil, false
	}

	if !forced {
		return e.set, true
	}

	if now.Sub(e.attemptedAt) < minJWKSRefetchInterval {
		f.metrics.KeySetFetch(jwksResultThrottled)

		return e.set, true
	}

	return nil, false
}

// refresh fetches the set at location and caches it, or falls back on the
// cached copy through unavailable.
func (f *jwksFetcher) refresh(ctx context.Context, location string) (*jose.JSONWebKeySet, error) {
	now := f.now()

	set, ttl, err := f.fetch(ctx, location)
	if err != nil {
		return f.unavailable(location, err, true)
	}

	f.store(location, set, now.Add(ttl), now)
	f.metrics.KeySetFetch(jwksResultOK)

	return set, nil
}

// unavailable handles a failed refresh: a failure refusedByOwner reports drops
// the cached set; any other keeps it, stamps the attempt so forced refetches
// stay throttled, and serves it while it is within maxJWKSStaleness of its
// TTL. Logs carry the error class only above debug.
func (f *jwksFetcher) unavailable(location string, cause error, fetched bool) (*jose.JSONWebKeySet, error) {
	now := f.now()

	f.mu.Lock()
	e := f.cache[location]

	if refusedByOwner(cause) {
		delete(f.cache, location)

		e = nil
	}

	if e != nil && fetched {
		e.attemptedAt = now
	}

	var stale *jose.JSONWebKeySet
	if e != nil && now.Before(e.expires.Add(maxJWKSStaleness)) {
		stale = e.set
	}
	f.mu.Unlock()

	attrs := []any{slog.String("url", location), slog.String("reason", fetchErrorClass(cause))}
	f.log.Debug("mcpauth: jwks fetch failed detail", slog.String("url", location), slog.Any("error", cause))

	result := jwksResultError
	if stale != nil {
		result = jwksResultStale

		f.log.Warn("mcpauth: jwks fetch failed, serving cached keys", attrs...)
	} else {
		f.log.Warn("mcpauth: jwks fetch failed", attrs...)
	}

	if fetched {
		f.metrics.KeySetFetch(result)
	}

	if stale != nil {
		return stale, nil
	}

	return nil, errKeysUnavailable.WithWrap(cause)
}

// store caches set until expires, records attemptedAt, and evicts the oldest
// entries beyond maxJWKSCacheEntries.
func (f *jwksFetcher) store(location string, set *jose.JSONWebKeySet, expires, attemptedAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.seq++
	f.cache[location] = &jwksEntry{set: set, expires: expires, attemptedAt: attemptedAt, seq: f.seq}

	for len(f.cache) > maxJWKSCacheEntries {
		oldest, oldestSeq := "", ^uint64(0)

		for k, v := range f.cache {
			if v.seq < oldestSeq {
				oldest, oldestSeq = k, v.seq
			}
		}

		delete(f.cache, oldest)
	}
}

// fetch downloads and validates the key set at location. It returns the set
// and how long it may be cached: Cache-Control within minJWKSCacheTTL and
// maxJWKSCacheTTL.
func (f *jwksFetcher) fetch(ctx context.Context, location string) (*jose.JSONWebKeySet, time.Duration, error) {
	body, header, err := f.guard.get(ctx, location, maxJWKSBytes, mediaTypeJSON, mediaTypeJWKSet)
	if err != nil {
		return nil, 0, err
	}

	set, err := parseKeySet(body)
	if err != nil {
		// The owner answered 200 with a set this server refuses: final.
		return nil, 0, &documentError{class: docClassInvalidKeys, err: err}
	}

	return set, max(cacheTTL(header.Get("Cache-Control"), maxJWKSCacheTTL), minJWKSCacheTTL), nil
}
