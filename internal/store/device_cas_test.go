package store

import (
	"context"
	"errors"
	"testing"
)

func TestCompareAndSetDevice(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	ctx := context.Background()

	u, err := s.UpsertUser(ctx, jid("cas"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.SetDevice(ctx, u.ID, "d2"); err != nil {
		t.Fatal(err)
	}

	if ok, err := s.CompareAndSetDevice(ctx, u.ID, "d1", "d0"); err != nil || ok {
		t.Errorf("CAS with a stale expected device = %v, %v; want false", ok, err)
	}

	if got, _ := s.Device(ctx, u.ID); got != "d2" {
		t.Errorf("device after a refused CAS = %q, want d2", got)
	}

	if ok, err := s.CompareAndSetDevice(ctx, u.ID, "d2", ""); err != nil || !ok {
		t.Errorf("CAS with the current device = %v, %v; want true", ok, err)
	}

	if got, _ := s.Device(ctx, u.ID); got != "" {
		t.Errorf("device after CAS to empty = %q, want none", got)
	}

	if ok, err := s.CompareAndSetDevice(ctx, u.ID, "", "d3"); err != nil || !ok {
		t.Errorf("CAS from no device = %v, %v; want true", ok, err)
	}

	if _, err := s.CompareAndSetDevice(ctx, "nope", "", "d3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("CAS of an unknown user: err = %v, want ErrNotFound", err)
	}
}
