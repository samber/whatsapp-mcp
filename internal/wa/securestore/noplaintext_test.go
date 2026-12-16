package securestore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"testing"
	"time"

	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// secretColumn is one encrypted blob column with the marker written into it.
type secretColumn struct {
	table, column string
	marker        []byte
}

// markerLen is long enough that a random marker never appears in the file by chance.
const markerLen = 32

func randomMarker(t *testing.T) []byte {
	t.Helper()

	b := make([]byte, markerLen)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}

	return b
}

// writeSecrets writes one random marker into each of the six encrypted
// columns through the device's own stores, the path whatsmeow takes.
func writeSecrets(t *testing.T, dev *wastore.Device) []secretColumn {
	t.Helper()

	ctx := context.Background()
	peer := types.NewJID(testPeer, types.DefaultUserServer)
	cols := []secretColumn{
		{"whatsmeow_sessions", "session", randomMarker(t)},
		{"whatsmeow_sender_keys", "sender_key", randomMarker(t)},
		{"whatsmeow_app_state_sync_keys", "key_data", randomMarker(t)},
		{"whatsmeow_message_secrets", "key", randomMarker(t)},
		{"whatsmeow_privacy_tokens", "token", randomMarker(t)},
		{"whatsmeow_nct_salt", "salt", randomMarker(t)},
	}

	steps := []error{
		dev.Sessions.PutSession(ctx, testPeer+":0", cols[0].marker),
		dev.SenderKeys.PutSenderKey(ctx, testGroup, testPeer+":0", cols[1].marker),
		dev.AppStateKeys.PutAppStateSyncKey(ctx, []byte("id"), wastore.AppStateSyncKey{Data: cols[2].marker, Fingerprint: []byte("fp"), Timestamp: 1}),
		dev.MsgSecrets.PutMessageSecret(ctx, peer, peer, "MSG", cols[3].marker),
		dev.PrivacyTokens.PutPrivacyTokens(ctx, wastore.PrivacyToken{User: peer, Token: cols[4].marker, Timestamp: time.Unix(1, 0)}),
		dev.NCTSalt.PutNCTSalt(ctx, cols[5].marker),
	}
	for i, err := range steps {
		if err != nil {
			t.Fatalf("write %s.%s: %v", cols[i].table, cols[i].column, err)
		}
	}

	return cols
}

func TestSecureStore_NoPlaintextInSixColumns(t *testing.T) {
	t.Parallel()

	kr := testKeyring(t, newKey(t))
	dev, _, path := wrappedDevice(t, kr)
	cols := writeSecrets(t, dev)

	file, err := readDBFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	for _, c := range cols {
		if bytes.Contains(file, c.marker) {
			t.Errorf("%s.%s: plaintext found in the database file", c.table, c.column)
		}

		values := rawColumn(t, path, c.table, c.column)
		if len(values) != 1 {
			t.Fatalf("%s.%s: %d stored values, want 1", c.table, c.column, len(values))
		}

		got, err := kr.DecryptBlob(values[0], c.table, c.column)
		if err != nil || !bytes.Equal(got, c.marker) {
			t.Errorf("%s.%s: stored value is not the sealed marker (%v)", c.table, c.column, err)
		}
	}
}

// TestSecureStore_PlaintextControl is the positive control of the test above:
// the same writes through whatsmeow's unwrapped store leave every marker
// readable in the file, so the search above can find one.
func TestSecureStore_PlaintextControl(t *testing.T) {
	t.Parallel()

	inner, path := openInner(t)
	dev := saveNewDevice(t, inner)
	cols := writeSecrets(t, dev)

	file, err := readDBFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	for _, c := range cols {
		if !bytes.Contains(file, c.marker) {
			t.Errorf("%s.%s: unwrapped write not found in the file; the search cannot detect plaintext", c.table, c.column)
		}
	}
}
