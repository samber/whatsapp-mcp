package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// anchorBaseTS is the unix-second time of the oldest test anchor: an hour
// before the real clock, so every anchor is inside the accepted time range.
var anchorBaseTS = time.Now().Unix() - 3600

const (
	// raceWriters is the number of concurrent writers in the race tests.
	raceWriters = 8
)

// chatJID is the fictional chat JID of test chat n.
func chatJID(n int) string { return fmt.Sprintf("1666666%04d%s", n, testJIDSuffix) }

// anchorFor builds a test anchor for chat n, message id m, at ts.
func anchorFor(n int, m string, ts int64) Anchor {
	return Anchor{ChatJID: chatJID(n), MsgID: m, FromMe: n%2 == 0, TS: ts}
}

func newAnchorUser(t *testing.T, s *Store, n string) User {
	t.Helper()

	u, err := s.UpsertUser(context.Background(), jid(n))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	return u
}

func mustUpsert(t *testing.T, s *Store, userID string, as ...Anchor) []Anchor {
	t.Helper()

	skipped, err := s.UpsertAnchors(context.Background(), userID, as)
	if err != nil {
		t.Fatalf("UpsertAnchors: %v", err)
	}

	return skipped
}

func mustAnchor(t *testing.T, s *Store, userID string, chat int) Anchor {
	t.Helper()

	a, ok, err := s.Anchor(context.Background(), userID, chatJID(chat))
	if err != nil || !ok {
		t.Fatalf("Anchor(chat %d) = %+v, %v, %v; want a row", chat, a, ok, err)
	}

	return a
}

func TestChatAnchors_ColumnsExactly(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	rows, err := s.db.QueryContext(context.Background(), `SELECT name FROM pragma_table_info('chat_anchors') ORDER BY cid`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}

	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("rows.Close: %v", err)
		}
	}()

	var got []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("Scan: %v", err)
		}

		got = append(got, name)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	want := []string{"user_id", "chat_jid", "msg_id", "from_me", "ts", "updated_at"}
	if !slices.Equal(got, want) {
		t.Errorf("chat_anchors columns = %v, want exactly %v", got, want)
	}
}

func TestUpsertAnchors_NewerOverwrites(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	if skipped := mustUpsert(t, s, u.ID, anchorFor(1, "m1", anchorBaseTS)); len(skipped) != 0 {
		t.Fatalf("first insert skipped %v", skipped)
	}

	newer := Anchor{ChatJID: chatJID(1), MsgID: "m2", FromMe: true, TS: anchorBaseTS + 1}
	if skipped := mustUpsert(t, s, u.ID, newer); len(skipped) != 0 {
		t.Fatalf("newer skipped %v", skipped)
	}

	if got := mustAnchor(t, s, u.ID, 1); got != newer {
		t.Errorf("anchor = %+v, want %+v", got, newer)
	}
}

func TestUpsertAnchors_OlderDoesNotOverwriteNewer(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	stored := anchorFor(1, "new", anchorBaseTS+10)
	older := anchorFor(1, "old", anchorBaseTS+9)

	mustUpsert(t, s, u.ID, stored)

	skipped := mustUpsert(t, s, u.ID, older)

	if got := mustAnchor(t, s, u.ID, 1); got != stored {
		t.Errorf("anchor = %+v, want the stored %+v", got, stored)
	}

	if len(skipped) != 1 || skipped[0] != older {
		t.Errorf("skipped = %v, want [%v]", skipped, older)
	}
}

func TestUpsertAnchors_EqualTimestampKeepsStored(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	stored := anchorFor(1, "first", anchorBaseTS)
	tie := Anchor{ChatJID: chatJID(1), MsgID: "second", FromMe: !stored.FromMe, TS: anchorBaseTS}

	mustUpsert(t, s, u.ID, stored)

	skipped := mustUpsert(t, s, u.ID, tie)

	if got := mustAnchor(t, s, u.ID, 1); got != stored {
		t.Errorf("anchor = %+v, want the stored %+v", got, stored)
	}

	if len(skipped) != 1 || skipped[0] != tie {
		t.Errorf("skipped = %v, want [%v]", skipped, tie)
	}
}

func TestUpsertAnchors_MixedBatchAppliesOnlyNewer(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	mustUpsert(t, s, u.ID, anchorFor(1, "a1", anchorBaseTS+5), anchorFor(2, "b1", anchorBaseTS+5))

	stale := anchorFor(1, "a0", anchorBaseTS+4)
	fresh := anchorFor(2, "b2", anchorBaseTS+6)
	skipped := mustUpsert(t, s, u.ID, stale, fresh)

	if len(skipped) != 1 || skipped[0] != stale {
		t.Errorf("skipped = %v, want only %v", skipped, stale)
	}

	if got := mustAnchor(t, s, u.ID, 1).MsgID; got != "a1" {
		t.Errorf("chat 1 msg = %q, want a1", got)
	}

	if got := mustAnchor(t, s, u.ID, 2).MsgID; got != "b2" {
		t.Errorf("chat 2 msg = %q, want b2", got)
	}
}

// TestUpsertAnchors_TwoStoresSameFileRace: two servers on one file write
// increasing times to one chat at once; the guard is one SQL statement, so the
// highest time survives whatever the interleaving.
func TestUpsertAnchors_TwoStoresSameFileRace(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db.sqlite")
	s1 := openAt(t, path, testKeyA)
	s2 := openAt(t, path, testKeyA)
	u := newAnchorUser(t, s1, "1001")

	const writes = 40

	var wg sync.WaitGroup

	for w, st := range []*Store{s1, s2} {
		wg.Go(func() {
			// Writer 0 writes even times, writer 1 odd times, each ascending.
			for i := range writes {
				ts := anchorBaseTS + int64(2*i+w)
				if _, err := st.UpsertAnchors(context.Background(), u.ID,
					[]Anchor{anchorFor(1, fmt.Sprintf("w%d-%d", w, i), ts)}); err != nil {
					t.Errorf("writer %d: %v", w, err)
					return
				}
			}
		})
	}

	wg.Wait()

	want := anchorBaseTS + int64(2*(writes-1)+1)
	if got := mustAnchor(t, s1, u.ID, 1); got.TS != want || got.MsgID != fmt.Sprintf("w1-%d", writes-1) {
		t.Errorf("final anchor = %+v, want ts %d from writer 1", got, want)
	}
}

// TestUpsertAnchors_EqualTimestampRace: concurrent writers with the same time
// and different message ids. The statement lets exactly one commit change the
// row (the first); every other writer is told its anchor was skipped, and the
// stored message id is the unskipped one.
func TestUpsertAnchors_EqualTimestampRace(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "db.sqlite")
	s1 := openAt(t, path, testKeyA)
	s2 := openAt(t, path, testKeyA)
	u := newAnchorUser(t, s1, "1001")

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		skipped int
		winners []string
	)

	for i := range raceWriters {
		wg.Go(func() {
			st := s1
			if i%2 == 1 {
				st = s2
			}

			id := fmt.Sprintf("m%d", i)

			sk, err := st.UpsertAnchors(context.Background(), u.ID, []Anchor{anchorFor(1, id, anchorBaseTS)})
			if err != nil {
				t.Errorf("writer %d: %v", i, err)
				return
			}

			mu.Lock()
			defer mu.Unlock()

			skipped += len(sk)

			if len(sk) == 0 {
				winners = append(winners, id)
			}
		})
	}

	wg.Wait()

	if len(winners) != 1 || skipped != raceWriters-1 {
		t.Fatalf("winners = %v, skipped = %d; want exactly one winner and %d skipped", winners, skipped, raceWriters-1)
	}

	if got := mustAnchor(t, s1, u.ID, 1).MsgID; got != winners[0] {
		t.Errorf("stored msg = %q, want the winner %q", got, winners[0])
	}
}

func TestUpsertAnchors_CapExactlyN(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	as := make([]Anchor, 0, MaxAnchorsPerUser)
	for i := range MaxAnchorsPerUser {
		as = append(as, anchorFor(i, "m", anchorBaseTS+int64(i)))
	}

	mustUpsert(t, s, u.ID, as...)

	got, err := s.Anchors(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("Anchors: %v", err)
	}

	if len(got) != MaxAnchorsPerUser {
		t.Errorf("anchors = %d, want all %d kept", len(got), MaxAnchorsPerUser)
	}
}

func TestUpsertAnchors_CapNPlusOneEvictsOldest(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	// Chat 0 has the smallest time; the other users' rows must not count.
	other := newAnchorUser(t, s, "1002")
	mustUpsert(t, s, other.ID, anchorFor(0, "o", anchorBaseTS))

	as := make([]Anchor, 0, MaxAnchorsPerUser+1)
	for i := range MaxAnchorsPerUser + 1 {
		as = append(as, anchorFor(i, "m", anchorBaseTS+int64(i)))
	}

	mustUpsert(t, s, u.ID, as...)

	got, err := s.Anchors(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("Anchors: %v", err)
	}

	if len(got) != MaxAnchorsPerUser {
		t.Fatalf("anchors = %d, want %d", len(got), MaxAnchorsPerUser)
	}

	if _, ok, err := s.Anchor(context.Background(), u.ID, chatJID(0)); err != nil || ok {
		t.Errorf("oldest chat kept: ok %v, err %v", ok, err)
	}

	if _, ok, err := s.Anchor(context.Background(), other.ID, chatJID(0)); err != nil || !ok {
		t.Errorf("other user's row evicted: ok %v, err %v", ok, err)
	}
}

func TestUpsertAnchors_DuplicateChatInOneCallKeepsNewest(t *testing.T) {
	t.Parallel()

	for name, order := range map[string][]Anchor{
		"older first": {anchorFor(1, "old", anchorBaseTS), anchorFor(1, "new", anchorBaseTS+1)},
		"newer first": {anchorFor(1, "new", anchorBaseTS+1), anchorFor(1, "old", anchorBaseTS)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := openTemp(t)
			u := newAnchorUser(t, s, "1001")

			mustUpsert(t, s, u.ID, order...)

			if got := mustAnchor(t, s, u.ID, 1).MsgID; got != "new" {
				t.Errorf("msg = %q, want new", got)
			}
		})
	}
}

func TestUpsertAnchors_InvalidRefusedNothingWritten(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		bad  Anchor
		want string
	}{
		"EmptyJID":      {Anchor{ChatJID: "", MsgID: "m", TS: anchorBaseTS}, "chat jid"},
		"EmptyMsgID":    {Anchor{ChatJID: chatJID(9), MsgID: "", TS: anchorBaseTS}, "message id"},
		"ZeroTS":        {Anchor{ChatJID: chatJID(9), MsgID: "m", TS: 0}, "time"},
		"NegativeTS":    {Anchor{ChatJID: chatJID(9), MsgID: "m", TS: -1}, "time"},
		"WhitespaceJID": {Anchor{ChatJID: "  ", MsgID: "m", TS: anchorBaseTS}, "chat jid"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := openTemp(t)
			u := newAnchorUser(t, s, "1001")

			_, err := s.UpsertAnchors(context.Background(), u.ID, []Anchor{anchorFor(1, "good", anchorBaseTS), tc.bad})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}

			if strings.Contains(err.Error(), chatJID(9)) || strings.Contains(err.Error(), chatJID(1)) {
				t.Errorf("error carries a chat jid: %v", err)
			}

			if n, err := s.CountAnchors(context.Background()); err != nil || n != 0 {
				t.Errorf("rows = %d, %v; want nothing written", n, err)
			}
		})
	}
}

func TestUpsertAnchors_EmptySliceNoop(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	if skipped, err := s.UpsertAnchors(context.Background(), u.ID, nil); err != nil || len(skipped) != 0 {
		t.Errorf("nil slice: %v, %v", skipped, err)
	}

	if skipped, err := s.UpsertAnchorsBatch(context.Background(), nil); err != nil || len(skipped) != 0 {
		t.Errorf("nil batch: %v, %v", skipped, err)
	}
}

func TestUpsertAnchors_UnknownUserWritesNothing(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	live := newAnchorUser(t, s, "1001")

	skipped, err := s.UpsertAnchorsBatch(context.Background(), map[string][]Anchor{
		"no-such-user": {anchorFor(1, "m", anchorBaseTS)},
		live.ID:        {anchorFor(2, "m", anchorBaseTS)},
	})
	if err != nil {
		t.Fatalf("UpsertAnchorsBatch: %v", err)
	}

	if len(skipped) != 0 {
		t.Errorf("skipped = %v, want none: a deleted user's anchors are dropped, not reported", skipped)
	}

	if n, err := s.CountAnchors(context.Background()); err != nil || n != 1 {
		t.Errorf("rows = %d, %v; want only the real user's row", n, err)
	}
}

func TestUpsertAnchorsBatch_ManyUsersOneCall(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	a := newAnchorUser(t, s, "1001")
	b := newAnchorUser(t, s, "1002")

	mustUpsert(t, s, b.ID, anchorFor(1, "b-new", anchorBaseTS+5))

	stale := anchorFor(1, "b-old", anchorBaseTS+4)

	skipped, err := s.UpsertAnchorsBatch(context.Background(), map[string][]Anchor{
		a.ID: {anchorFor(1, "a", anchorBaseTS)},
		b.ID: {stale},
	})
	if err != nil {
		t.Fatalf("UpsertAnchorsBatch: %v", err)
	}

	if got := skipped[b.ID]; len(got) != 1 || got[0] != stale || len(skipped[a.ID]) != 0 {
		t.Errorf("skipped = %v, want only user b's stale anchor", skipped)
	}

	if got := mustAnchor(t, s, a.ID, 1).MsgID; got != "a" {
		t.Errorf("user a msg = %q", got)
	}
}

func TestAnchors_UserIsolation(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	a := newAnchorUser(t, s, "1001")
	b := newAnchorUser(t, s, "1002")

	mustUpsert(t, s, a.ID, anchorFor(1, "a-msg", anchorBaseTS))
	mustUpsert(t, s, b.ID, anchorFor(1, "b-msg", anchorBaseTS+1), anchorFor(2, "b2", anchorBaseTS+2))

	if got := mustAnchor(t, s, a.ID, 1).MsgID; got != "a-msg" {
		t.Errorf("user a reads %q for the shared chat jid", got)
	}

	if _, ok, err := s.Anchor(context.Background(), a.ID, chatJID(2)); err != nil || ok {
		t.Errorf("user a reads user b's chat: ok %v, err %v", ok, err)
	}

	list, err := s.Anchors(context.Background(), a.ID)
	if err != nil || len(list) != 1 || list[0].MsgID != "a-msg" {
		t.Errorf("Anchors(a) = %v, %v; want only a's row", list, err)
	}
}

func TestAnchors_NewestFirst(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	mustUpsert(t, s, u.ID, anchorFor(1, "m", anchorBaseTS+1), anchorFor(2, "m", anchorBaseTS+3), anchorFor(3, "m", anchorBaseTS+2))

	list, err := s.Anchors(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("Anchors: %v", err)
	}

	var chats []string
	for _, a := range list {
		chats = append(chats, a.ChatJID)
	}

	if want := []string{chatJID(2), chatJID(3), chatJID(1)}; !slices.Equal(chats, want) {
		t.Errorf("order = %v, want %v", chats, want)
	}
}

func TestAnchor_MissingReturnsFalse(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	if a, ok, err := s.Anchor(context.Background(), u.ID, chatJID(1)); err != nil || ok || a != (Anchor{}) {
		t.Errorf("Anchor = %+v, %v, %v; want zero, false, nil", a, ok, err)
	}
}

func TestAnchor_FromMeRoundTrip(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	mustUpsert(t, s, u.ID, Anchor{ChatJID: chatJID(1), MsgID: "m", FromMe: true, TS: anchorBaseTS},
		Anchor{ChatJID: chatJID(2), MsgID: "m", FromMe: false, TS: anchorBaseTS})

	if !mustAnchor(t, s, u.ID, 1).FromMe || mustAnchor(t, s, u.ID, 2).FromMe {
		t.Error("from_me did not round trip")
	}
}

func TestAnchors_UpdatedAtIsWriteTime(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	s.now = func() time.Time { return time.Unix(1_900_000_000, 0) }
	u := newAnchorUser(t, s, "1001")

	mustUpsert(t, s, u.ID, anchorFor(1, "m", anchorBaseTS))

	var updated int64
	if err := s.db.QueryRowContext(context.Background(), `SELECT updated_at FROM chat_anchors`).Scan(&updated); err != nil {
		t.Fatalf("select: %v", err)
	}

	if updated != 1_900_000_000 {
		t.Errorf("updated_at = %d, want the write time", updated)
	}
}

// TestDeleteUser_DeletesAnchors: unlink and session death (DeleteUser) and the
// inactivity purge (DeleteUserIfInactive) hard-delete the user's anchors, and
// only theirs.
func TestDeleteUser_DeletesAnchors(t *testing.T) {
	t.Parallel()

	deletions := map[string]func(ctx context.Context, s *Store, userID string) error{
		"DeleteUser": func(ctx context.Context, s *Store, userID string) error {
			_, err := s.DeleteUser(ctx, userID)
			return err
		},
		"DeleteUserIfInactive": func(ctx context.Context, s *Store, userID string) error {
			ok, _, err := s.DeleteUserIfInactive(ctx, userID, s.now().Add(time.Hour))
			if err != nil || !ok {
				return fmt.Errorf("deleted %v, err %w", ok, err)
			}

			return nil
		},
	}

	for name, del := range deletions {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			s := openTemp(t)
			gone := newAnchorUser(t, s, "1001")
			keep := newAnchorUser(t, s, "1002")

			mustUpsert(t, s, gone.ID, anchorFor(1, "m", anchorBaseTS), anchorFor(2, "m", anchorBaseTS))
			mustUpsert(t, s, keep.ID, anchorFor(1, "m", anchorBaseTS))

			if err := del(ctx, s, gone.ID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			if list, err := s.Anchors(ctx, gone.ID); err != nil || len(list) != 0 {
				t.Errorf("anchors of the deleted user = %v, %v; want none", list, err)
			}

			if list, err := s.Anchors(ctx, keep.ID); err != nil || len(list) != 1 {
				t.Errorf("anchors of the other user = %v, %v; want 1", list, err)
			}
		})
	}
}

func TestDeleteAnchors_OtherUsersUntouched(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	a := newAnchorUser(t, s, "1001")
	b := newAnchorUser(t, s, "1002")

	mustUpsert(t, s, a.ID, anchorFor(1, "m", anchorBaseTS))
	mustUpsert(t, s, b.ID, anchorFor(1, "m", anchorBaseTS))

	if err := s.DeleteAnchors(ctx, a.ID); err != nil {
		t.Fatalf("DeleteAnchors: %v", err)
	}

	if n, err := s.CountAnchors(ctx); err != nil || n != 1 {
		t.Errorf("CountAnchors = %d, %v; want 1", n, err)
	}

	if _, ok, _ := s.Anchor(ctx, b.ID, chatJID(1)); !ok {
		t.Error("user b's anchor deleted")
	}
}

// TestUpsertAnchors_TimeRangeBoundary: the accepted range is (0, now+skew]. A
// milliseconds value is refused, so it can never pin a chat's anchor to a
// future time that no correct seconds value could replace.
func TestUpsertAnchors_TimeRangeBoundary(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	now := time.Unix(1_900_000_000, 0)
	s.now = func() time.Time { return now }
	u := newAnchorUser(t, s, "1001")

	limit := now.Add(MaxAnchorClockSkew).Unix()

	const msValue = int64(1_700_000_000_000)

	if _, err := s.UpsertAnchors(ctx, u.ID, []Anchor{anchorFor(1, "ms", msValue)}); err == nil {
		t.Fatal("a milliseconds time was accepted")
	}

	if _, err := s.UpsertAnchors(ctx, u.ID, []Anchor{anchorFor(1, "over", limit+1)}); err == nil {
		t.Fatal("now+skew+1s was accepted")
	}

	if n, err := s.CountAnchors(ctx); err != nil || n != 0 {
		t.Fatalf("rows after refusals = %d, %v; want 0", n, err)
	}

	mustUpsert(t, s, u.ID, anchorFor(1, "edge", limit))

	if got := mustAnchor(t, s, u.ID, 1); got.MsgID != "edge" {
		t.Fatalf("now+skew refused: %+v", got)
	}

	// A correct seconds value after a refused ms value is stored normally.
	mustUpsert(t, s, u.ID, anchorFor(2, "sec", now.Unix()))

	if got := mustAnchor(t, s, u.ID, 2); got.MsgID != "sec" {
		t.Errorf("seconds value after a refused ms value: %+v", got)
	}
}

func TestAnchorValidate_SharedRules(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_900_000_000, 0)

	cases := map[string]struct {
		a  Anchor
		ok bool
	}{
		"valid":            {Anchor{ChatJID: "c", MsgID: "m", TS: now.Unix()}, true},
		"whitespace chat":  {Anchor{ChatJID: " \t", MsgID: "m", TS: now.Unix()}, false},
		"empty msg":        {Anchor{ChatJID: "c", MsgID: "", TS: now.Unix()}, false},
		"zero ts":          {Anchor{ChatJID: "c", MsgID: "m", TS: 0}, false},
		"skew edge":        {Anchor{ChatJID: "c", MsgID: "m", TS: now.Add(MaxAnchorClockSkew).Unix()}, true},
		"skew edge plus 1": {Anchor{ChatJID: "c", MsgID: "m", TS: now.Add(MaxAnchorClockSkew).Unix() + 1}, false},
	}

	for name, tc := range cases {
		if err := tc.a.Validate(now); (err == nil) != tc.ok {
			t.Errorf("%s: Validate = %v, want ok=%v", name, err, tc.ok)
		}
	}
}
