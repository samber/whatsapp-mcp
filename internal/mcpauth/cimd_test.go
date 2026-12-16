package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestValidateClientIDURL(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"https://client.example.com/client.json":                              true,
		"https://client.example.com:8443/a/b.json":                            true,
		"https://client.example.com/c?x=1":                                    true,
		"http://client.example.com/client.json":                               false,
		"https://client.example.com":                                          false,
		"https://client.example.com/":                                         false,
		"https://client.example.com/a/../b.json":                              false,
		"https://client.example.com/./b.json":                                 false,
		"https://client.example.com/c.json#frag":                              false,
		"https://client.example.com/c.json#":                                  false,
		"https://user@client.example.com/c.json":                              false,
		"https:///c.json":                                                     false,
		"https://clіent.example.com/c.json":                                   false,
		"https://client.example.com/" + strings.Repeat("a", maxClientIDBytes): false,
	}

	for id, ok := range tests {
		if err := validateClientIDURL(id); (err == nil) != ok {
			t.Errorf("validateClientIDURL(%q) = %v, want ok=%v", id, err, ok)
		}
	}
}

func TestValidateDocument(t *testing.T) {
	t.Parallel()

	const id = "https://client.example.com/client.json"

	valid := func() ClientDocument {
		return ClientDocument{ClientID: id, ClientName: "Client", RedirectURIs: []string{"https://client.example.com/cb"}}
	}

	longKid := ecJWK(t)
	longKid.KeyID = strings.Repeat("k", maxKeyIDBytes+1)
	longKidSet := mustKeySetJSON(t, longKid)
	oversizeSet := mustKeySetJSON(t, oversizeKeySet(t)...)

	manyURIs := make([]string, maxRedirectURIs+1)
	for i := range manyURIs {
		manyURIs[i] = "https://client.example.com/cb" + strconv.Itoa(i)
	}

	tests := map[string]struct {
		edit  func(*ClientDocument)
		class string
	}{
		"client_id mismatch": {func(d *ClientDocument) { d.ClientID = "https://other.example.com/client.json" }, docClassClientIDMismatch},
		"name too long":      {func(d *ClientDocument) { d.ClientName = strings.Repeat("é", maxClientNameRunes+1) }, docClassInvalidMetadata},
		"no redirect URI":    {func(d *ClientDocument) { d.RedirectURIs = nil }, docClassInvalidMetadata},
		"too many URIs":      {func(d *ClientDocument) { d.RedirectURIs = manyURIs }, docClassInvalidMetadata},
		"redirect too long": {func(d *ClientDocument) {
			d.RedirectURIs = []string{"https://c.example.com/" + strings.Repeat("a", maxRedirectURIBytes)}
		}, docClassInvalidMetadata},
		"relative redirect": {func(d *ClientDocument) { d.RedirectURIs = []string{"/cb"} }, docClassInvalidMetadata},
		"redirect fragment": {func(d *ClientDocument) { d.RedirectURIs = []string{"https://client.example.com/cb#x"} }, docClassInvalidMetadata},
		// The registration rules of DCR apply to documents too.
		"javascript redirect":  {func(d *ClientDocument) { d.RedirectURIs = []string{"javascript://x/%0aalert(1)"} }, docClassInvalidMetadata},
		"search-ms redirect":   {func(d *ClientDocument) { d.RedirectURIs = []string{"search-ms://query"} }, docClassInvalidMetadata},
		"non-ASCII host":       {func(d *ClientDocument) { d.RedirectURIs = []string{"https://bücher.example/cb"} }, docClassInvalidMetadata},
		"http off loopback":    {func(d *ClientDocument) { d.RedirectURIs = []string{"http://client.example.com/cb"} }, docClassInvalidMetadata},
		"userinfo redirect":    {func(d *ClientDocument) { d.RedirectURIs = []string{"https://u:p@client.example.com/cb"} }, docClassInvalidMetadata},
		"dotless private-use":  {func(d *ClientDocument) { d.RedirectURIs = []string{"cursor://anysphere.cursor-mcp/oauth/callback"} }, ""},
		"loopback with a port": {func(d *ClientDocument) { d.RedirectURIs = []string{"http://localhost:8080/cb"} }, ""},
		"secret auth method":   {func(d *ClientDocument) { d.TokenEndpointAuthMethod = secretBasic }, docClassAuthMethod},
		"key-less pk jwt":      {func(d *ClientDocument) { d.TokenEndpointAuthMethod = AuthMethodPrivateKeyJWT }, docClassInvalidKeys},
		"name at the maximum":  {func(d *ClientDocument) { d.ClientName = strings.Repeat("é", maxClientNameRunes) }, ""},
		"long inline kid": {func(d *ClientDocument) {
			d.TokenEndpointAuthMethod, d.JWKS = AuthMethodPrivateKeyJWT, longKidSet
		}, docClassInvalidKeys},
		"oversize inline jwks": {func(d *ClientDocument) {
			d.TokenEndpointAuthMethod, d.JWKS = AuthMethodPrivateKeyJWT, oversizeSet
		}, docClassInvalidKeys},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			doc := valid()
			tt.edit(&doc)

			_, err := validateDocument(id, &doc, strictLiteralHost)
			if tt.class == "" {
				if err != nil {
					t.Fatalf("validateDocument: %v", err)
				}

				return
			}

			if got := fetchErrorClass(err); err == nil || got != tt.class {
				t.Fatalf("err = %v (class %q), want class %q", err, got, tt.class)
			}
		})
	}
}

func newTestCIMDFetcher(th *testHost, clock *mutableClock) *cimdFetcher {
	return newCIMDFetcher(th.guard(clock.now), clock.now)
}

func TestCIMDFetch_BuildsClient(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, nil)
	id := th.srv.URL + "/client.json"
	th.set(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaTypeJSON)
		w.Header().Set("Cache-Control", "max-age=600")
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": id, "redirect_uris": []string{"http://127.0.0.1/cb"}})
	})

	clock := newMutableClock()

	c, err := newTestCIMDFetcher(th, clock).fetch(t.Context(), id)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	host := strings.TrimPrefix(th.srv.URL, "https://")
	host = host[:strings.LastIndex(host, ":")]

	switch {
	case c.ID != id, c.Source != ClientSourceCIMD, c.AuthMethod != AuthMethodNone:
		t.Fatalf("client = %+v", c)
	case c.Name != host:
		t.Errorf("name = %q, want the host %q when the document has none", c.Name, host)
	case !c.ExpiresAt.Equal(clock.now().Add(10 * time.Minute)):
		t.Errorf("expires = %v, want now + max-age", c.ExpiresAt)
	}
}

func TestCIMDFetch_RefusedContent(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		body  string
		class string
	}{
		"invalid JSON":     {`{"client_id":`, docClassInvalidJSON},
		"not an object":    {`["x"]`, docClassInvalidJSON},
		"id mismatch":      {`{"client_id":"https://other.example.com/c.json","redirect_uris":["https://a.example.com/cb"]}`, docClassClientIDMismatch},
		"no redirect URIs": {`{"client_id":"%ID%"}`, docClassInvalidMetadata},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			th := newTestHost(t, nil)
			id := th.srv.URL + "/client.json"
			th.set(writeBody(mediaTypeJSON, strings.ReplaceAll(tt.body, "%ID%", id)))

			_, err := newTestCIMDFetcher(th, newMutableClock()).fetch(t.Context(), id)

			de, ok := errors.AsType[*documentError](err)
			if !ok || de.class != tt.class {
				t.Fatalf("err = %v, want a documentError of class %q", err, tt.class)
			}
		})
	}
}

func TestCIMDFetch_SizeCap(t *testing.T) {
	t.Parallel()

	th := newTestHost(t, nil)
	id := th.srv.URL + "/client.json"
	pad := strings.Repeat(" ", int(maxDocumentBytes))
	th.set(writeBody(mediaTypeJSON, `{"client_id":"`+id+`","redirect_uris":["https://a.example.com/cb"]}`+pad))

	_, err := newTestCIMDFetcher(th, newMutableClock()).fetch(t.Context(), id)
	if got := fetchErrorClass(err); got != fetchClassTooLarge {
		t.Fatalf("err = %v (class %q), want %q", err, got, fetchClassTooLarge)
	}
}

// TestCIMD_ForbiddenAddressDropsCachedCopy pins that a document host turning
// into a forbidden address fails closed: a rebinding or takeover signal, not
// an outage, so the cached copy goes and the lookup fails.
func TestCIMD_ForbiddenAddressDropsCachedCopy(t *testing.T) {
	t.Parallel()

	// docMarker sits only in the cached document.
	const docMarker = "cached-document-marker-51c2"

	st, _, clock := openTestStore(t)
	th := newTestHost(t, nil)
	id := th.srv.URL + "/client.json"
	th.set(writeBody(mediaTypeJSON, `{"client_id":"`+id+`","client_name":"`+docMarker+`","redirect_uris":["https://a.example.com/cb"]}`))

	var logs bytes.Buffer

	guard := th.guard(clock.now)
	metrics := newCountingMetrics()
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	r := newClientResolver(st, newCIMDFetcher(guard, clock.now), log, metrics, clock.now)

	if _, err := r.GetClient(t.Context(), id); err != nil {
		t.Fatalf("first lookup: %v", err)
	}

	guard.allowAddr = isPublicAddr
	clock.t = clock.t.Add(defaultCacheTTL)

	if c, err := r.GetClient(t.Context(), id); err == nil {
		t.Fatalf("lookup with a forbidden host = %+v, want an error", c)
	}

	if _, err := st.ClientByID(t.Context(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ClientByID: err = %v, want the cached copy dropped", err)
	}

	if n := metrics.count("document_refused/" + fetchClassForbiddenAddress); n != 1 {
		t.Fatalf("forbidden address counted %d times as a refused document, want 1", n)
	}

	out := logs.String()
	if strings.Contains(out, docMarker) {
		t.Fatalf("a record at info or above quotes the document: %s", out)
	}

	if !strings.Contains(out, `"client_id":"`+id+`"`) || !strings.Contains(out, `"reason":"`+fetchClassForbiddenAddress+`"`) {
		t.Fatalf("no record names the client and the class: %s", out)
	}

	if n := th.hits.Load(); n != 1 {
		t.Fatalf("host saw %d requests, want 1", n)
	}
}

// TestRefusedDocuments_RemembersDefinitiveRefusalsOnly pins which fetch
// failures the resolver remembers: the host's final answers and a forbidden
// address, never a passing failure.
func TestRefusedDocuments_RemembersDefinitiveRefusalsOnly(t *testing.T) {
	t.Parallel()

	clock := newMutableClock()
	r := newClientResolver(nil, nil, slog.New(slog.DiscardHandler), noopMetrics{}, clock.now)

	tests := []struct {
		name       string
		err        error
		remembered bool
	}{
		{"404", &fetchStatusError{status: http.StatusNotFound}, true},
		{"410", &fetchStatusError{status: http.StatusGone}, true},
		{"400", &fetchStatusError{status: http.StatusBadRequest}, true},
		{"invalid document", &documentError{class: docClassInvalidMetadata, err: errors.New("no redirect URI")}, true},
		{"invalid keys", &documentError{class: docClassInvalidKeys, err: errInlineKeySetTooLarge}, true},
		{"forbidden address", fmt.Errorf("dial: %w", errForbiddenAddress), true},
		{"503", &fetchStatusError{status: http.StatusServiceUnavailable}, false},
		{"500", &fetchStatusError{status: http.StatusInternalServerError}, false},
		{"429", &fetchStatusError{status: http.StatusTooManyRequests}, false},
		{"spent budget", errFetchBudgetSpent, false},
		{"timeout", fmt.Errorf("fetch: %w", context.DeadlineExceeded), false},
		{"network", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, false},
	}

	for i, tt := range tests {
		id := "https://client.example.com/" + strconv.Itoa(i) + ".json"

		if _, err := r.afterFetchFailure(t.Context(), id, nil, tt.err); err == nil {
			t.Fatalf("%s: lookup succeeded", tt.name)
		}

		if got := r.refused.lookup(id, clock.now()) != nil; got != tt.remembered {
			t.Errorf("%s: remembered = %v, want %v", tt.name, got, tt.remembered)
		}
	}
}

// TestRefusedDocuments_Bounded pins the cap: a full memory drops its expired
// refusals to make room, and keeps nothing new while none has expired.
func TestRefusedDocuments_Bounded(t *testing.T) {
	t.Parallel()

	var m refusedDocuments

	refusal := &fetchStatusError{status: http.StatusNotFound}
	id := func(i int) string { return "https://client.example.com/" + strconv.Itoa(i) + ".json" }
	extra := id(maxRefusedDocuments)

	for i := range maxRefusedDocuments {
		m.remember(id(i), refusal, testNow)
	}

	m.remember(extra, refusal, testNow)

	if m.lookup(extra, testNow) != nil {
		t.Fatal("a refusal was remembered past the cap")
	}

	if m.lookup(id(0), testNow) == nil {
		t.Fatal("a remembered refusal was dropped before it expired")
	}

	later := testNow.Add(refusedDocumentTTL)
	m.remember(extra, refusal, later)

	if m.lookup(extra, later) == nil {
		t.Fatal("a refusal was not remembered once the expired ones made room")
	}

	if n := len(m.entries); n != 1 {
		t.Fatalf("memory holds %d refusals, want only the new one", n)
	}
}
