package wa

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// testPhone is a fictional phone number a whatsmeow line could carry.
const testPhone = "+15555550199"

func captureLogger(level slog.Level) (*bytes.Buffer, *slog.Logger) {
	var buf bytes.Buffer

	return &buf, slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level}))
}

func TestLogAdapter_InfoHidesArgs(t *testing.T) {
	t.Parallel()

	buf, log := captureLogger(slog.LevelDebug)
	l := newWALogger(log, "whatsmeow").Sub("client")

	l.Infof("paired with %s", testPhone)
	l.Warnf("failed to send to %s", testPhone)
	l.Errorf("decrypt %s failed", testPhone)

	out := buf.String()
	if strings.Contains(out, testPhone) || strings.Contains(out, "paired with") {
		t.Errorf("log output carries the line or its argument: %s", out)
	}

	if strings.Count(out, `"module":"whatsmeow/client"`) != 3 {
		t.Errorf("want 3 lines naming the module, got: %s", out)
	}

	for _, level := range []string{`"level":"INFO"`, `"level":"WARN"`, `"level":"ERROR"`} {
		if !strings.Contains(out, level) {
			t.Errorf("missing %s in %s", level, out)
		}
	}
}

func TestLogAdapter_DebugForwardsLine(t *testing.T) {
	t.Parallel()

	buf, log := captureLogger(slog.LevelDebug)
	newWALogger(log, "whatsmeow").Debugf("sent %d frames", 3)

	if !strings.Contains(buf.String(), "sent 3 frames") {
		t.Errorf("debug line not forwarded: %s", buf.String())
	}

	quiet, log := captureLogger(slog.LevelInfo)
	newWALogger(log, "whatsmeow").Debugf("sent %s", testPhone)

	if quiet.Len() != 0 {
		t.Errorf("debug line written at info level: %s", quiet.String())
	}
}

func TestSignalLogger_InfoHidesMessage(t *testing.T) {
	t.Parallel()

	buf, log := captureLogger(slog.LevelDebug)
	l := signalLogger{log: log}

	l.Info("SessionCipher.go:10", "session for "+testPhone)
	l.Error("SessionCipher.go:11", "bad mac from "+testPhone)
	l.Debug("SessionCipher.go:12", "debug "+testPhone)

	out := buf.String()
	if strings.Count(out, testPhone) != 1 || !strings.Contains(out, "debug "+testPhone) {
		t.Errorf("want the phone only in the debug line, got: %s", out)
	}
}
