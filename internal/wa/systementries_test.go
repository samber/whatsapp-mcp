package wa

import (
	"maps"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types/events"
)

// stubEntry is a history entry that is a system event: a stub type, no message.
func stubEntry(id string, stub waWeb.WebMessageInfo_StubType) *waHistorySync.HistorySyncMsg {
	e := webMsg(id, uint64(testAnchorTS), false, nil)
	e.Message.MessageStubType = stub.Enum()

	return e
}

// TestClassifyStub: one case per row of the design's mapping, plus stubs the
// mapping does not name.
func TestClassifyStub(t *testing.T) {
	t.Parallel()

	cases := map[waWeb.WebMessageInfo_StubType]string{
		waWeb.WebMessageInfo_E2E_IDENTITY_CHANGED:                SystemSecurity,
		waWeb.WebMessageInfo_E2E_DEVICE_CHANGED:                  SystemDevice,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_ADD:               SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_ADD_REQUEST_JOIN:  SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_ACCEPT:            SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_LINKED_GROUP_JOIN: SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_REMOVE:            SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_LEAVE:             SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_PROMOTE:           SystemGroup,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_DEMOTE:            SystemGroup,
		waWeb.WebMessageInfo_GROUP_CHANGE_SUBJECT:                SystemGroup,
		waWeb.WebMessageInfo_GROUP_CHANGE_DESCRIPTION:            SystemGroup,
		waWeb.WebMessageInfo_CALL_MISSED_VOICE:                   SystemCall,
		waWeb.WebMessageInfo_CALL_MISSED_VIDEO:                   SystemCall,
		waWeb.WebMessageInfo_CALL_MISSED_GROUP_VOICE:             SystemCall,
		waWeb.WebMessageInfo_CALL_MISSED_GROUP_VIDEO:             SystemCall,
		// Named by no row: counted as other.
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_CHANGE_NUMBER: SystemOther,
		waWeb.WebMessageInfo_GROUP_PARTICIPANT_INVITE:        SystemOther,
		waWeb.WebMessageInfo_StubType(9999):                  SystemOther,
	}

	for stub, want := range cases {
		if got := classifyStub(stub); got != want {
			t.Errorf("classifyStub(%d) = %q, want %q", stub, got, want)
		}
	}
}

// TestConvertHistory_CountsSystemEntries: only entries with a stub and no
// message content count; messages, reactions and unstubbed entries do not.
func TestConvertHistory_CountsSystemEntries(t *testing.T) {
	t.Parallel()

	withText := stubEntry("t1", waWeb.WebMessageInfo_E2E_IDENTITY_CHANGED)
	withText.Message.Message = &waE2E.Message{Conversation: new("hello")}

	unknown := webMsg("u1", uint64(testAnchorTS), false, nil)
	unknown.Message.MessageStubType = waWeb.WebMessageInfo_UNKNOWN.Enum()

	conv := &waHistorySync.Conversation{
		ID: new(testChatJID().String()),
		Messages: []*waHistorySync.HistorySyncMsg{
			stubEntry("s1", waWeb.WebMessageInfo_E2E_IDENTITY_CHANGED),
			stubEntry("s2", waWeb.WebMessageInfo_E2E_IDENTITY_CHANGED),
			stubEntry("d1", waWeb.WebMessageInfo_E2E_DEVICE_CHANGED),
			stubEntry("g1", waWeb.WebMessageInfo_GROUP_CHANGE_SUBJECT),
			stubEntry("c1", waWeb.WebMessageInfo_CALL_MISSED_VIDEO),
			stubEntry("o1", waWeb.WebMessageInfo_StubType(2)),
			withText,
			unknown,
			webMsg("r1", uint64(testAnchorTS), false, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: new("+1")}}),
			webMsg("m1", uint64(testAnchorTS), false, &waE2E.Message{Conversation: new("hi")}),
		},
	}

	h := convertHistory(&waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{conv},
	}, testNow())

	want := map[string]int{SystemSecurity: 2, SystemDevice: 1, SystemGroup: 1, SystemCall: 1, SystemOther: 1}
	if !maps.Equal(h.System, want) {
		t.Errorf("System = %v, want %v", h.System, want)
	}

	// The system entries are still no messages: only withText and m1 are kept.
	if got := len(h.Chats[0].Msgs); got != 2 {
		t.Errorf("kept %d messages, want 2", got)
	}

	if got := h.Chats[0].RawCount; got != len(conv.Messages) {
		t.Errorf("RawCount = %d, want %d", got, len(conv.Messages))
	}
}

// TestTranslate_HistoryWithoutSystemEntries: a push of messages only has no
// counts.
func TestTranslate_HistoryWithoutSystemEntries(t *testing.T) {
	t.Parallel()

	conv := &waHistorySync.Conversation{
		ID:       new(testChatJID().String()),
		Messages: []*waHistorySync.HistorySyncMsg{webMsg("m1", uint64(testAnchorTS), false, &waE2E.Message{Conversation: new("hi")})},
	}

	evs := translate(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{conv},
	}}, testNow())

	if h, ok := evs[0].(historyEvent); !ok || len(h.System) != 0 {
		t.Errorf("translate = %#v, want no system entries", evs)
	}
}

// TestHistorySystemEntries_HookCountsAnswersOnly: an answer to a request
// reaches the hook per type, a push at pairing does not.
func TestHistorySystemEntries_HookCountsAnswersOnly(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	var (
		mu  sync.Mutex
		got = map[string]int{}
	)

	f.m.hooks.HistorySystemEntries = func(typ string, n int) {
		mu.Lock()
		defer mu.Unlock()

		got[typ] += n
	}

	_, c := f.live(t, userID)
	sys := map[string]int{SystemSecurity: 3, SystemOther: 1}

	c.Emit(historyEvent{Kind: historyBootstrap, System: map[string]int{SystemSecurity: 5}})
	c.Emit(historyEvent{Kind: historyRecent, System: map[string]int{SystemGroup: 5}})
	c.Emit(historyEvent{Kind: historyPushed, System: map[string]int{SystemCall: 5}})
	c.Emit(historyEvent{Kind: historyOnDemand, System: sys})
	c.Emit(historyEvent{Kind: historyOnDemand})

	mu.Lock()
	defer mu.Unlock()

	if !maps.Equal(got, sys) {
		t.Errorf("hook counts = %v, want %v", got, sys)
	}
}
