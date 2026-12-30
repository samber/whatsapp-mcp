package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	schedUser = "user-1"
	schedChat = "120363012345678901@g.us"
	schedText = "meet me at the old lighthouse at noon"
)

// schedDueID is the id of a message already due in the tests that claim it.
const schedDueID = "sm_due"

// seedScheduled stores one message per id, all due at at.
func seedScheduled(t *testing.T, s *Store, at time.Time, ids ...string) {
	t.Helper()

	for _, id := range ids {
		if _, err := s.AddScheduled(context.Background(), schedMsg(t, id, at), 5); err != nil {
			t.Fatalf("AddScheduled %s: %v", id, err)
		}
	}
}

func schedMsg(t *testing.T, id string, at time.Time) ScheduledMessage {
	t.Helper()

	return ScheduledMessage{ID: id, UserID: schedUser, ClientID: testClientClaude, ChatJID: schedChat, Text: schedText, SendAt: at}
}

// TestScheduled_TextIsSealedOnDisk: the text never reaches the file in clear,
// not even after the row is deleted, and reads back through the keyring.
func TestScheduled_TextIsSealedOnDisk(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "s.db")
	s := openAt(t, path, testKeyA)
	ctx := context.Background()
	at := time.Now().Add(time.Hour).Truncate(time.Second)

	if _, err := s.AddScheduled(ctx, schedMsg(t, "sm_1", at), 5); err != nil {
		t.Fatalf("AddScheduled: %v", err)
	}

	got, err := s.ListScheduled(ctx, schedUser)
	if err != nil || len(got) != 1 || got[0].Text != schedText || !got[0].SendAt.Equal(at) {
		t.Fatalf("ListScheduled = %+v, %v; want the message back", got, err)
	}

	if err := s.FinishScheduled(ctx, "sm_1"); err != nil {
		t.Fatalf("FinishScheduled: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(path) //nolint:gosec // G304: the test's own temp file
	if err != nil {
		t.Fatalf("read db: %v", err)
	}

	if bytes.Contains(raw, []byte(schedText)) || bytes.Contains(raw, []byte("lighthouse")) {
		t.Fatal("the message text is in the database file in clear")
	}
}

// TestScheduled_ListOrderAndOwner: soonest first, and only the caller's rows.
func TestScheduled_ListOrderAndOwner(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()
	base := time.Now().Add(time.Hour)

	later, sooner := schedMsg(t, "sm_b", base.Add(time.Hour)), schedMsg(t, "sm_a", base)
	other := schedMsg(t, "sm_c", base)
	other.UserID = "user-2"

	for _, m := range []ScheduledMessage{later, sooner, other} {
		if _, err := s.AddScheduled(ctx, m, 5); err != nil {
			t.Fatalf("AddScheduled: %v", err)
		}
	}

	got, err := s.ListScheduled(ctx, schedUser)
	if err != nil || len(got) != 2 || got[0].ID != "sm_a" || got[1].ID != "sm_b" {
		t.Fatalf("ListScheduled = %+v, %v; want sm_a, sm_b", got, err)
	}

	if n, err := s.CountScheduled(ctx); err != nil || n != 3 {
		t.Fatalf("CountScheduled = %d, %v; want 3", n, err)
	}
}

// TestScheduled_CapAndRef: the per-user cap and the ref key hold.
func TestScheduled_CapAndRef(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()
	at := time.Now().Add(time.Hour)

	first := schedMsg(t, "sm_1", at)
	first.Ref = "r1"

	if _, err := s.AddScheduled(ctx, first, 2); err != nil {
		t.Fatalf("AddScheduled: %v", err)
	}

	again := schedMsg(t, "sm_2", at.Add(time.Hour))
	again.Ref = "r1"

	existing, err := s.AddScheduled(ctx, again, 2)
	if !errors.Is(err, ErrScheduledDuplicate) || existing.ID != "sm_1" {
		t.Fatalf("same ref = %+v, %v; want ErrScheduledDuplicate with sm_1", existing, err)
	}

	if _, err := s.AddScheduled(ctx, schedMsg(t, "sm_3", at), 2); err != nil {
		t.Fatalf("second message: %v", err)
	}

	if _, err := s.AddScheduled(ctx, schedMsg(t, "sm_4", at), 2); !errors.Is(err, ErrScheduledLimit) {
		t.Fatalf("third message err = %v, want ErrScheduledLimit", err)
	}

	// Another user is not counted against this one.
	other := schedMsg(t, "sm_5", at)
	other.UserID = "user-2"

	if _, err := s.AddScheduled(ctx, other, 2); err != nil {
		t.Fatalf("other user: %v", err)
	}
}

// TestScheduled_CancelOnlyPendingOwn: a user cancels their own waiting messages
// only; a claimed message is on its way and stays.
func TestScheduled_CancelOnlyPendingOwn(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()
	now := time.Now()

	seedScheduled(t, s, now.Add(time.Hour), "sm_wait")
	seedScheduled(t, s, now.Add(-time.Minute), schedDueID)

	claimed, err := s.ClaimDueScheduled(ctx, now, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != schedDueID || claimed[0].Text != schedText {
		t.Fatalf("ClaimDueScheduled = %+v, %v; want sm_due with its text", claimed, err)
	}

	if again, err := s.ClaimDueScheduled(ctx, now, 10); err != nil || len(again) != 0 {
		t.Fatalf("second claim = %+v, %v; want nothing: the row is claimed", again, err)
	}

	got, err := s.CancelScheduled(ctx, "user-2", []string{"sm_wait"})
	if err != nil || len(got) != 0 {
		t.Fatalf("another user cancelled %v, %v", got, err)
	}

	got, err = s.CancelScheduled(ctx, schedUser, []string{"sm_wait", schedDueID, "sm_none"})
	if err != nil || len(got) != 1 || got[0] != "sm_wait" {
		t.Fatalf("CancelScheduled = %v, %v; want only sm_wait", got, err)
	}
}

// TestScheduled_ReleaseAndDiscard: a released message waits again; one left
// sending by a stopped process is deleted, never resent.
func TestScheduled_ReleaseAndDiscard(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()
	now := time.Now()

	seedScheduled(t, s, now.Add(-time.Minute), "sm_a", "sm_b")

	if got, err := s.ClaimDueScheduled(ctx, now, 10); err != nil || len(got) != 2 {
		t.Fatalf("claim = %d, %v; want 2", len(got), err)
	}

	if ok, err := s.ReleaseScheduled(ctx, "sm_a"); err != nil || !ok {
		t.Fatalf("ReleaseScheduled = %v, %v; want true", ok, err)
	}

	if n, err := s.DiscardInterruptedScheduled(ctx); err != nil || n != 1 {
		t.Fatalf("DiscardInterruptedScheduled = %d, %v; want 1 (sm_b)", n, err)
	}

	got, err := s.ListScheduled(ctx, schedUser)
	if err != nil || len(got) != 1 || got[0].ID != "sm_a" {
		t.Fatalf("after discard = %+v, %v; want only sm_a", got, err)
	}

	if ok, err := s.ReleaseScheduled(ctx, "sm_b"); err != nil || ok {
		t.Fatalf("release of a deleted row = %v, %v; want false", ok, err)
	}
}

// TestScheduled_GoneWithUserAndClient: the text goes when the user is deleted,
// and when the client that scheduled it ends.
func TestScheduled_GoneWithUserAndClient(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()

	u, err := s.UpsertUser(ctx, jid("77"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	at := time.Now().Add(time.Hour)

	byClaude, byChatGPT := schedMsg(t, "sm_1", at), schedMsg(t, "sm_2", at)
	byClaude.UserID, byChatGPT.UserID, byChatGPT.ClientID = u.ID, u.ID, testClientChatGPT

	for _, m := range []ScheduledMessage{byClaude, byChatGPT} {
		if _, err := s.AddScheduled(ctx, m, 5); err != nil {
			t.Fatalf("AddScheduled: %v", err)
		}
	}

	if err := s.DeleteClientScopes(ctx, u.ID, testClientClaude); err != nil {
		t.Fatalf("DeleteClientScopes: %v", err)
	}

	left, err := s.ListScheduled(ctx, u.ID)
	if err != nil || len(left) != 1 || left[0].ID != "sm_2" {
		t.Fatalf("after the client ended = %+v, %v; want only the other client's", left, err)
	}

	if _, err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if n, err := s.CountScheduled(ctx); err != nil || n != 0 {
		t.Fatalf("CountScheduled after DeleteUser = %d, %v; want 0", n, err)
	}
}

// TestScheduled_UnreadableText: a text that does not open is never returned;
// the claim hands it over flagged so the sender can delete it, a listing skips it.
func TestScheduled_UnreadableText(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "s.db")
	s := openAt(t, path, testKeyA)
	ctx := context.Background()

	if _, err := s.AddScheduled(ctx, schedMsg(t, "sm_1", time.Now().Add(-time.Minute)), 5); err != nil {
		t.Fatalf("AddScheduled: %v", err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE scheduled_messages SET text = x'00'`); err != nil {
		t.Fatalf("corrupt: %v", err)
	}

	if got, err := s.ListScheduled(ctx, schedUser); err != nil || len(got) != 0 {
		t.Fatalf("ListScheduled = %+v, %v; want the unreadable row left out", got, err)
	}

	got, err := s.ClaimDueScheduled(ctx, time.Now(), 5)
	if err != nil || len(got) != 1 || !got[0].Unreadable || got[0].Text != "" {
		t.Fatalf("ClaimDueScheduled = %+v, %v; want one Unreadable row with no text", got, err)
	}
}

// TestScheduled_StringHidesText: printing a message never shows its text.
func TestScheduled_StringHidesText(t *testing.T) {
	t.Parallel()

	m := ScheduledMessage{Text: schedText, ChatJID: schedChat}
	for _, out := range []string{m.String(), m.GoString()} {
		if bytes.Contains([]byte(out), []byte("lighthouse")) || bytes.Contains([]byte(out), []byte("120363")) {
			t.Fatalf("print = %q, want it redacted", out)
		}
	}
}
