package wa

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

// Fictional names of the chat-list tests.
const (
	nameCarol = "Carol"
	nameChess = "Chess"
	nameBiz   = "Biz"
	namePush  = "Push"
)

// errTestGroups is the failure of the fake group list.
var errTestGroups = errors.New("test: group list failed")

// storeAnchors writes anchors for userID: chat, message id and age in seconds
// before the fixture's clock.
func storeAnchors(t *testing.T, f *managerFixture, userID string, anchors ...store.Anchor) {
	t.Helper()

	if _, err := f.st.UpsertAnchors(context.Background(), userID, anchors); err != nil {
		t.Fatalf("UpsertAnchors: %v", err)
	}
}

func storedGroups(t *testing.T, f *managerFixture, userID string) []store.GroupName {
	t.Helper()

	gs, err := f.st.GroupNames(context.Background(), userID)
	if err != nil {
		t.Fatalf("GroupNames: %v", err)
	}

	return gs
}

// TestChats_StoredAnchorsAnswerWithoutAskingThePhone: a server that holds
// anchors lists them, newest first, with their times and the contact's name,
// and sends the phone nothing.
func TestChats_StoredAnchorsAnswerWithoutAskingThePhone(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	storeAnchors(t, f, userID,
		store.Anchor{ChatJID: testOtherChat, MsgID: "a1", TS: testNowTS - 60},
		store.Anchor{ChatJID: testChatJID().String(), MsgID: "a2", TS: testNowTS - 10})

	s, c := f.live(t, userID)
	c.ContactsMap = map[types.JID]types.ContactInfo{testChatJID(): {Found: true, FullName: nameCarol}}

	list, err := s.Chats(ctx, DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if !list.Partial || !list.Stored || list.PhoneRequests != 0 {
		t.Fatalf("Chats = %+v, want a partial, stored list that sent no phone request", list)
	}

	if n := c.Count(watest.CallRequestRecentChats); n != 0 {
		t.Errorf("recent-chats requests = %d, want 0", n)
	}

	if len(list.Chats) != 2 || list.Chats[0].JID != testChatJID().String() || list.Chats[1].JID != testOtherChat {
		t.Fatalf("Chats = %+v, want the newer chat first", list.Chats)
	}

	if list.Chats[0].Title != nameCarol || list.Chats[1].Title != "" {
		t.Errorf("titles = %q, %q; want the contact's name, then empty for an unknown contact", list.Chats[0].Title, list.Chats[1].Title)
	}

	if want := time.Unix(testNowTS-10, 0); !list.Chats[0].LastMessageAt.Equal(want) {
		t.Errorf("LastMessageAt = %v, want the anchor's time %v", list.Chats[0].LastMessageAt, want)
	}
}

// TestChats_ContactNameOrder: the saved full name wins, then the first name,
// the business name and the name the contact gave themselves.
func TestChats_ContactNameOrder(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		contact types.ContactInfo
		want    string
	}{
		"full name":     {types.ContactInfo{Found: true, FullName: "Full", FirstName: "First", BusinessName: nameBiz, PushName: namePush}, "Full"},
		"first name":    {types.ContactInfo{Found: true, FirstName: "First", BusinessName: nameBiz, PushName: namePush}, "First"},
		"business name": {types.ContactInfo{Found: true, BusinessName: nameBiz, PushName: namePush}, nameBiz},
		"push name":     {types.ContactInfo{Found: true, PushName: namePush}, namePush},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newManagerFixture(t)
			userID, _ := f.linkUser(t, "0001")

			storeAnchors(t, f, userID, store.Anchor{ChatJID: testChatJID().String(), MsgID: "a1", TS: testNowTS - 5})

			s, c := f.live(t, userID)
			c.ContactsMap = map[types.JID]types.ContactInfo{testChatJID(): tc.contact}

			list, err := s.Chats(context.Background(), DefaultChatsLimit)
			if err != nil {
				t.Fatalf("Chats: %v", err)
			}

			if len(list.Chats) != 1 || list.Chats[0].Title != tc.want {
				t.Errorf("Chats = %+v, want the title %q", list.Chats, tc.want)
			}
		})
	}
}

func TestChats_StoredListHonoursTheLimit(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	storeAnchors(t, f, userID,
		store.Anchor{ChatJID: testOtherChat, MsgID: "a1", TS: testNowTS - 60},
		store.Anchor{ChatJID: testChatJID().String(), MsgID: "a2", TS: testNowTS - 10},
		store.Anchor{ChatJID: "15555550125@s.whatsapp.net", MsgID: "a3", TS: testNowTS - 30})

	s, _ := f.live(t, userID)

	list, err := s.Chats(context.Background(), 2)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if len(list.Chats) != 2 || list.Chats[0].JID != testChatJID().String() || list.Chats[1].JID != "15555550125@s.whatsapp.net" {
		t.Errorf("Chats = %+v, want the 2 newest", list.Chats)
	}
}

// TestChats_NothingStoredAsksThePhone: a server that knows no chat has nothing
// to list, so it asks, and the phone's list is not a stored one.
func TestChats_NothingStoredAsksThePhone(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c, historyChat{JID: testChatJID().String(), Title: nameCarol, Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})

	list, err := s.Chats(context.Background(), DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if list.Partial || list.Stored || len(list.Chats) != 1 || list.Chats[0].Title != nameCarol {
		t.Errorf("Chats = %+v, want the phone's list", list)
	}

	if n := c.Count(watest.CallRequestRecentChats); n != 1 {
		t.Errorf("recent-chats requests = %d, want 1", n)
	}
}

// TestChats_PhoneAnswerBeatsStoredList: once the phone answered on this
// connection, the buffer holds the exact list with unread counts, and the
// stored anchors no longer stand in for it.
func TestChats_PhoneAnswerBeatsStoredList(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	s, c := f.live(t, userID)
	answerRecent(c, historyChat{JID: testChatJID().String(), Unread: 3, Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})
	answerHistory(c, chatMsg("m0", testNowTS-60, "older"))

	// Reading a chat asks the phone for the newest messages: the fill.
	if _, err := s.ReadChat(ctx, testChatJID().String(), "", DefaultReadLimit); err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	storeAnchors(t, f, userID, store.Anchor{ChatJID: testOtherChat, MsgID: "a1", TS: testNowTS - 5})

	list, err := s.Chats(ctx, DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if list.Partial || list.Stored || len(list.Chats) != 1 || list.Chats[0].Unread != 3 {
		t.Errorf("Chats = %+v, want the buffer's list with its unread count", list)
	}
}

func TestMergeChats_BufferWinsAndTimeCascades(t *testing.T) {
	t.Parallel()

	older, newer := time.Unix(testNowTS-100, 0), time.Unix(testNowTS, 0)

	newest := time.Unix(testNowTS+50, 0)

	// "z" comes last in its source and is the newest: the merge orders by time,
	// not by source.
	buffered := []ChatSummary{{JID: "a", Title: "Ann", Unread: 4}, {JID: "b", LastMessageAt: older}, {JID: "z", LastMessageAt: newest}}
	anchored := []ChatSummary{{JID: "a", LastMessageAt: newer}, {JID: "b", LastMessageAt: newer}, {JID: "c", LastMessageAt: older}}

	got := mergeChats(buffered, anchored)

	want := []ChatSummary{
		{JID: "z", LastMessageAt: newest},
		{JID: "a", Title: "Ann", Unread: 4, LastMessageAt: newer}, // the buffer's fields, the anchor's missing time
		{JID: "b", LastMessageAt: older},                          // the buffer's time is kept when it has one
		{JID: "c", LastMessageAt: older},
	}

	if len(got) != len(want) {
		t.Fatalf("mergeChats = %+v, want %d entries", got, len(want))
	}

	for i := range want {
		if got[i].JID != want[i].JID || got[i].Title != want[i].Title || got[i].Unread != want[i].Unread || !got[i].LastMessageAt.Equal(want[i].LastMessageAt) {
			t.Errorf("mergeChats[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestChats_GroupTitleFromStoredName: a group chat takes the name the store
// holds, also when the group list fails right now.
func TestChats_GroupTitleFromStoredName(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	if err := f.st.ReplaceGroupNames(ctx, userID, []store.GroupName{{GroupJID: dirGroupA, Name: nameChess, Members: 2}}); err != nil {
		t.Fatalf("ReplaceGroupNames: %v", err)
	}

	storeAnchors(t, f, userID, store.Anchor{ChatJID: dirGroupA, MsgID: "a1", TS: testNowTS - 5})

	s, c := f.live(t, userID)
	c.GroupsErr = errTestGroups

	list, err := s.Chats(ctx, DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if len(list.Chats) != 1 || list.Chats[0].Title != nameChess || !list.Chats[0].IsGroup {
		t.Errorf("Chats = %+v, want the stored group name", list.Chats)
	}
}

// TestChats_RefreshesGroupsOncePerInterval: the group list is requested on the
// first list call, then again only after the interval, and each answer is the
// whole truth: renamed groups change, groups left disappear.
func TestChats_RefreshesGroupsOncePerInterval(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	storeAnchors(t, f, userID, store.Anchor{ChatJID: dirGroupA, MsgID: "a1", TS: testNowTS - 5})

	s, c := f.live(t, userID)
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, nameChess, 2), groupInfo(t, dirGroupB, "Zumba", 3)}

	list := func() {
		t.Helper()

		if _, err := s.Chats(ctx, DefaultChatsLimit); err != nil {
			t.Fatalf("Chats: %v", err)
		}
	}

	list()
	list()

	if n := c.Count(watest.CallJoinedGroups); n != 1 {
		t.Fatalf("group requests after two calls = %d, want 1", n)
	}

	if got := storedGroups(t, f, userID); !slices.Equal(got, []store.GroupName{{GroupJID: dirGroupA, Name: nameChess, Members: 2}, {GroupJID: dirGroupB, Name: "Zumba", Members: 3}}) {
		t.Errorf("stored groups = %v, want both", got)
	}

	f.clock.Advance(groupRefreshInterval - time.Second)
	list()

	if n := c.Count(watest.CallJoinedGroups); n != 1 {
		t.Errorf("group requests just before the interval = %d, want 1", n)
	}

	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, "Chess club", 2)}

	f.clock.Advance(2 * time.Second)
	list()

	if n := c.Count(watest.CallJoinedGroups); n != 2 {
		t.Errorf("group requests after the interval = %d, want 2", n)
	}

	if got := storedGroups(t, f, userID); !slices.Equal(got, []store.GroupName{{GroupJID: dirGroupA, Name: "Chess club", Members: 2}}) {
		t.Errorf("stored groups = %v, want the rename and the left group gone", got)
	}
}

// TestChats_FailedGroupRefreshKeepsNamesAndWaits: a failed request changes
// nothing stored and is not repeated on the next call.
func TestChats_FailedGroupRefreshKeepsNamesAndWaits(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	if err := f.st.ReplaceGroupNames(ctx, userID, []store.GroupName{{GroupJID: dirGroupA, Name: nameChess, Members: 2}}); err != nil {
		t.Fatalf("ReplaceGroupNames: %v", err)
	}

	storeAnchors(t, f, userID, store.Anchor{ChatJID: dirGroupA, MsgID: "a1", TS: testNowTS - 5})

	s, c := f.live(t, userID)
	c.GroupsErr = errTestGroups

	for range 3 {
		if _, err := s.Chats(ctx, DefaultChatsLimit); err != nil {
			t.Fatalf("Chats: %v", err)
		}
	}

	if n := c.Count(watest.CallJoinedGroups); n != 1 {
		t.Errorf("group requests after a failure = %d, want 1: a failed refresh waits out the interval", n)
	}

	if got := storedGroups(t, f, userID); len(got) != 1 || got[0].Name != nameChess {
		t.Errorf("stored groups = %v, want the stored name kept", got)
	}
}

// TestGroups_StoresTheAnswer: list_groups already asks WhatsApp for the whole
// list, so its answer refreshes the stored names at no extra request.
func TestGroups_StoresTheAnswer(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	s, c := f.live(t, userID)
	c.Groups = []*types.GroupInfo{groupInfo(t, dirGroupA, nameChess, 2)}

	if _, err := s.Groups(context.Background(), 10); err != nil {
		t.Fatalf("Groups: %v", err)
	}

	if n := c.Count(watest.CallJoinedGroups); n != 1 {
		t.Errorf("group requests = %d, want 1", n)
	}

	if got := storedGroups(t, f, userID); !slices.Equal(got, []store.GroupName{{GroupJID: dirGroupA, Name: nameChess, Members: 2}}) {
		t.Errorf("stored groups = %v, want the list's group", got)
	}
}

// TestGroups_FailedListStoresNothing: a failed list must not look like "the
// user left every group".
func TestGroups_FailedListStoresNothing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	ctx := context.Background()

	if err := f.st.ReplaceGroupNames(ctx, userID, []store.GroupName{{GroupJID: dirGroupA, Name: nameChess, Members: 2}}); err != nil {
		t.Fatalf("ReplaceGroupNames: %v", err)
	}

	s, c := f.live(t, userID)
	c.GroupsErr = errTestGroups

	if _, err := s.Groups(ctx, 10); !errors.Is(err, ErrPhoneUnavailable) {
		t.Fatalf("Groups err = %v, want ErrPhoneUnavailable", err)
	}

	if got := storedGroups(t, f, userID); len(got) != 1 {
		t.Errorf("stored groups = %v, want the stored name kept", got)
	}
}

// TestContacts_DoesNotRefreshGroups: only a chat-list call refreshes groups.
func TestContacts_DoesNotRefreshGroups(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	s, c := f.live(t, userID)

	if _, err := s.Contacts(context.Background(), "", 10); err != nil {
		t.Fatalf("Contacts: %v", err)
	}

	if n := c.Count(watest.CallJoinedGroups); n != 0 {
		t.Errorf("group requests = %d, want 0", n)
	}
}
