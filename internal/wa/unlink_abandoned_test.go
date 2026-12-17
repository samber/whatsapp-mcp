package wa

import (
	"context"
	"testing"
	"time"

	"github.com/ory/fosite"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const abandonedGrace = 15 * time.Minute

// grantTokenOf stores a live access token of clientID for userID.
func grantTokenOf(t *testing.T, st *store.Store, userID, clientID string) {
	t.Helper()

	req := fosite.NewRequest()
	req.ID = "req-" + userID + "-" + clientID
	req.Client = &mcpauth.Client{ID: clientID}
	sess := &fosite.DefaultSession{Subject: userID}
	sess.SetExpiresAt(fosite.AccessToken, time.Now().Add(time.Hour))
	req.Session = sess

	if err := st.AuthStore(nil).CreateAccessTokenSession(context.Background(), "sig-"+req.ID, req); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}
}

// TestManager_UnlinkIfAbandonedKeepsAUserAnotherClientHolds: the end of one
// client with another still holding a live token logs nothing out and deletes
// nothing.
func TestManager_UnlinkIfAbandonedKeepsAUserAnotherClientHolds(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = connectedOnConnect
	userID, dev := f.linkUser(t, "0001")
	grantTokenOf(t, f.st, userID, "client-claude")
	grantTokenOf(t, f.st, userID, "client-chatgpt")

	res, unlinked, err := f.m.UnlinkIfAbandoned(context.Background(), userID, "client-claude", abandonedGrace)
	if err != nil || unlinked || res.DeviceLoggedOut {
		t.Fatalf("UnlinkIfAbandoned = %+v, %v, %v; want kept", res, unlinked, err)
	}

	if _, err := f.st.Device(context.Background(), userID); err != nil {
		t.Errorf("device row after a kept user: %v", err)
	}

	if d, err := f.wrapped.GetDevice(context.Background(), dev); err != nil || d == nil {
		t.Errorf("whatsmeow device = %v, %v; want kept", d, err)
	}
}

// TestManager_UnlinkIfAbandonedUnlinksTheLastClient: the end of the only
// client unlinks as the unlink tool does: the device is logged out and the
// user's rows and device rows are gone.
func TestManager_UnlinkIfAbandonedUnlinksTheLastClient(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = connectedOnConnect
	userID, dev := f.linkUser(t, "0001")
	grantTokenOf(t, f.st, userID, "client-claude")

	res, unlinked, err := f.m.UnlinkIfAbandoned(context.Background(), userID, "client-claude", abandonedGrace)
	if err != nil || !unlinked || !res.DeviceLoggedOut {
		t.Fatalf("UnlinkIfAbandoned = %+v, %v, %v; want unlinked and logged out", res, unlinked, err)
	}

	if c := f.lastClient(t); c.Count(watest.CallLogout) != 1 {
		t.Errorf("calls %v, want one Logout", c.Calls())
	}

	checkUserAndDeviceGone(t, f, userID, dev)
}

// TestManager_UnlinkIfAbandonedUnknownUser: an already deleted user (two
// clients ended together) is neither an error nor an unlink.
func TestManager_UnlinkIfAbandonedUnknownUser(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)

	if _, unlinked, err := f.m.UnlinkIfAbandoned(context.Background(), "nobody", "client-claude", abandonedGrace); err != nil || unlinked {
		t.Fatalf("UnlinkIfAbandoned(unknown) = %v, %v; want false, nil", unlinked, err)
	}
}
