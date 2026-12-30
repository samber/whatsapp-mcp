package store

import (
	"context"
	"testing"
	"time"
)

const (
	// testAccountJID is a made-up account JID; its user part is a fake number.
	testAccountJID = "33612345678@s.whatsapp.net"
	// testAccountLabel is testAccountJID masked: first 2 and last 4 digits kept.
	testAccountLabel = "+33*****5678"
)

func TestMaskAccount(t *testing.T) {
	t.Parallel()

	for jid, want := range map[string]string{
		testAccountJID:                     testAccountLabel,
		"33612345678:7@s.whatsapp.net":     testAccountLabel,
		"4915123456789.0:3@s.whatsapp.net": "+49*******6789",
		"123456789@s.whatsapp.net":         "+12***6789",
		"12345678@s.whatsapp.net":          "",
		"abc123456789@s.whatsapp.net":      "",
		"33612345678@lid":                  "",
		"33612345678":                      "",
		"":                                 "",
	} {
		if got := maskAccount(jid); got != want {
			t.Errorf("maskAccount(%q) = %q, want %q", jid, got, want)
		}
	}
}

func TestUserLabel_FollowsSignInAndDeletion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	if _, ok := s.UserLabel("nobody"); ok {
		t.Fatal("unknown id has a label")
	}

	u, err := s.UpsertUser(ctx, testAccountJID)
	if err != nil {
		t.Fatal(err)
	}

	if got, ok := s.UserLabel(u.ID); !ok || got != testAccountLabel {
		t.Fatalf("label = %q, %v", got, ok)
	}

	now := time.Now()
	s.now = func() time.Time { return now }

	if _, err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}

	if _, ok := s.UserLabel(u.ID); !ok {
		t.Fatal("label gone at once: the unlink log line would lose it")
	}

	now = now.Add(labelGrace + time.Second)

	if _, err := s.UpsertUser(ctx, "34612345678@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}

	if _, ok := s.UserLabel(u.ID); ok {
		t.Fatal("label of a deleted user kept past the grace period")
	}
}

func TestUserLabel_LoadedAtOpen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, testAccountJID)
	if err != nil {
		t.Fatal(err)
	}

	s.labels = userLabels{m: map[string]labelEntry{}}

	if err := s.loadLabels(ctx); err != nil {
		t.Fatal(err)
	}

	if got, _ := s.UserLabel(u.ID); got != testAccountLabel {
		t.Fatalf("label = %q", got)
	}
}
