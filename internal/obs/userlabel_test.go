package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
)

func labeledLogger(t *testing.T, lookup LabelLookup) (*slog.Logger, *bytes.Buffer) {
	t.Helper()

	var buf bytes.Buffer

	l := NewUserLabeler()
	l.SetLookup(lookup)

	return slog.New(l.Wrap(slog.NewJSONHandler(&buf, nil))), &buf
}

func decode(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", buf.String(), err)
	}

	return m
}

func known(id string) (string, bool) {
	if id == "u1" {
		return "ada@example.com", true
	}

	return "", false
}

func TestUserLabeler_AddsUserBesideUserID(t *testing.T) {
	t.Parallel()

	log, buf := labeledLogger(t, known)
	log.InfoContext(context.Background(), "tool call", slog.String("user_id", "u1"))

	m := decode(t, buf)
	if m["user"] != "ada@example.com" || m["user_id"] != "u1" {
		t.Fatalf("record = %v", m)
	}
}

func TestUserLabeler_WithAttrs(t *testing.T) {
	t.Parallel()

	log, buf := labeledLogger(t, known)
	log.With(slog.String("user_id", "u1")).Info("later")

	if m := decode(t, buf); m["user"] != "ada@example.com" {
		t.Fatalf("record = %v", m)
	}
}

func TestUserLabeler_UnknownIDOrNoLookupLeavesRecordAlone(t *testing.T) {
	t.Parallel()

	log, buf := labeledLogger(t, known)
	log.Info("x", slog.String("user_id", "other"))

	if _, ok := decode(t, buf)["user"]; ok {
		t.Fatal("unknown id got a user attribute")
	}

	log, buf = labeledLogger(t, nil)
	log.Info("x", slog.String("user_id", "u1"))

	if _, ok := decode(t, buf)["user"]; ok {
		t.Fatal("no lookup yet, but a user attribute was added")
	}
}

func TestUserLabeler_NoUserIDNoLookupCall(t *testing.T) {
	t.Parallel()

	calls := 0
	log, buf := labeledLogger(t, func(string) (string, bool) { calls++; return "x", true })
	log.Info("x", slog.String("tool", "t"))

	if calls != 0 || decode(t, buf)["user"] != nil {
		t.Fatalf("calls = %d, record = %s", calls, buf.String())
	}
}

func TestUserLabeler_ExistingUserAttributeWins(t *testing.T) {
	t.Parallel()

	log, buf := labeledLogger(t, known)
	log.Info("x", slog.String("user_id", "u1"), slog.String("user", "given"))

	if m := decode(t, buf); m["user"] != "given" {
		t.Fatalf("record = %v", m)
	}
}
