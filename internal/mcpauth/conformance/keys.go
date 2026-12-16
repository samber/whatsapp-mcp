package conformance

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

const (
	// rsaExponent is the usual public exponent of the synthetic RSA keys.
	rsaExponent = 65537
	// rsaWeakBits and rsaTooShortBits fall below the 2048-bit floor.
	rsaWeakBits     = 1024
	rsaTooShortBits = 2047
	// rsaShortestBits and rsaLongestBits are the bounds the standard accepts.
	rsaShortestBits = rsaTestBits
	rsaLongestBits  = 4096
	// rsaTooLongBits is past the 4096-bit ceiling.
	rsaTooLongBits = 4097
	// maxKeysPerSet is the most keys a client's set may hold.
	maxKeysPerSet = 20
	// jwksPath is where a case publishes a key set.
	jwksPath = "/jwks.json"
	// useSignature and useEncryption are the JWK use values; only the first signs.
	useSignature  = "sig"
	useEncryption = "enc"
	// rotatedKeyID names the key a client rotates to; unknownKeyID names none.
	rotatedKeyID = "k2"
	unknownKeyID = "k3"
	// kidRefetchMinimum is how long a key set URL waits between forced refetches.
	kidRefetchMinimum = time.Minute
)

// jwk encodes key as a JWK named testKeyID with use, which "" leaves out.
func jwk(t *testing.T, key any, use string) map[string]any {
	t.Helper()

	raw, err := json.Marshal(jose.JSONWebKey{Key: key, KeyID: testKeyID, Use: use})
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode key: %v", err)
	}

	return m
}

// syntheticRSAKey is the JWK of an RSA public key of exactly bits bits. Its
// modulus is random, not a product of primes: key rules read the size only,
// and no case signs with it.
func syntheticRSAKey(t *testing.T, bits int) map[string]any {
	t.Helper()

	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), uint(bits-1)))
	if err != nil {
		t.Fatalf("random modulus: %v", err)
	}

	n.SetBit(n, bits-1, 1).SetBit(n, 0, 1)

	return jwk(t, &rsa.PublicKey{N: n, E: rsaExponent}, useSignature)
}

// curveKey is the JWK of a fresh EC public key on curve.
func curveKey(t *testing.T, curve elliptic.Curve) map[string]any {
	t.Helper()

	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	return jwk(t, &key.PublicKey, useSignature)
}

// keysOf is the JWK Set of keys.
func keysOf(keys ...map[string]any) map[string]any {
	set := make([]any, 0, len(keys))
	for _, k := range keys {
		set = append(set, k)
	}

	return map[string]any{fieldKeys: set}
}

// wantKeySet registers a private_key_jwt client with jwks and publishes a
// document declaring it under name. When accepted, both resolve as
// private_key_jwt clients; otherwise the registration answers
// invalid_client_metadata and the document is refused as invalid_keys.
func (env *documentEnv) wantKeySet(t *testing.T, name string, jwks map[string]any, accepted bool) {
	t.Helper()

	r := register(t, env.srv, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect}, fieldAuthMethod: methodPrivateKeyJW, fieldJWKS: jwks,
	})
	id := env.publish(t, "/"+name+".json", map[string]any{fieldAuthMethod: methodPrivateKeyJW, fieldJWKS: jwks})

	if !accepted {
		wantError(t, r, errInvalidClientMetadata)
		env.wantRefusedDocument(t, id, reasonInvalidKeys)

		return
	}

	wantStatus(t, r, http.StatusCreated)

	registered, _ := r.doc[fieldClientID].(string)
	for _, c := range []string{registered, id} {
		wantInvalidClient(t, env.token(t, c, nil), hintNeedsAssertion)
	}
}

func caseKeysWeakRSARefused(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	env.wantKeySet(t, "rsa-1024", keysOf(syntheticRSAKey(t, rsaWeakBits)), false)
	env.wantKeySet(t, "rsa-2047", keysOf(syntheticRSAKey(t, rsaTooShortBits)), false)
	env.wantKeySet(t, "rsa-2048", keysOf(syntheticRSAKey(t, rsaShortestBits)), true)
}

func caseKeysRSAOver4096Refused(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	env.wantKeySet(t, "rsa-4097", keysOf(syntheticRSAKey(t, rsaTooLongBits)), false)
	env.wantKeySet(t, "rsa-4096", keysOf(syntheticRSAKey(t, rsaLongestBits)), true)
}

func caseKeysNonP256Refused(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	env.wantKeySet(t, "p384", keysOf(curveKey(t, elliptic.P384())), false)
	env.wantKeySet(t, "p521", keysOf(curveKey(t, elliptic.P521())), false)
	env.wantKeySet(t, "p256", keysOf(curveKey(t, elliptic.P256())), true)
}

func caseKeysTooManyRefused(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)

	keys := make([]map[string]any, 0, maxKeysPerSet+1)
	for range maxKeysPerSet {
		keys = append(keys, curveKey(t, elliptic.P256()))
	}

	env.wantKeySet(t, "twenty", keysOf(keys...), true)
	env.wantKeySet(t, "twenty-one", keysOf(append(keys, curveKey(t, elliptic.P256()))...), false)
}

// caseKeysEmptyUseBecomesSig signs with a key whose JWK has no use, at
// registration and in a document; a set whose only key is for encryption
// has no signature key and is refused.
func caseKeysEmptyUseBecomesSig(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	key := newECKey(t)
	noUse := keysOf(jwk(t, key.Public(), ""))

	r := register(t, env.srv, map[string]any{
		fieldRedirectURIs: []string{dcrRedirect}, fieldAuthMethod: methodPrivateKeyJW, fieldJWKS: noUse,
	})
	wantStatus(t, r, http.StatusCreated)

	registered, _ := r.doc[fieldClientID].(string)
	documented := env.publish(t, documentPath, map[string]any{fieldAuthMethod: methodPrivateKeyJW, fieldJWKS: noUse})

	for _, id := range []string{registered, documented} {
		wantAuthenticated(t, env.token(t, id, &keyClient{id: id, key: key, alg: jose.ES256}))
	}

	env.wantKeySet(t, "enc-only", keysOf(jwk(t, key.Public(), useEncryption)), false)
}

// caseKeysUnknownKidRefetchThrottled rotates a client's keys behind its
// jwks_uri: an assertion under a kid the cached set lacks forces a refetch,
// at most once a minute per key set URL.
func caseKeysUnknownKidRefetchThrottled(t *testing.T, f Factory) {
	t.Helper()

	env := newDocumentEnv(t, f)
	key, rotated := newECKey(t), newECKey(t)
	env.host.Set(jwksPath, documentJSON(t, keySet(t, key)))

	id := env.publish(t, documentPath, map[string]any{fieldAuthMethod: methodPrivateKeyJW, fieldJWKSURI: env.host.URL(jwksPath)})
	wantAuthenticated(t, env.token(t, id, &keyClient{id: id, key: key, alg: jose.ES256}))
	wantFetches(t, env.host, 1)

	// The client rotates: its set now holds the new key too.
	env.host.Set(jwksPath, documentJSON(t, keysOf(
		jwk(t, key.Public(), useSignature), withKeyID(jwk(t, rotated.Public(), useSignature), rotatedKeyID))))

	next := &keyClient{id: id, key: rotated, alg: jose.ES256, kid: rotatedKeyID}
	for range 2 {
		wantInvalidClient(t, env.token(t, id, next), "")
		wantFetches(t, env.host, 1)
	}

	env.clock.advance(kidRefetchMinimum)
	wantAuthenticated(t, env.token(t, id, next))
	wantFetches(t, env.host, 2)

	wantInvalidClient(t, env.token(t, id, &keyClient{id: id, key: rotated, alg: jose.ES256, kid: unknownKeyID}), "")
	wantFetches(t, env.host, 2)
}

// withKeyID renames a JWK.
func withKeyID(key map[string]any, kid string) map[string]any {
	key["kid"] = kid

	return key
}

// wantFetches asserts how often the key set was fetched so far.
func wantFetches(t *testing.T, host *ClientHost, want int) {
	t.Helper()

	if n := host.Hits(jwksPath); n != want {
		t.Fatalf("key set fetched %d times, want %d", n, want)
	}
}
