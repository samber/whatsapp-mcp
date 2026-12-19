package wa

import (
	"context"
	"errors"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

// A re-pairing with no live session (idle disconnect, restart) logs the
// previous device out by connecting it.
func TestManager_AdoptLogsOutIdlePreviousDevice(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = connectedOnConnect
	userID, prev := f.linkUser(t, "0001")
	newer := &watest.Client{}

	if _, err := f.m.adopt(context.Background(), userID, prev.String(), newer); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	if n := f.clientCount(); n != 1 {
		t.Fatalf("built %d clients, want 1 for the previous device", n)
	}

	if c := f.lastClient(t); c.Count(watest.CallConnect) != 1 || c.Count(watest.CallLogout) != 1 {
		t.Errorf("previous device calls %v, want one Connect and one Logout", c.Calls())
	}

	if newer.Count(watest.CallLogout)+newer.Count(watest.CallDisconnect) != 0 {
		t.Errorf("new client calls %v, want it kept", newer.Calls())
	}
}

// A live session already holds the previous device: its own client is logged
// out, and no second connection is opened for it.
func TestManager_AdoptLiveSessionIsNotLoggedOutTwice(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = connectedOnConnect
	userID, prev := f.linkUser(t, "0001")
	older, newer := &watest.Client{}, &watest.Client{}

	if err := f.m.Adopt(context.Background(), userID, older); err != nil {
		t.Fatalf("Adopt older: %v", err)
	}

	if _, err := f.m.adopt(context.Background(), userID, prev.String(), newer); err != nil {
		t.Fatalf("adopt newer: %v", err)
	}

	if older.Count(watest.CallLogout) != 1 {
		t.Errorf("older client calls %v, want one Logout", older.Calls())
	}

	if n := f.clientCount(); n != 0 {
		t.Errorf("built %d clients, want none: the live session logged the device out", n)
	}
}

// First pairing of an account: nothing to replace, nothing is connected.
func TestManager_AdoptWithoutPreviousDeviceConnectsNothing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	if _, err := f.m.adopt(context.Background(), userID, "", &watest.Client{}); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	if n := f.clientCount(); n != 0 {
		t.Errorf("built %d clients, want none", n)
	}
}

// The new pairing succeeded: a previous device that cannot be logged out
// (dial failure, rows gone) never fails it.
func TestManager_AdoptSurvivesFailedPreviousLogout(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = func(c *watest.Client) { c.ConnectErr = errors.New("dial failed") }
	userID, prev := f.linkUser(t, "0001")

	if _, err := f.m.adopt(context.Background(), userID, prev.String(), &watest.Client{}); err != nil {
		t.Errorf("adopt after a failed previous logout: %v, want nil", err)
	}

	if _, err := f.m.adopt(context.Background(), userID, "15555559999:1@s.whatsapp.net", &watest.Client{}); err != nil {
		t.Errorf("adopt with an unknown previous device: %v, want nil", err)
	}
}

// removedOnPhoneOnConnect makes every new fake client answer its login with a
// logout, as WhatsApp does for a device the phone removed from Linked devices.
func removedOnPhoneOnConnect(c *watest.Client) {
	c.OnConnect = func() { c.Emit(loggedOutEvent{Reason: "removed"}) }
}

// TestManager_AdoptResultTellsWhatTheReplacedDeviceProved pins what each
// outcome of the previous device's logout says about the phone: only a login
// answered with a logout proves the phone removed it.
func TestManager_AdoptResultTellsWhatTheReplacedDeviceProved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		configure func(*watest.Client)
		// prev picks the previous device: nil is the user's stored one.
		prev func(stored string) string
		want bool
	}{
		{name: "removed on the phone", configure: removedOnPhoneOnConnect, want: true},
		{name: "logged out normally", configure: connectedOnConnect, want: false},
		{name: "dial failed", configure: func(c *watest.Client) { c.ConnectErr = errors.New("dial failed") }, want: false},
		{name: "logout failed", configure: func(c *watest.Client) {
			connectedOnConnect(c)
			c.LogoutErr = errors.New("logout failed")
		}, want: false},
		{name: "device rows gone", configure: removedOnPhoneOnConnect, prev: func(string) string { return "15555559999:1@s.whatsapp.net" }, want: false},
		{name: "first pairing", configure: removedOnPhoneOnConnect, prev: func(string) string { return "" }, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newManagerFixture(t)
			f.configure = tc.configure
			userID, stored := f.linkUser(t, "0001")

			prev := stored.String()
			if tc.prev != nil {
				prev = tc.prev(prev)
			}

			res, err := f.m.adopt(context.Background(), userID, prev, &watest.Client{})
			if err != nil {
				t.Fatalf("adopt: %v", err)
			}

			if res.PreviousDeviceRemoved != tc.want {
				t.Errorf("PreviousDeviceRemoved = %v, want %v", res.PreviousDeviceRemoved, tc.want)
			}
		})
	}
}

// A live session holds the previous device: it was alive, whatever happens
// when it is logged out, so nothing proves the phone removed it.
func TestManager_AdoptResultOfALiveSessionIsNeverRemoved(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	f.configure = connectedOnConnect
	userID, prev := f.linkUser(t, "0001")
	older := &watest.Client{LogoutErr: errors.New("not logged in")}

	if err := f.m.Adopt(context.Background(), userID, older); err != nil {
		t.Fatalf("Adopt older: %v", err)
	}

	res, err := f.m.adopt(context.Background(), userID, prev.String(), &watest.Client{})
	if err != nil {
		t.Fatalf("adopt newer: %v", err)
	}

	if res.PreviousDeviceRemoved {
		t.Error("PreviousDeviceRemoved = true for a live session, want false")
	}
}
