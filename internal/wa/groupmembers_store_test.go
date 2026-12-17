package wa

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	// gmNotStoredLog is the warning a failed member write logs.
	gmNotStoredLog = "group members not stored"
	// gmLeakName is a fictional member name that no log may hold.
	gmLeakName = "Zelda Secret"
)

// gmStoreFixture is gmFixture with the store, the user id and a log buffer, for
// the tests that check what a member list leaves on disk.
func gmStoreFixture(t *testing.T, parts ...types.GroupParticipant) (f *managerFixture, userID string, s Session, c *watest.Client, logs *bytes.Buffer) {
	t.Helper()

	logs = &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))

	f = newManagerFixture(t, func(_ *ManagerConfig, d *ManagerDeps, _ *managerFixture) { d.Log = logger })
	userID, _ = f.linkUser(t, "0001")
	s, c = f.live(t, userID)

	setGMParticipants(c, parts...)

	return f, userID, s, c, logs
}

// setGMParticipants replaces the participants of the fake group.
func setGMParticipants(c *watest.Client, parts ...types.GroupParticipant) {
	g := gmJID("120363000000000009", types.GroupServer)
	c.GroupInfos = map[types.JID]*types.GroupInfo{g: {JID: g, Participants: parts}}
}

// storedMembers reads the stored members of the fixture's group, sorted by id.
func storedMembers(t *testing.T, f *managerFixture, userID string) []store.GroupMember {
	t.Helper()

	got, err := f.st.GroupMembers(context.Background(), userID, gmGroup)
	if err != nil && !errors.Is(err, store.ErrNoGroupMembers) {
		t.Fatalf("GroupMembers: %v", err)
	}

	slices.SortFunc(got, func(a, b store.GroupMember) int { return strings.Compare(a.MemberJID, b.MemberJID) })

	return got
}

func TestGroupMembers_StoresTheAnswer(t *testing.T) {
	t.Parallel()

	lid := gmJID(gmLID1, types.HiddenUserServer)
	pn2 := gmJID(gmPN2, types.DefaultUserServer)
	f, userID, s, c, _ := gmStoreFixture(t,
		types.GroupParticipant{JID: lid, LID: lid, PhoneNumber: gmJID(gmPN1, types.DefaultUserServer), IsAdmin: true},
		types.GroupParticipant{JID: pn2},
	)
	c.ContactsMap = map[types.JID]types.ContactInfo{pn2: {Found: true, FullName: gmCarolName}}

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil {
		t.Fatalf("GroupMembers: %v", err)
	}

	want := make([]store.GroupMember, 0, len(got.Members))
	for _, m := range got.Members {
		want = append(want, store.GroupMember{MemberJID: m.JID, Name: m.Name, Number: m.Number, Admin: m.Admin})
	}

	slices.SortFunc(want, func(a, b store.GroupMember) int { return strings.Compare(a.MemberJID, b.MemberJID) })

	if stored := storedMembers(t, f, userID); len(want) != 2 || !slices.Equal(stored, want) {
		t.Fatalf("stored %d members, want the %d members the call returned (ids, names, numbers, admin flags)", len(stored), len(want))
	}
}

func TestGroupMembers_SecondCallReplacesTheRows(t *testing.T) {
	t.Parallel()

	pn1, pn2 := gmJID(gmPN1, types.DefaultUserServer), gmJID(gmPN2, types.DefaultUserServer)
	f, userID, s, c, _ := gmStoreFixture(t, types.GroupParticipant{JID: pn1})

	if _, err := s.GroupMembers(context.Background(), gmGroup); err != nil {
		t.Fatalf("first GroupMembers: %v", err)
	}

	setGMParticipants(c, types.GroupParticipant{JID: pn2})

	if _, err := s.GroupMembers(context.Background(), gmGroup); err != nil {
		t.Fatalf("second GroupMembers: %v", err)
	}

	stored := storedMembers(t, f, userID)
	if len(stored) != 1 || stored[0].MemberJID != pn2.String() {
		t.Fatalf("stored %d members, want only the member of the second answer", len(stored))
	}
}

func TestGroupMembers_EmptyAnswerKeepsStoredRows(t *testing.T) {
	t.Parallel()

	f, userID, s, c, logs := gmStoreFixture(t, types.GroupParticipant{JID: gmJID(gmPN1, types.DefaultUserServer)})

	if _, err := s.GroupMembers(context.Background(), gmGroup); err != nil {
		t.Fatalf("first GroupMembers: %v", err)
	}

	setGMParticipants(c)

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil || len(got.Members) != 0 {
		t.Fatalf("second GroupMembers = %d members, %v, want an empty answer", len(got.Members), err)
	}

	if n := len(storedMembers(t, f, userID)); n != 1 {
		t.Errorf("stored %d members after an empty answer, want the earlier 1", n)
	}

	// The wa layer skips an empty answer itself: the store's guard would only
	// refuse it, with a warning.
	if strings.Contains(logs.String(), gmNotStoredLog) {
		t.Errorf("an empty answer reached the store: %s", logs)
	}
}

func TestGroupMembers_FailedRequestTouchesNothing(t *testing.T) {
	t.Parallel()

	f, userID, s, c, _ := gmStoreFixture(t, types.GroupParticipant{JID: gmJID(gmPN1, types.DefaultUserServer)})

	if _, err := s.GroupMembers(context.Background(), gmGroup); err != nil {
		t.Fatalf("first GroupMembers: %v", err)
	}

	c.GroupInfoErr = whatsmeow.ErrIQTimedOut

	if _, err := s.GroupMembers(context.Background(), gmGroup); !errors.Is(err, ErrPhoneUnavailable) {
		t.Fatalf("err = %v, want ErrPhoneUnavailable", err)
	}

	if n := len(storedMembers(t, f, userID)); n != 1 {
		t.Errorf("stored %d members after a failed request, want the earlier 1", n)
	}
}

func TestGroupMembers_StoreFailureDoesNotChangeTheAnswer(t *testing.T) {
	t.Parallel()

	pn := gmJID(gmPN1, types.DefaultUserServer)
	f, _, s, c, logs := gmStoreFixture(t, types.GroupParticipant{JID: pn})
	c.ContactsMap = map[types.JID]types.ContactInfo{pn: {Found: true, FullName: gmLeakName}}

	// A closed store fails every write.
	if err := f.st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil || len(got.Members) != 1 || got.Members[0].Name != gmLeakName || got.Members[0].Number != "+"+gmPN1 {
		t.Fatalf("members = %d, %v, want the unchanged answer", len(got.Members), err)
	}

	out := logs.String()
	if !strings.Contains(out, gmNotStoredLog) || !strings.Contains(out, "error_type=") {
		t.Errorf("log %q holds no warning with an error type", out)
	}

	for _, leak := range []string{gmLeakName, "Zelda", gmPN1, gmGroup} {
		if strings.Contains(out, leak) {
			t.Errorf("log leaks %q: %s", leak, out)
		}
	}
}
