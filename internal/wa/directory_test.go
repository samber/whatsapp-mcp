package wa

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	dirCarolJID = "15550000001@s.whatsapp.net"
	dirBobJID   = "15550000002@s.whatsapp.net"
	dirAnnJID   = "15550000003@s.whatsapp.net"
	dirGroupA   = "120363000000000001@g.us"
	dirGroupB   = "120363000000000002@g.us"
)

func dirContacts() map[types.JID]types.ContactInfo {
	return map[types.JID]types.ContactInfo{
		{User: "15550000001", Server: types.DefaultUserServer}: {Found: true, FullName: "Carol Diaz"},
		{User: "15550000002", Server: types.DefaultUserServer}: {Found: true, PushName: "bob"},
		{User: "15550000003", Server: types.DefaultUserServer}: {Found: true, FullName: "Ann Lee"},
	}
}

func TestContacts_EmptyQueryListsAllSortedByName(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()

	got, err := s.Contacts(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("Contacts: %v", err)
	}

	want := []Contact{{JID: dirAnnJID, Name: "Ann Lee"}, {JID: dirBobJID, Name: "bob"}, {JID: dirCarolJID, Name: "Carol Diaz"}}
	if len(got) != len(want) {
		t.Fatalf("Contacts = %+v, want %+v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Contacts[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestContacts_QueryMatchesNameOrNumber(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()

	cases := map[string]string{
		"carol":        dirCarolJID, // case-insensitive name match
		"DIAZ":         dirCarolJID,
		"+15550000002": dirBobJID, // E.164 form of the number
		"0000003":      dirAnnJID, // part of the number
	}

	for query, wantJID := range cases {
		got, err := s.Contacts(context.Background(), query, 10)
		if err != nil {
			t.Fatalf("Contacts(%q): %v", query, err)
		}

		if len(got) != 1 || got[0].JID != wantJID {
			t.Errorf("Contacts(%q) = %+v, want only %s", query, got, wantJID)
		}
	}

	got, err := s.Contacts(context.Background(), "nobody", 10)
	if err != nil || len(got) != 0 {
		t.Errorf("Contacts(nobody) = %+v, %v, want none", got, err)
	}
}

func TestContacts_LimitBounds(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()

	for limit, want := range map[int]int{1: 1, 2: 2, 3: 3, 4: 3, 0: 3} {
		got, err := s.Contacts(context.Background(), "", limit)
		if err != nil {
			t.Fatalf("Contacts(limit %d): %v", limit, err)
		}

		if len(got) != want {
			t.Errorf("Contacts(limit %d) = %d entries, want %d", limit, len(got), want)
		}
	}
}

func TestContacts_StoreErrorIsPassedUp(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsErr = errors.New("disk")

	if _, err := s.Contacts(context.Background(), "", 5); err == nil {
		t.Fatal("Contacts with a failing store returned no error")
	}
}

func TestGroups_SortedByNameWithMemberCounts(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	ga, gb := groupInfo(t, dirGroupA, "Zumba", 3), groupInfo(t, dirGroupB, "Chess", 2)
	c.Groups = []*types.GroupInfo{ga, gb}

	got, err := s.Groups(context.Background(), 10)
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}

	want := []Group{{JID: dirGroupB, Name: "Chess", Members: 2}, {JID: dirGroupA, Name: "Zumba", Members: 3}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Groups = %+v, want %+v", got, want)
	}

	one, err := s.Groups(context.Background(), 1)
	if err != nil || len(one) != 1 || one[0] != want[0] {
		t.Errorf("Groups(1) = %+v, %v, want the first group only", one, err)
	}
}

func TestGroups_PhoneErrorIsPhoneUnavailable(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.GroupsErr = errors.New("timeout talking to whatsapp")

	if _, err := s.Groups(context.Background(), 5); !errors.Is(err, ErrPhoneUnavailable) {
		t.Fatalf("err = %v, want ErrPhoneUnavailable", err)
	}
}

func groupInfo(t *testing.T, jid, name string, members int) *types.GroupInfo {
	t.Helper()

	parsed, err := types.ParseJID(jid)
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}

	g := &types.GroupInfo{JID: parsed}
	g.Name = name

	for range members {
		g.Participants = append(g.Participants, types.GroupParticipant{})
	}

	return g
}

// TestReadTools_NeverMarkRead drives every read tool's session method against
// the fake client and requires that the only calls reaching it are the
// read-only ones: the fake's recorded names are the whole surface the session
// can use, and none is a read receipt, a presence update or a send.
func TestReadTools_NeverMarkRead(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, "Chess", 2)}
	c.GroupInfos = map[types.JID]*types.GroupInfo{c.Groups[0].JID: c.Groups[0]}
	answerRecent(c, historyChat{JID: testChatJID().String(), Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})
	answerHistory(c, chatMsg("m0", testNowTS-60, "older"))

	ctx := context.Background()

	if _, err := s.Chats(ctx, DefaultChatsLimit); err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if _, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit); err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if _, err := s.Contacts(ctx, "", 10); err != nil {
		t.Fatalf("Contacts: %v", err)
	}

	if _, err := s.Groups(ctx, 10); err != nil {
		t.Fatalf("Groups: %v", err)
	}

	if _, err := s.GroupMembers(ctx, dirGroupA); err != nil {
		t.Fatalf("GroupMembers: %v", err)
	}

	allowed := map[string]bool{
		watest.CallConnect: true, watest.CallAddEventHandler: true, watest.CallRequestHistory: true,
		watest.CallRequestRecentChats: true, watest.CallContacts: true, watest.CallContact: true, watest.CallJoinedGroups: true,
		watest.CallGroupInfo: true, watest.CallPhoneForLID: true,
	}

	called := map[string]bool{}

	for _, name := range c.Calls() {
		called[name] = true

		if !allowed[name] {
			t.Errorf("a read tool made the call %q, want only read-only calls", name)
		}
	}

	// Positive control: the calls the tools exist for did happen, so the
	// allow-list above is checked against real traffic.
	for _, name := range []string{watest.CallRequestRecentChats, watest.CallContacts, watest.CallJoinedGroups, watest.CallGroupInfo} {
		if !called[name] {
			t.Errorf("call %q never happened; calls = %v", name, c.Calls())
		}
	}
}
