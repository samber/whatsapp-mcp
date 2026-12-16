package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// Stop call names recorded by fakeStopper.
const (
	callFlush = "flush"
	callClose = "close"
)

// fakeStopper records the order of the stop calls.
type fakeStopper struct {
	calls    []string
	flushErr error
}

func (f *fakeStopper) FlushAnchors(context.Context) error {
	f.calls = append(f.calls, callFlush)
	return f.flushErr
}

func (f *fakeStopper) Close(time.Time) error {
	f.calls = append(f.calls, callClose)
	return nil
}

// TestStopSessions_FlushesAnchorsBeforeClose: the pending anchors are written
// at the stop, before the sessions close (and so before the store closes),
// without waiting for the batcher's next tick, and again after Close for the
// anchors noted while the sessions were closing.
func TestStopSessions_FlushesAnchorsBeforeClose(t *testing.T) {
	t.Parallel()

	f := &fakeStopper{}
	if err := stopSessions(context.Background(), f, time.Now().Add(time.Second)); err != nil {
		t.Fatalf("stopSessions: %v", err)
	}

	if want := []string{callFlush, callClose, callFlush}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestStopSessions_FlushErrorReturnedAfterClose(t *testing.T) {
	t.Parallel()

	boom := errors.New("disk full")
	f := &fakeStopper{flushErr: boom}

	if err := stopSessions(context.Background(), f, time.Now().Add(time.Second)); !errors.Is(err, boom) {
		t.Errorf("stopSessions err = %v, want the flush error", err)
	}

	if want := []string{callFlush, callClose, callFlush}; !slices.Equal(f.calls, want) {
		t.Errorf("calls = %v, want %v (close and flush again even after a failed flush)", f.calls, want)
	}
}
