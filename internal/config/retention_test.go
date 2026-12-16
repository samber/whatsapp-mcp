package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/msgbuf"
)

func TestMessageRetentionBoundsMatchBuffer(t *testing.T) {
	t.Parallel()

	if maxMessageRetention != msgbuf.MaxRetention {
		t.Errorf("maxMessageRetention = %v, msgbuf.MaxRetention = %v: they must not drift", maxMessageRetention, msgbuf.MaxRetention)
	}

	if defaultMessageRetention > maxMessageRetention {
		t.Errorf("default %v exceeds maximum %v", defaultMessageRetention, maxMessageRetention)
	}

	// The buffer panics on a retention it refuses: the smallest accepted value must build.
	now := func() time.Time { return time.Unix(0, 0) }
	msgbuf.New(msgbuf.Config{Retention: minMessageRetention}, now)
	msgbuf.New(msgbuf.Config{Retention: maxMessageRetention}, now)
}

func TestLoad_MessageRetention(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    time.Duration
		wantErr []string
	}{
		{in: "", want: 6 * time.Hour},
		{in: "6h", want: 6 * time.Hour},
		{in: "6h0m0.000000001s", wantErr: []string{testEnvRetention, testAtMost}},
		{in: "7h", wantErr: []string{testAtMost}},
		{in: "5m", want: 5 * time.Minute},
		{in: "5m0.000000001s", want: 5*time.Minute + 1},
		{in: "4m59s", wantErr: []string{testEnvRetention, testAtLeast}},
		{in: "1m", wantErr: []string{testAtLeast}},
		{in: "59s", wantErr: []string{testAtLeast}},
		{in: "0", wantErr: []string{testAtLeast}},
		{in: "-1s", wantErr: []string{testAtLeast}},
		{in: "abc", wantErr: []string{"MESSAGE_RETENTION=2h"}},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()

			cfg, err := Load(CmdServe, withArgs(), envFunc(map[string]string{testEnvRetention: tc.in}))
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("Load accepted %q (retention %v)", tc.in, cfg.MessageRetention)
				}

				for _, w := range tc.wantErr {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("error %q lacks %q", err, w)
					}
				}

				return
			}

			if err != nil {
				t.Fatalf("Load(%q): %v", tc.in, err)
			}

			if cfg.MessageRetention != tc.want {
				t.Errorf("MessageRetention = %v, want %v", cfg.MessageRetention, tc.want)
			}
		})
	}
}

func TestLoad_MessageRetentionFlagBeatsEnv(t *testing.T) {
	t.Parallel()

	cfg, err := Load(CmdServe, withArgs("--message-retention=30m"), envFunc(map[string]string{testEnvRetention: "1h"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.MessageRetention != 30*time.Minute {
		t.Errorf("MessageRetention = %v, want 30m", cfg.MessageRetention)
	}
}

func TestConfig_StringShowsRetention(t *testing.T) {
	t.Parallel()

	cfg := Config{MessageRetention: 90 * time.Minute, ReadOnly: true}

	var logs bytes.Buffer

	slog.New(slog.NewJSONHandler(&logs, nil)).Info("config", slog.Any("cfg", cfg))

	for name, out := range map[string]string{"%v": fmt.Sprintf("%v", cfg), "slog": logs.String()} {
		if !strings.Contains(out, "1h30m0s") {
			t.Errorf("%s lacks the retention: %s", name, out)
		}

		if !strings.Contains(strings.ToLower(out), "read_only") {
			t.Errorf("%s lacks read_only: %s", name, out)
		}
	}
}

func TestConfig_ReadOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    bool
		wantErr bool
	}{
		{in: "", want: false},
		{in: "true", want: true},
		{in: "false", want: false},
		{in: "TRUE", wantErr: true},
		{in: "True", wantErr: true},
		{in: "1", wantErr: true},
		{in: "yes", wantErr: true},
		{in: "t", wantErr: true},
	}
	for _, tc := range tests {
		t.Run("env/"+tc.in, func(t *testing.T) {
			t.Parallel()

			cfg, err := Load(CmdServe, withArgs(), envFunc(map[string]string{"READ_ONLY": tc.in}))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "READ_ONLY=true") {
					t.Fatalf("Load(%q) error = %v, want one with the example READ_ONLY=true", tc.in, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("Load(%q): %v", tc.in, err)
			}

			if cfg.ReadOnly != tc.want {
				t.Errorf("ReadOnly = %v, want %v", cfg.ReadOnly, tc.want)
			}
		})
	}

	t.Run("flag forms", func(t *testing.T) {
		t.Parallel()

		for arg, want := range map[string]bool{"--read-only": true, "--read-only=true": true, "--read-only=false": false} {
			cfg, err := Load(CmdServe, withArgs(arg), envFunc(nil))
			if err != nil {
				t.Fatalf("Load(%s): %v", arg, err)
			}

			if cfg.ReadOnly != want {
				t.Errorf("%s: ReadOnly = %v, want %v", arg, cfg.ReadOnly, want)
			}
		}

		if _, err := Load(CmdServe, withArgs("--read-only=1"), envFunc(nil)); err == nil {
			t.Error("--read-only=1 accepted")
		}

		cfg, err := Load(CmdServe, withArgs("--read-only=false"), envFunc(map[string]string{"READ_ONLY": "true"}))
		if err != nil || cfg.ReadOnly {
			t.Errorf("flag must beat env: ReadOnly = %v, err = %v", cfg.ReadOnly, err)
		}
	})
}

const (
	testEnvRetention = "MESSAGE_RETENTION"
	testEnvAllowlist = "READ_ONLY_ALLOWLIST"
	testAtMost       = "at most 6h"
	testAtLeast      = "at least 5m"
	testEntry1       = "entry 1"
	// testAllowlistExample is the example the allowlist error shows.
	testAllowlistExample = "READ_ONLY_ALLOWLIST=+33612345678"
	testNumberFR         = "+33612345678"
	testNumberDE         = "+4915112345678"
)

func readOnlyEnv(list string) func(string) string {
	return envFunc(map[string]string{"READ_ONLY": "true", testEnvAllowlist: list})
}

func TestConfig_ReadOnlyAllowlist(t *testing.T) {
	t.Parallel()

	many := make([]string, 0, 101)
	for i := range 101 {
		many = append(many, fmt.Sprintf("+3360000%04d", i))
	}

	tests := []struct {
		name      string
		in        string
		wantCount int
		wantErr   []string
		notInErr  []string
	}{
		{name: "empty", in: "", wantCount: 0},
		{name: "one", in: testNumberFR, wantCount: 1},
		{name: "two with spaces", in: " " + testNumberFR + " , " + testNumberDE + " ", wantCount: 2},
		{name: "duplicate", in: testNumberFR + "," + testNumberFR, wantCount: 1},
		{name: "trailing comma", in: testNumberFR + ",", wantCount: 1},
		{name: "100 entries", in: strings.Join(many[:100], ","), wantCount: 100},
		{name: "101 entries", in: strings.Join(many, ","), wantErr: []string{testEnvAllowlist, "at most 100"}},
		{name: "national format", in: "0612345678", wantErr: []string{testEntry1, testAllowlistExample}, notInErr: []string{"0612345678"}},
		{name: "leading zero country", in: "+0123456789", wantErr: []string{testEntry1}, notInErr: []string{"0123456789"}},
		{name: "inner spaces", in: testNumberFR + ",+33 6 12 34 56 78", wantErr: []string{"entry 2"}, notInErr: []string{"33 6 12", "+33 6"}},
		{name: "too long", in: "+1234567890123456", wantErr: []string{testEntry1}, notInErr: []string{"1234567890123456"}},
		{name: "letters", in: "+3361234abcd", wantErr: []string{testEntry1}, notInErr: []string{"abcd"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := Load(CmdServe, withArgs(), readOnlyEnv(tc.in))
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("Load accepted %q", tc.in)
				}

				for _, w := range tc.wantErr {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("error %q lacks %q", err, w)
					}
				}

				for _, n := range tc.notInErr {
					if strings.Contains(err.Error(), n) {
						t.Errorf("error %q leaks %q", err, n)
					}
				}

				return
			}

			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			if len(cfg.ReadOnlyAllowlist) != tc.wantCount {
				t.Errorf("allowlist = %d entries, want %d", len(cfg.ReadOnlyAllowlist), tc.wantCount)
			}
		})
	}

	t.Run("flag form", func(t *testing.T) {
		t.Parallel()

		cfg, err := Load(CmdServe, withArgs("--read-only", "--read-only-allowlist="+testNumberFR), envFunc(nil))
		if err != nil || len(cfg.ReadOnlyAllowlist) != 1 {
			t.Fatalf("cfg = %v, err = %v", cfg.ReadOnlyAllowlist, err)
		}
	})
}

func TestConfig_ReadOnlyAllowed(t *testing.T) {
	t.Parallel()

	cfg, err := Load(CmdServe, withArgs(), readOnlyEnv(testNumberFR))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !cfg.ReadOnlyAllows(testNumberFR) || cfg.ReadOnlyAllows(testNumberDE) || cfg.ReadOnlyAllows("") {
		t.Error("ReadOnlyAllows must match exactly the listed numbers")
	}
}

// digitRun finds 6 or more consecutive digits, enough to catch any fragment
// of a phone number.
var digitRun = regexp.MustCompile(`[0-9]{6,}`)

func TestConfig_AllowlistNeverPrintedOrLogged(t *testing.T) {
	t.Parallel()

	cfg, err := Load(CmdServe, withArgs(), readOnlyEnv(testNumberFR+","+testNumberDE))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	var logs bytes.Buffer

	// The timestamp holds long digit runs of its own.
	noTime := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}

		return a
	}}
	slog.New(slog.NewJSONHandler(&logs, noTime)).Info("config", slog.Any("cfg", cfg))

	outputs := map[string]string{
		"%v": fmt.Sprintf("%v", cfg), "%+v": fmt.Sprintf("%+v", cfg), "%#v": fmt.Sprintf("%#v", cfg),
		"&%+v": fmt.Sprintf("%+v", &cfg), "slog": logs.String(),
	}
	for name, out := range outputs {
		if loc := digitRun.FindString(out); loc != "" {
			t.Errorf("%s prints a digit run %q: %s", name, loc, out)
		}

		if !strings.Contains(out, "read_only_allowlist=2") && !strings.Contains(out, `"read_only_allowlist":2`) {
			t.Errorf("%s lacks the allowlist count: %s", name, out)
		}
	}
}

func TestAllowlist_IgnoredWhenNotReadOnly(t *testing.T) {
	t.Parallel()

	cfg, err := Load(CmdServe, withArgs(), envFunc(map[string]string{testEnvAllowlist: testNumberFR + "," + testNumberDE}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(cfg.ReadOnlyAllowlist) != 0 || cfg.ReadOnlyAllows(testNumberFR) {
		t.Error("allowlist must be unused when READ_ONLY is false")
	}

	if cfg.IgnoredAllowlist != 2 {
		t.Errorf("IgnoredAllowlist = %d, want 2 (count only, for one startup warning)", cfg.IgnoredAllowlist)
	}

	// An invalid list still refuses startup even when ignored: a typo must not hide.
	if _, err := Load(CmdServe, withArgs(), envFunc(map[string]string{testEnvAllowlist: "0612345678"})); err == nil {
		t.Error("an invalid allowlist was accepted while READ_ONLY is false")
	}
}
