package wa

import (
	"math"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"

	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// testClockTS is the clock of the event translation tests in unix seconds.
	testClockTS = testAnchorTS + 3600
	// testLimitTS is the latest time accepted at testClockTS.
	testLimitTS = testClockTS + int64(store.MaxAnchorClockSkew/time.Second)
	// testMillisTS is a real time in the wrong unit.
	testMillisTS = testAnchorTS * 1000
)

// testNow is the fixed clock of the event translation tests, an hour after the
// newest time their messages carry.
func testNow() time.Time { return time.Unix(testClockTS, 0) }

func TestUnixSeconds_RefusesImpossibleTimes(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		ts   uint64
		want int64
		ok   bool
	}{
		"none":           {0, 0, true},
		"now":            {uint64(testClockTS), testClockTS, true},
		"skew edge":      {uint64(testLimitTS), testLimitTS, true},
		"past the skew":  {uint64(testLimitTS + 1), testLimitTS + 1, false},
		"milliseconds":   {uint64(testMillisTS), testMillisTS, false},
		"largest int64":  {math.MaxInt64, math.MaxInt64, false},
		"wraps negative": {math.MaxInt64 + 1, 0, false},
		"largest uint64": {math.MaxUint64, 0, false},
	}

	for name, tc := range cases {
		if got, ok := unixSeconds(tc.ts, testNow()); got != tc.want || ok != tc.ok {
			t.Errorf("%s: unixSeconds(%d) = %d, %v; want %d, %v", name, tc.ts, got, ok, tc.want, tc.ok)
		}
	}
}

// TestConvertHistory_ImpossibleTimes: a time in milliseconds or past int64 never
// dates its chat, never becomes the paging key, and its message is dropped but
// still counted as sent by the phone.
func TestConvertHistory_ImpossibleTimes(t *testing.T) {
	t.Parallel()

	text := &waE2E.Message{Conversation: new("hi")}

	for name, bad := range map[string]uint64{
		"milliseconds":   uint64(testMillisTS),
		"wraps negative": math.MaxUint64,
	} {
		conv := &waHistorySync.Conversation{
			ID:                    new(testChatJID().String()),
			ConversationTimestamp: new(bad),
			Messages: []*waHistorySync.HistorySyncMsg{
				webMsg("bad", bad, false, text),
				webMsg("good", uint64(testAnchorTS), false, text),
			},
		}

		h := convertHistory(&waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{conv}}, testNow())
		c := h.Chats[0]

		if len(c.Msgs) != 1 || c.Msgs[0].ID != "good" {
			t.Errorf("%s: messages = %+v, want only the one with a real time", name, c.Msgs)
		}

		if want := time.Unix(testAnchorTS, 0); !c.LastAt.Equal(want) {
			t.Errorf("%s: LastAt = %v, want %v", name, c.LastAt, want)
		}

		if want := (rawKey{ID: "good", TS: testAnchorTS}); c.Oldest != want {
			t.Errorf("%s: Oldest = %+v, want %+v", name, c.Oldest, want)
		}

		if c.RawCount != 2 {
			t.Errorf("%s: RawCount = %d, want 2", name, c.RawCount)
		}
	}
}

// TestConvertHistory_ImpossibleOnlyMessage: with no usable message the chat stays
// undated and gives no paging key.
func TestConvertHistory_ImpossibleOnlyMessage(t *testing.T) {
	t.Parallel()

	conv := &waHistorySync.Conversation{
		ID: new(testChatJID().String()),
		Messages: []*waHistorySync.HistorySyncMsg{
			webMsg("bad", uint64(testMillisTS), false, &waE2E.Message{Conversation: new("hi")}),
		},
	}

	c := convertHistory(&waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{conv}}, testNow()).Chats[0]
	if len(c.Msgs) != 0 || !c.LastAt.IsZero() || c.Oldest != (rawKey{}) || c.RawCount != 1 {
		t.Errorf("chat = %+v, want no message, no date, no paging key and RawCount 1", c)
	}
}
