package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/store"
)

// labelTestJID is a made-up account JID; labelTestMasked is its logged form.
const (
	labelTestJID    = "33612345678@s.whatsapp.net"
	labelTestMasked = `"user":"+33*****5678"`
)

//nolint:paralleltest // newLogger replaces the process default logger.
func TestNewLogger_LabelsUserWithMaskedNumber(t *testing.T) {
	ctx := context.Background()

	keys, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	kr, err := crypto.ParseKeyring(keys)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data", "db.sqlite"), kr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	var out bytes.Buffer

	log, labeler := newLogger(&out, slog.LevelInfo)
	labeler.SetLookup(st.UserLabel)

	u, err := st.UpsertUser(ctx, labelTestJID)
	if err != nil {
		t.Fatal(err)
	}

	log.InfoContext(ctx, "tool call", slog.String("user_id", u.ID))
	log.With(slog.String("user_id", u.ID)).InfoContext(ctx, "user disconnected")

	got := out.String()
	if strings.Count(got, labelTestMasked) != 2 {
		t.Fatalf("both lines must carry the masked number, got:\n%s", got)
	}

	if strings.Contains(got, "33612345678") {
		t.Fatalf("the full number reached the log:\n%s", got)
	}
}
