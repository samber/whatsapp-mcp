package mcpauth

import (
	"context"
	"testing"
	"time"

	"github.com/ory/fosite"
)

const (
	testClientC = "https://c.example.com/client.json"
	testClientD = "https://d.example.com/client.json"
	testClientE = "https://e.example.com/client.json"
)

// storeToken stores req under (kind, signature) through the fosite entry
// point of that kind, at the store clock.
func storeToken(t *testing.T, s *Store, kind, signature string, req fosite.Requester) {
	t.Helper()

	ctx := context.Background()

	var err error

	switch kind {
	case kindAccess:
		err = s.CreateAccessTokenSession(ctx, signature, req)
	case kindRefresh:
		err = s.CreateRefreshTokenSession(ctx, signature, "", req)
	case kindCode:
		err = s.CreateAuthorizeCodeSession(ctx, signature, req)
	case kindPKCE:
		err = s.CreatePKCERequestSession(ctx, signature, req)
	default:
		t.Fatalf("unknown token kind %q", kind)
	}

	if err != nil {
		t.Fatalf("store %s token %s: %v", kind, signature, err)
	}
}

// wantUserClients fails unless got lists want, in order, with equal instants.
func wantUserClients(t *testing.T, got, want []UserClient) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("UserClients = %+v, want %+v", got, want)
	}

	for i := range want {
		g, w := got[i], want[i]
		if g.ID != w.ID || g.Name != w.Name || !g.FirstUsed.Equal(w.FirstUsed) || !g.LastUsed.Equal(w.LastUsed) {
			t.Fatalf("UserClients[%d] = %+v, want %+v (all: %+v)", i, g, w, got)
		}
	}
}

// TestUserClients_LiveTokensOnly pins which rows a dashboard counts: the
// user's active, unexpired access and refresh tokens. Each excluded row sits
// on client A after its live tokens, so counting it would move A's LastUsed.
func TestUserClients_LiveTokensOnly(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	ctx := context.Background()

	for _, id := range []string{testClientA, testClientB, testClientC, testClientD, testClientE} {
		saveClient(t, s, id)
	}

	at := func(sec int) time.Time { return testNow.Add(time.Duration(sec) * time.Second) }

	// queryAt is the store clock when the dashboard reads.
	queryAt := at(60)

	clock.t = at(0)
	storeToken(t, s, kindRefresh, "b-r", newRequest("req-b", testClientB, "u1"))

	// C is stored before A at the same second: the tie goes by id.
	clock.t = at(10)
	storeToken(t, s, kindAccess, "c-a", newRequest("req-c", testClientC, "u1"))
	storeToken(t, s, kindAccess, "a-a1", newRequest("req-a1", testClientA, "u1"))

	clock.t = at(20)
	storeToken(t, s, kindRefresh, "a-r2", newRequest("req-a2", testClientA, "u1"))

	clock.t = at(30)
	storeToken(t, s, kindAccess, "a-other-user", newRequest("req-u2", testClientA, "u2"))
	storeToken(t, s, kindRefresh, "a-revoked", newRequest("req-a3", testClientA, "u1"))

	if err := s.RevokeRefreshToken(ctx, "req-a3"); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}

	storeToken(t, s, kindCode, "a-code", newRequest("req-a4", testClientA, "u1"))
	storeToken(t, s, kindPKCE, "a-pkce", newRequest("req-a4", testClientA, "u1"))

	expired := newRequest("req-a5", testClientA, "u1")
	expired.Session.SetExpiresAt(fosite.AccessToken, queryAt.Add(-time.Second))
	storeToken(t, s, kindAccess, "a-expired", expired)

	expiredOnly := newRequest("req-e", testClientE, "u1")
	expiredOnly.Session.SetExpiresAt(fosite.AccessToken, queryAt.Add(-time.Second))
	storeToken(t, s, kindAccess, "e-expired", expiredOnly)

	// A token expiring exactly at the read is still live, as fosite and
	// DeleteExpired read it.
	boundary := newRequest("req-d", testClientD, "u1")
	boundary.Session.SetExpiresAt(fosite.AccessToken, queryAt)
	storeToken(t, s, kindAccess, "d-boundary", boundary)

	clock.t = queryAt

	got, err := s.UserClients(ctx, "u1")
	if err != nil {
		t.Fatalf("UserClients: %v", err)
	}

	wantUserClients(t, got, []UserClient{
		{ID: testClientB, Name: "c", FirstUsed: at(0), LastUsed: at(0)},
		{ID: testClientA, Name: "c", FirstUsed: at(10), LastUsed: at(20)},
		{ID: testClientC, Name: "c", FirstUsed: at(10), LastUsed: at(10)},
		{ID: testClientD, Name: "c", FirstUsed: at(30), LastUsed: at(30)},
	})

	none, err := s.UserClients(ctx, "u-without-tokens")
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("UserClients(no tokens) = %#v, %v; want an empty, non-nil list", none, err)
	}
}

// TestUserClients_NameSanitized pins that the dashboard shows a client's
// self-chosen name with the consent page's display rules: the right-to-left
// override that would draw "fdp.exe" as "exe.pdf" never reaches the page.
func TestUserClients_NameSanitized(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()

	if err := s.SaveClient(ctx, &Client{
		ID: testClientA, Source: ClientSourceCIMD, Name: "Claude\u202efdp.exe",
		RedirectURIs: []string{"https://a.example.com/callback"},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	storeToken(t, s, kindAccess, "a-a", newRequest("req-a", testClientA, "u1"))

	got, err := s.UserClients(ctx, "u1")
	if err != nil {
		t.Fatalf("UserClients: %v", err)
	}

	wantUserClients(t, got, []UserClient{{ID: testClientA, Name: "Claudefdp.exe", FirstUsed: testNow, LastUsed: testNow}})
}

// TestUserClients_ClientRowGone pins that tokens outliving their client row
// (a CIMD document dropped from the cache) still list the client, unnamed.
func TestUserClients_ClientRowGone(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)
	storeToken(t, s, kindAccess, "a-a", newRequest("req-a", testClientA, "u1"))

	if err := s.DeleteCachedDocument(ctx, testClientA); err != nil {
		t.Fatalf("DeleteCachedDocument: %v", err)
	}

	got, err := s.UserClients(ctx, "u1")
	if err != nil {
		t.Fatalf("UserClients: %v", err)
	}

	wantUserClients(t, got, []UserClient{{ID: testClientA, Name: "", FirstUsed: testNow, LastUsed: testNow}})
}

// TestRevokeUserClient_OnlyThatUserAndClient pins that a dashboard revocation
// deletes every row binding the user to the client, a pending code included,
// and nothing else: not another user's tokens of that client, not the user's
// tokens of another client, not the client row. A repeat is a no-op.
func TestRevokeUserClient_OnlyThatUserAndClient(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)
	saveClient(t, s, testClientB)

	issuePair(t, s, newRequest("req-1", testClientA, "u1"), "u1-a-access", "u1-a-refresh")
	storeToken(t, s, kindCode, "u1-a-code", newRequest("req-2", testClientA, "u1"))
	storeToken(t, s, kindAccess, "u1-b-access", newRequest("req-3", testClientB, "u1"))
	storeToken(t, s, kindAccess, "u2-a-access", newRequest("req-4", testClientA, "u2"))

	const rowsOf = `SELECT count(*) FROM auth_tokens WHERE user_id = ? AND client_id = ?`

	for attempt := range 2 {
		if err := s.RevokeUserClient(ctx, "u1", testClientA); err != nil {
			t.Fatalf("RevokeUserClient (call %d): %v", attempt+1, err)
		}

		for _, c := range []struct {
			user, client string
			want         int
		}{
			{"u1", testClientA, 0},
			{"u1", testClientB, 1},
			{"u2", testClientA, 1},
		} {
			if n := count(t, db, rowsOf, c.user, c.client); n != c.want {
				t.Fatalf("call %d: rows of %s on %s = %d, want %d", attempt+1, c.user, c.client, n, c.want)
			}
		}
	}

	if _, err := s.ClientByID(ctx, testClientA); err != nil {
		t.Fatalf("client row after RevokeUserClient: %v", err)
	}

	if err := s.RevokeUserClient(ctx, "u1", "https://unknown.example.com/client.json"); err != nil {
		t.Fatalf("RevokeUserClient(unknown client) = %v, want nil", err)
	}
}
