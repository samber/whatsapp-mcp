package limits

import (
	"sync"
	"testing"
	"time"
)

const (
	// testPerHour and testPerDay are small quotas, so the windows are reached in
	// a few takes.
	testPerHour = 3
	testPerDay  = 5
)

func TestSendQuota_HourAndDayWindows(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	q := NewSendQuota(testPerHour, testPerDay, clock.Now)

	for i := range testPerHour {
		if ok, _ := q.Take("u"); !ok {
			t.Fatalf("take %d refused, want allowed", i+1)
		}

		clock.Advance(time.Minute)
	}

	// Hour full: the oldest take was 3 minutes ago, so it leaves the window in 57.
	ok, retry := q.Take("u")
	if ok || retry != 57*time.Minute {
		t.Fatalf("4th take in the hour = %v, %v; want refused, retry 57m", ok, retry)
	}

	// Another user has its own quota.
	if ok, _ := q.Take("other"); !ok {
		t.Fatal("another user refused, want allowed")
	}

	// One second before the oldest leaves the hour: still refused.
	clock.Advance(57*time.Minute - time.Second)

	if ok, retry := q.Take("u"); ok || retry != time.Second {
		t.Fatalf("take 1 s before the window = %v, %v; want refused, retry 1s", ok, retry)
	}

	clock.Advance(time.Second)

	// 4th and 5th takes of the day fit (the first left the hour window).
	if ok, _ := q.Take("u"); !ok {
		t.Fatal("take once the oldest left the hour refused")
	}

	clock.Advance(2 * time.Hour)

	if ok, _ := q.Take("u"); !ok {
		t.Fatal("5th take of the day refused")
	}

	clock.Advance(2 * time.Hour)

	// Day full: 5 takes in the last 24 h, the oldest at 12:00, now 17:00.
	start := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

	ok, retry = q.Take("u")
	if want := start.Add(24 * time.Hour).Sub(clock.Now()); ok || retry != want {
		t.Fatalf("6th take of the day = %v, %v; want refused, retry %v", ok, retry, want)
	}

	// The refusal consumed nothing: once the first take leaves the day, one fits.
	clock.Advance(retry)

	if ok, _ := q.Take("u"); !ok {
		t.Fatal("take once the oldest left the day refused")
	}
}

// TestSendQuota_RefusalsAreFree checks that a refused take records nothing: a
// caller hammering a full quota does not push its own retry time back.
func TestSendQuota_RefusalsAreFree(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	q := NewSendQuota(1, testPerDay, clock.Now)

	if ok, _ := q.Take("u"); !ok {
		t.Fatal("first take refused")
	}

	for range 10 {
		q.Take("u")
	}

	clock.Advance(time.Hour)

	if ok, _ := q.Take("u"); !ok {
		t.Fatal("take after the hour refused: refusals were recorded")
	}
}

// TestSendQuota_ForgetsIdleUsers checks that users with no take in the last
// day are dropped, so the map does not grow with every user ever seen.
func TestSendQuota_ForgetsIdleUsers(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	q := NewSendQuota(testPerHour, testPerDay, clock.Now)

	q.Take("idle")
	clock.Advance(sendDayWindow + sweepEvery)
	q.Take("active")

	if n := q.users(); n != 1 {
		t.Fatalf("users held = %d, want 1 (idle user dropped)", n)
	}
}

func TestSendQuota_ConcurrentTakesNeverExceed(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	q := NewSendQuota(testPerHour, testPerDay, clock.Now)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		granted int
	)

	for range 20 {
		wg.Go(func() {
			if ok, _ := q.Take("u"); ok {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	if granted != testPerHour {
		t.Fatalf("granted %d concurrent takes, want %d", granted, testPerHour)
	}
}

func TestNewSendQuota_RefusesNonPositive(t *testing.T) {
	t.Parallel()

	for _, c := range [][2]int{{0, 1}, {1, 0}, {-1, 5}, {6, 5}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("NewSendQuota(%d, %d) did not panic", c[0], c[1])
				}
			}()

			NewSendQuota(c[0], c[1], time.Now)
		}()
	}
}

// TestTakeAll_RefusalSpendsNoSlot checks that a send refused by one quota
// spends no slot of the others.
func TestTakeAll_RefusalSpendsNoSlot(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	user := NewSendQuota(testPerHour, testPerDay, clock.Now)
	global := NewSendQuota(1, testPerDay, clock.Now)

	if ok, _ := TakeAll(QuotaSlot{user, "u"}, QuotaSlot{global, ""}); !ok {
		t.Fatal("first send refused")
	}

	// The global quota is full: the user's quota must stay untouched.
	ok, retry := TakeAll(QuotaSlot{user, "u"}, QuotaSlot{global, ""})
	if ok || retry != time.Hour {
		t.Fatalf("second send = %v, %v; want refused, retry 1h", ok, retry)
	}

	for i := range testPerHour - 1 {
		if ok, _ := user.Take("u"); !ok {
			t.Fatalf("user take %d refused: the refused send spent a user slot", i+1)
		}
	}

	// And the first quota refusing leaves the second untouched.
	fullUser := NewSendQuota(1, testPerDay, clock.Now)
	fullUser.Take("v")

	other := NewSendQuota(1, testPerDay, clock.Now)

	if ok, _ := TakeAll(QuotaSlot{fullUser, "v"}, QuotaSlot{other, ""}); ok {
		t.Fatal("send past the user quota allowed")
	}

	if ok, _ := other.Take(""); !ok {
		t.Fatal("the refused send spent a slot of the second quota")
	}
}
