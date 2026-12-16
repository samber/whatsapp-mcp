package wa

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const budgetRetryAfter = 7 * time.Second

// testBudget is a PhoneBudget that allows its first allow calls and counts
// every call.
type testBudget struct {
	mu    sync.Mutex
	allow int
	calls int
}

func (b *testBudget) spend() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.calls++
	if b.calls > b.allow {
		return &ThrottledError{RetryAfter: budgetRetryAfter, Scope: "test"}
	}

	return nil
}

func (b *testBudget) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.calls
}

func phoneRequests(c *watest.Client) int {
	return c.Count(watest.CallRequestHistory) + c.Count(watest.CallRequestRecentChats)
}

// coldCursor is a cursor on a message the buffer does not hold, so a read has
// an anchor but nothing held.
func coldCursor() string { return CursorOf(chatMsg("m9", testNowTS, "x")) }

func TestReadChat_ColdReadSpendsOneTokenPerPhoneRequest(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)
	answerHistory(c, chatMsg("m1", testNowTS-60, "older"))

	b := &testBudget{allow: 10}

	page, err := s.ReadChat(WithPhoneBudget(context.Background(), b.spend), testChatJID().String(), coldCursor(), 5)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if b.count() != 2 || page.PhoneRequests != 2 || phoneRequests(c) != 2 {
		t.Errorf("budget calls %d, page.PhoneRequests %d, phone requests %d; want 2 each (fill plus history)", b.count(), page.PhoneRequests, phoneRequests(c))
	}

	if page.Throttled {
		t.Error("Throttled on a fully served read")
	}
}

func TestReadChat_WarmReadSpendsNothing(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	for i := range 3 {
		c.Emit(liveEvent{Msg: chatMsg("m"+string(rune('a'+i)), testNowTS+int64(i), "x")})
	}

	b := &testBudget{allow: 10}

	page, err := s.ReadChat(WithPhoneBudget(context.Background(), b.spend), testChatJID().String(), "", 2)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if b.count() != 0 || page.PhoneRequests != 0 || phoneRequests(c) != 0 {
		t.Errorf("budget calls %d, page.PhoneRequests %d, phone requests %d; want 0 from the buffer", b.count(), page.PhoneRequests, phoneRequests(c))
	}
}

func TestReadChat_DrainedBudgetServesHeldPageWithoutCallingThePhone(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)
	answerHistory(c, chatMsg("m0", testNowTS-60, "older"))

	for i := range 2 {
		c.Emit(liveEvent{Msg: chatMsg("m"+string(rune('a'+i)), testNowTS+int64(i), "x")})
	}

	drained := &testBudget{}

	page, err := s.ReadChat(WithPhoneBudget(context.Background(), drained.spend), testChatJID().String(), "", 5)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if len(page.Messages) != 2 || !page.Incomplete || !page.Throttled || page.PhoneRequests != 0 {
		t.Errorf("page = %+v, want the 2 held messages, Incomplete, Throttled, no phone request", page)
	}

	if page.NextBefore == "" {
		t.Error("NextBefore empty: a retry could not resume")
	}

	if n := phoneRequests(c); n != 0 {
		t.Errorf("phone requests = %d, want 0 when the budget is spent", n)
	}

	// The denied fill was not counted as attempted: a later call with budget
	// still asks the phone for the chat list.
	ok := &testBudget{allow: 10}
	if _, err := s.ReadChat(WithPhoneBudget(context.Background(), ok.spend), testChatJID().String(), "", 5); err != nil {
		t.Fatalf("second ReadChat: %v", err)
	}

	if got := c.Count(watest.CallRequestRecentChats); got != 1 {
		t.Errorf("recent-chats requests = %d, want 1 once the budget allows", got)
	}
}

func TestReadChat_DrainedBudgetWithNothingHeldIsThrottled(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	_, err := s.ReadChat(WithPhoneBudget(context.Background(), (&testBudget{}).spend), testChatJID().String(), coldCursor(), 5)

	var th *ThrottledError
	if !errors.As(err, &th) || th.RetryAfter != budgetRetryAfter || th.Scope != "test" {
		t.Fatalf("err = %v, want a ThrottledError carrying the delay and scope", err)
	}

	if n := phoneRequests(c); n != 0 {
		t.Errorf("phone requests = %d, want 0", n)
	}
}

func TestReadChat_BudgetCoversFillButNotHistory(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c)
	c.Emit(liveEvent{Msg: chatMsg("ma", testNowTS, "x")})

	b := &testBudget{allow: 1}

	page, err := s.ReadChat(WithPhoneBudget(context.Background(), b.spend), testChatJID().String(), "", 5)
	if err != nil {
		t.Fatalf("ReadChat: %v", err)
	}

	if page.PhoneRequests != 1 || !page.Throttled || !page.Incomplete || c.Count(watest.CallRequestHistory) != 0 {
		t.Errorf("page = %+v, history requests %d; want 1 phone request, throttled, incomplete, no history request", page, c.Count(watest.CallRequestHistory))
	}
}

func TestChats_BudgetDeniedGivesThrottledPartialList(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	c.ContactsMap = dirContacts()

	list, err := s.Chats(WithPhoneBudget(context.Background(), (&testBudget{}).spend), DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if !list.Partial || !list.Throttled || list.PhoneRequests != 0 || phoneRequests(c) != 0 {
		t.Errorf("list = %+v, phone requests %d; want partial, throttled, no request", list, phoneRequests(c))
	}
}

func TestChats_FillSpendsOneToken(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)
	answerRecent(c, historyChat{JID: testChatJID().String(), Msgs: []Message{chatMsg("m1", testNowTS, "hi")}, RawCount: 1})

	b := &testBudget{allow: 5}

	list, err := s.Chats(WithPhoneBudget(context.Background(), b.spend), DefaultChatsLimit)
	if err != nil {
		t.Fatalf("Chats: %v", err)
	}

	if b.count() != 1 || list.PhoneRequests != 1 || list.Throttled {
		t.Errorf("budget calls %d, list = %+v; want 1 token for the fill", b.count(), list)
	}

	// A second call answers from memory: no token.
	list, err = s.Chats(WithPhoneBudget(context.Background(), b.spend), DefaultChatsLimit)
	if err != nil || b.count() != 1 || list.PhoneRequests != 0 {
		t.Errorf("second Chats: err %v, budget calls %d, requests %d; want no further token", err, b.count(), list.PhoneRequests)
	}
}

func TestCursorOf_MatchesThePageCursor(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	for i := range 3 {
		c.Emit(liveEvent{Msg: chatMsg("m"+string(rune('a'+i)), testNowTS+int64(i), "x")})
	}

	page, err := s.ReadChat(context.Background(), testChatJID().String(), "", 2)
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("ReadChat: %+v, %v", page, err)
	}

	if got := CursorOf(page.Messages[0]); got != page.NextBefore {
		t.Errorf("CursorOf(oldest) = %q, want the page cursor %q", got, page.NextBefore)
	}
}

func TestSpendPhoneRequest_NoBudgetAllows(t *testing.T) {
	t.Parallel()

	if err := SpendPhoneRequest(context.Background()); err != nil {
		t.Errorf("SpendPhoneRequest without a budget = %v, want nil", err)
	}

	b := &testBudget{}
	if err := SpendPhoneRequest(WithPhoneBudget(context.Background(), b.spend)); err == nil {
		t.Error("a drained budget allowed the request")
	}
}
