package mcpauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // x5t is a SHA-1 certificate thumbprint by definition (RFC 7517 section 4.8).
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

const (
	// rsaExponent is the public exponent every real RSA key uses.
	rsaExponent = 65537
	// useEnc is the JWK use of an encryption key, which key sets drop.
	useEnc = "enc"
)

// ecJWK returns a fresh public P-256 key, the cheapest valid client key.
func ecJWK(t *testing.T) jose.JSONWebKey {
	t.Helper()

	return curveJWK(t, elliptic.P256())
}

func curveJWK(t *testing.T, curve elliptic.Curve) jose.JSONWebKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}

	return jose.JSONWebKey{Key: &key.PublicKey, KeyID: "ec-" + curve.Params().Name}
}

// syntheticRSAJWK returns a public RSA key whose modulus has exactly bits
// bits. It verifies nothing, which is all the strength rules look at, and it
// avoids generating large keys in tests.
func syntheticRSAJWK(bits int) jose.JSONWebKey {
	n := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
	n.SetBit(n, 0, 1)

	return jose.JSONWebKey{Key: &rsa.PublicKey{N: n, E: rsaExponent}, KeyID: "rsa-" + strconv.Itoa(bits)}
}

func mustKeySetJSON(t *testing.T, keys ...jose.JSONWebKey) json.RawMessage {
	t.Helper()

	b, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		t.Fatalf("marshal key set: %v", err)
	}

	return b
}

func TestKeys_WeakRSARefused(t *testing.T) {
	t.Parallel()

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{syntheticRSAJWK(1024)}}); err == nil {
		t.Fatal("1024-bit RSA key accepted")
	}

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{syntheticRSAJWK(2047)}}); err == nil {
		t.Fatal("2047-bit RSA key accepted")
	}
}

func TestKeys_RSABounds(t *testing.T) {
	t.Parallel()

	for _, bits := range []int{2048, 3072, 4096} {
		if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{syntheticRSAJWK(bits)}}); err != nil {
			t.Errorf("%d-bit RSA key refused: %v", bits, err)
		}
	}

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{syntheticRSAJWK(4097)}}); err == nil {
		t.Error("4097-bit RSA key accepted")
	}
}

func TestKeys_NonP256Refused(t *testing.T) {
	t.Parallel()

	for _, curve := range []elliptic.Curve{elliptic.P384(), elliptic.P521()} {
		if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{curveJWK(t, curve)}}); err == nil {
			t.Errorf("%s key accepted", curve.Params().Name)
		}
	}

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{ecJWK(t)}}); err != nil {
		t.Errorf("P-256 key refused: %v", err)
	}
}

func TestKeys_TooManyRefused(t *testing.T) {
	t.Parallel()

	keys := make([]jose.JSONWebKey, 0, maxJWKSKeys+1)
	for range maxJWKSKeys {
		keys = append(keys, ecJWK(t))
	}

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: keys}); err != nil {
		t.Fatalf("%d keys refused: %v", len(keys), err)
	}

	keys = append(keys, ecJWK(t))
	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: keys}); err == nil {
		t.Fatalf("%d keys accepted", len(keys))
	}
}

func TestKeys_EmptyUseBecomesSig(t *testing.T) {
	t.Parallel()

	noUse := ecJWK(t)
	sig := ecJWK(t)
	sig.Use = useSig
	enc := ecJWK(t)
	enc.Use = useEnc
	otherAlg := syntheticRSAJWK(2048)
	otherAlg.Algorithm = "RS512"

	set := &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{noUse, sig, enc, otherAlg}}
	if err := ValidateKeySet(set); err != nil {
		t.Fatalf("ValidateKeySet: %v", err)
	}

	if len(set.Keys) != 2 {
		t.Fatalf("kept %d keys, want the 2 signature keys", len(set.Keys))
	}

	for _, k := range set.Keys {
		if k.Use != useSig {
			t.Errorf("key %s has use %q, want %q", k.KeyID, k.Use, useSig)
		}
	}

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{enc}}); err == nil {
		t.Fatal("a set with no signature key accepted")
	}
}

func TestKeys_UnusableSetsRefused(t *testing.T) {
	t.Parallel()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tests := map[string]*jose.JSONWebKeySet{
		"nil set":       nil,
		"empty set":     {},
		"private key":   {Keys: []jose.JSONWebKey{{Key: priv}}},
		"symmetric key": {Keys: []jose.JSONWebKey{{Key: []byte("0123456789abcdef0123456789abcdef")}}},
		"invalid key":   {Keys: []jose.JSONWebKey{{Key: &rsa.PublicKey{}}}},
		// A weak key meant for encryption is dropped, not refused, but leaves nothing.
		"weak enc only": {Keys: []jose.JSONWebKey{{Key: syntheticRSAJWK(1024).Key, Use: useEnc}}},
	}

	for name, set := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if err := ValidateKeySet(set); err == nil {
				t.Fatal("ValidateKeySet accepted the set")
			}
		})
	}
}

// certificateFields are the JWK members that carry or name an X.509
// certificate (RFC 7517 section 4.6 to 4.9).
var certificateFields = []string{"x5c", "x5u", "x5t", "x5t#S256"}

// certifiedJWK returns a public P-256 key that fills every certificate
// field with a self-signed certificate of its own, as a client might
// publish it.
func certifiedJWK(t *testing.T) jose.JSONWebKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: testNow, NotAfter: testNow.Add(time.Hour)}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}

	certURL, err := url.Parse("https://client.example.com/cert.pem")
	if err != nil {
		t.Fatalf("parse x5u: %v", err)
	}

	thumbSHA1 := sha1.Sum(der) //nolint:gosec // x5t is a SHA-1 certificate thumbprint by definition (RFC 7517 section 4.8).
	thumbSHA256 := sha256.Sum256(der)

	return jose.JSONWebKey{
		Key: &key.PublicKey, KeyID: "certified",
		Certificates: []*x509.Certificate{cert}, CertificatesURL: certURL,
		CertificateThumbprintSHA1: thumbSHA1[:], CertificateThumbprintSHA256: thumbSHA256[:],
	}
}

// TestKeys_CertificateFieldsDropped pins that a normalized key keeps no
// certificate field: none is used to verify an assertion, and a chain would
// only grow the stored set.
func TestKeys_CertificateFieldsDropped(t *testing.T) {
	t.Parallel()

	raw := mustKeySetJSON(t, certifiedJWK(t))
	for _, field := range certificateFields {
		if !strings.Contains(string(raw), `"`+field+`"`) {
			t.Fatalf("fixture lacks %s: %s", field, raw)
		}
	}

	set, err := parseKeySet(raw)
	if err != nil {
		t.Fatalf("parseKeySet: %v", err)
	}

	k := set.Keys[0]
	if k.Certificates != nil || k.CertificatesURL != nil || k.CertificateThumbprintSHA1 != nil || k.CertificateThumbprintSHA256 != nil {
		t.Fatalf("normalized key keeps certificate fields: %+v", k)
	}

	out, err := json.Marshal(set)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	for _, field := range certificateFields {
		if strings.Contains(string(out), `"`+field+`"`) {
			t.Errorf("normalized set carries %s: %s", field, out)
		}
	}
}

// TestKeys_LongKeyIDRefused pins the kid bound: a set holding a longer kid
// is refused, whether that key would be kept or dropped.
func TestKeys_LongKeyIDRefused(t *testing.T) {
	t.Parallel()

	atMax := ecJWK(t)
	atMax.KeyID = strings.Repeat("k", maxKeyIDBytes)

	if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{atMax}}); err != nil {
		t.Fatalf("kid of %d bytes refused: %v", maxKeyIDBytes, err)
	}

	for _, use := range []string{useSig, useEnc} {
		long := ecJWK(t)
		long.KeyID = strings.Repeat("k", maxKeyIDBytes+1)
		long.Use = use

		if err := ValidateKeySet(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{ecJWK(t), long}}); err == nil {
			t.Errorf("use %s: kid of %d bytes accepted", use, maxKeyIDBytes+1)
		}
	}
}

// TestJWKSFetcher_NormalizesFetchedSet pins that a set fetched from a
// jwks_uri gets the certificate drop and the kid bound too.
func TestJWKSFetcher_NormalizesFetchedSet(t *testing.T) {
	t.Parallel()

	resolve := func(t *testing.T, set []byte) (*jose.JSONWebKeySet, error) {
		t.Helper()

		clock := newMutableClock()
		th := newTestHost(t, serveKeySet(set, ""))
		fetcher := newJWKSFetcher(th.guard(clock.now), slog.New(slog.DiscardHandler), newCountingMetrics(), clock.now)

		return fetcher.Resolve(t.Context(), th.srv.URL+"/jwks.json", false)
	}

	set, err := resolve(t, mustKeySetJSON(t, certifiedJWK(t)))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if k := set.Keys[0]; k.Certificates != nil || k.CertificatesURL != nil || k.CertificateThumbprintSHA1 != nil || k.CertificateThumbprintSHA256 != nil {
		t.Fatalf("fetched key keeps certificate fields: %+v", k)
	}

	long := ecJWK(t)
	long.KeyID = strings.Repeat("k", maxKeyIDBytes+1)

	if _, err := resolve(t, mustKeySetJSON(t, long)); err == nil {
		t.Fatal("fetched set with a long kid accepted")
	}
}

func TestParseKeySet_ErrorQuotesNothing(t *testing.T) {
	t.Parallel()

	const marker = "quoted-marker"

	_, err := parseKeySet([]byte(`{"keys":[{"kty":"` + marker + `"}]}`))
	if err == nil {
		t.Fatal("parseKeySet accepted an unknown kty")
	}

	if got := err.Error(); strings.Contains(got, marker) {
		t.Fatalf("error %q quotes the document", got)
	}
}

// countingMetrics records how often each metric fired, by label.
type countingMetrics struct {
	mu     sync.Mutex
	counts map[string]int
}

func newCountingMetrics() *countingMetrics { return &countingMetrics{counts: map[string]int{}} }

func (m *countingMetrics) add(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.counts[key]++
}

func (m *countingMetrics) count(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.counts[key]
}

func (m *countingMetrics) ClientAuth(r string)      { m.add("client_auth/" + r) }
func (m *countingMetrics) KeySetFetch(r string)     { m.add("key_set_fetch/" + r) }
func (m *countingMetrics) DocumentRefused(r string) { m.add("document_refused/" + r) }
func (m *countingMetrics) Grant(kind string)        { m.add("grant/" + kind) }

// keyHost serves one key set whose answer a test changes between calls.
type keyHost struct {
	*testHost

	clock   *mutableClock
	metrics *countingMetrics
	fetcher *jwksFetcher
	url     string
}

func newKeyHost(t *testing.T, cacheControl string) *keyHost {
	t.Helper()

	set := mustKeySetJSON(t, ecJWK(t))
	kh := &keyHost{clock: newMutableClock(), metrics: newCountingMetrics()}
	kh.testHost = newTestHost(t, serveKeySet(set, cacheControl))
	kh.fetcher = newJWKSFetcher(kh.guard(kh.clock.now), slog.New(slog.DiscardHandler), kh.metrics, kh.clock.now)
	kh.url = kh.srv.URL + "/jwks.json"

	return kh
}

func serveKeySet(set []byte, cacheControl string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaTypeJWKSet)

		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}

		_, _ = w.Write(set)
	}
}

// resolve calls Resolve and reports the host's request count after it.
func (kh *keyHost) resolve(t *testing.T, forced bool) (*jose.JSONWebKeySet, int64, error) {
	t.Helper()

	set, err := kh.fetcher.Resolve(t.Context(), kh.url, forced)

	return set, kh.hits.Load(), err
}

func TestKeys_UnknownKidRefetchThrottled(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "")

	// fosite looks a kid up with the cache, then forces a refetch when it is
	// unknown. Two unknown kids within a minute: one fetch in all.
	for i := range 2 {
		if _, hits, err := kh.resolve(t, false); err != nil || hits != 1 {
			t.Fatalf("kid %d lookup: err %v, %d fetches, want 1", i, err, hits)
		}

		if _, hits, err := kh.resolve(t, true); err != nil || hits != 1 {
			t.Fatalf("kid %d forced: err %v, %d fetches, want 1", i, err, hits)
		}
	}

	if got := kh.metrics.count("key_set_fetch/" + jwksResultThrottled); got != 2 {
		t.Errorf("throttled count = %d, want 2", got)
	}

	kh.clock.advance(minJWKSRefetchInterval)

	if _, hits, err := kh.resolve(t, false); err != nil || hits != 1 {
		t.Fatalf("plain lookup after a minute: err %v, %d fetches, want the cached set", err, hits)
	}

	if _, hits, err := kh.resolve(t, true); err != nil || hits != 2 {
		t.Fatalf("forced after a minute: err %v, %d fetches, want 2", err, hits)
	}
}

func TestKeys_UnknownKidRefetchThrottledAfterFailure(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "max-age=600")
	if _, _, err := kh.resolve(t, false); err != nil {
		t.Fatalf("first lookup: %v", err)
	}

	// The cached set is fresh and its last fetch is over a minute old; the
	// host now fails. Two unknown kids within a minute: one fetch attempt.
	kh.clock.advance(2 * minJWKSRefetchInterval)
	kh.set(writeStatus(http.StatusServiceUnavailable))

	for i := range 2 {
		if _, hits, err := kh.resolve(t, true); err != nil || hits != 2 {
			t.Fatalf("forced lookup %d: err %v, %d fetches, want the cached set after 2", i, err, hits)
		}
	}

	kh.clock.advance(minJWKSRefetchInterval)

	if _, hits, err := kh.resolve(t, true); err != nil || hits != 3 {
		t.Fatalf("forced after a minute: err %v, %d fetches, want 3", err, hits)
	}
}

func TestJWKSFetcher_CacheFollowsCacheControl(t *testing.T) {
	t.Parallel()

	tests := []struct {
		cacheControl string
		ttl          time.Duration
	}{
		{"max-age=60", minJWKSCacheTTL},
		{"max-age=1800", 30 * time.Minute},
		{"", defaultCacheTTL},
		{"max-age=172800", maxJWKSCacheTTL},
	}

	for _, tt := range tests {
		t.Run(tt.cacheControl, func(t *testing.T) {
			t.Parallel()

			kh := newKeyHost(t, tt.cacheControl)

			if _, hits, err := kh.resolve(t, false); err != nil || hits != 1 {
				t.Fatalf("first lookup: err %v, %d fetches", err, hits)
			}

			kh.clock.advance(tt.ttl - time.Second)

			if _, hits, _ := kh.resolve(t, false); hits != 1 {
				t.Fatalf("before %v: %d fetches, want the cached set", tt.ttl, hits)
			}

			kh.clock.advance(time.Second)

			if _, hits, _ := kh.resolve(t, false); hits != 2 {
				t.Fatalf("at %v: %d fetches, want a refetch", tt.ttl, hits)
			}
		})
	}
}

func TestJWKSFetcher_StaleOnTransientOnly(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "max-age=300")

	first, _, err := kh.resolve(t, false)
	if err != nil {
		t.Fatalf("first lookup: %v", err)
	}

	kh.set(writeStatus(http.StatusServiceUnavailable))
	kh.clock.advance(minJWKSCacheTTL + maxJWKSStaleness - time.Second)

	set, hits, err := kh.resolve(t, false)
	if err != nil || hits != 2 || set != first {
		t.Fatalf("during an outage: set %v, err %v, %d fetches; want the cached set after a refetch", set, err, hits)
	}

	if got := kh.metrics.count("key_set_fetch/" + jwksResultStale); got != 1 {
		t.Errorf("stale count = %d, want 1", got)
	}

	kh.clock.advance(time.Second)

	if _, _, err := kh.resolve(t, false); err == nil {
		t.Fatal("a set past its staleness window was served")
	}
}

func TestJWKSFetcher_DefinitiveAnswerDropsCache(t *testing.T) {
	t.Parallel()

	tests := map[string]http.HandlerFunc{
		"404":               writeStatus(http.StatusNotFound),
		"410":               writeStatus(http.StatusGone),
		"400":               writeStatus(http.StatusBadRequest),
		"refused key set":   writeBody(mediaTypeJSON, `{"keys":[]}`),
		"wrong media type":  writeBody("text/plain", `{"keys":[]}`),
		"invalid JSON body": writeBody(mediaTypeJSON, `{"keys":`),
	}

	for name, answer := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			kh := newKeyHost(t, "max-age=300")
			if _, _, err := kh.resolve(t, false); err != nil {
				t.Fatalf("first lookup: %v", err)
			}

			kh.set(answer)
			kh.clock.advance(minJWKSCacheTTL)

			if _, _, err := kh.resolve(t, false); err == nil {
				t.Fatal("lookup succeeded after a final answer")
			}

			// An outage now has no cached set left to fall back on.
			kh.set(writeStatus(http.StatusServiceUnavailable))

			if _, _, err := kh.resolve(t, false); err == nil {
				t.Fatal("a dropped set was served during a later outage")
			}
		})
	}
}

func TestJWKSFetcher_ForbiddenAddressDropsCache(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "")
	if _, _, err := kh.resolve(t, false); err != nil {
		t.Fatalf("first lookup: %v", err)
	}

	if _, err := kh.fetcher.unavailable(kh.url, fmt.Errorf("dial: %w", errForbiddenAddress), true); err == nil {
		t.Fatal("unavailable served a set after a forbidden address")
	}

	kh.fetcher.mu.Lock()
	_, cached := kh.fetcher.cache[kh.url]
	kh.fetcher.mu.Unlock()

	if cached {
		t.Fatal("the cached set survived a forbidden address")
	}
}

func TestJWKSFetcher_StrictGuardRefusesLoopback(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "")
	strict := newJWKSFetcher(newGuardedClient(guardOptions{rootCAs: kh.roots()}, kh.clock.now),
		slog.New(slog.DiscardHandler), kh.metrics, kh.clock.now)

	if _, err := strict.Resolve(t.Context(), kh.url, false); err == nil {
		t.Fatal("a loopback key set was fetched without the test flag")
	}

	if n := kh.hits.Load(); n != 0 {
		t.Fatalf("host saw %d requests, want 0", n)
	}
}

func TestJWKSFetcher_RefusesBadURI(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "")

	for _, uri := range []string{"http://127.0.0.1/jwks.json", "https://127.0.0.1/jwks.json#x", "https://u@127.0.0.1/jwks.json"} {
		if _, err := kh.fetcher.Resolve(t.Context(), uri, false); err == nil {
			t.Errorf("Resolve(%q) succeeded", uri)
		}
	}

	if n := kh.hits.Load(); n != 0 {
		t.Fatalf("host saw %d requests, want 0", n)
	}
}

func TestJWKSFetcher_CacheBounded(t *testing.T) {
	t.Parallel()

	kh := newKeyHost(t, "")
	set := &jose.JSONWebKeySet{}
	expires := kh.clock.now().Add(time.Hour)

	for i := range maxJWKSCacheEntries + 1 {
		kh.fetcher.store("https://keys.example.com/"+strconv.Itoa(i), set, expires, kh.clock.now())
	}

	kh.fetcher.mu.Lock()
	defer kh.fetcher.mu.Unlock()

	if n := len(kh.fetcher.cache); n != maxJWKSCacheEntries {
		t.Fatalf("cache holds %d entries, want %d", n, maxJWKSCacheEntries)
	}

	if _, ok := kh.fetcher.cache["https://keys.example.com/0"]; ok {
		t.Fatal("the oldest entry was kept")
	}
}
