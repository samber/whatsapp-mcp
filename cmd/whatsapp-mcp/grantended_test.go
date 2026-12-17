package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/tools"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

type fakeClientScopes struct {
	deleted []string
	err     error
}

func (f *fakeClientScopes) DeleteClientScopes(_ context.Context, userID, clientID string) error {
	f.deleted = append(f.deleted, userID+"|"+clientID)

	return f.err
}

type fakeUnlinker struct {
	calls    []string
	grace    time.Duration
	res      wa.UnlinkResult
	unlinked bool
	err      error
}

func (f *fakeUnlinker) UnlinkIfAbandoned(_ context.Context, userID, exceptClientID string, grace time.Duration) (wa.UnlinkResult, bool, error) {
	f.calls = append(f.calls, userID+"|"+exceptClientID)
	f.grace = grace

	return f.res, f.unlinked, f.err
}

type fakeEndMetrics struct{ results []string }

func (f *fakeEndMetrics) ClientEnded(result string) { f.results = append(f.results, result) }

func newEnder(sc *fakeClientScopes, ul *fakeUnlinker, m *fakeEndMetrics, logs *bytes.Buffer) clientEnder {
	return clientEnder{scopes: sc, unlinker: ul, metrics: m, log: slog.New(slog.NewTextHandler(logs, nil))}
}

// TestClientEnder_ForgetsTheClientThenAsksToUnlink: the ended client's own
// scopes always go; the user goes only when the unlinker says nobody else
// holds the phone. The grace passed is the pairing grace.
func TestClientEnder_ForgetsTheClientThenAsksToUnlink(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		unlinker   fakeUnlinker
		wantResult string
	}{
		{"another client keeps the phone", fakeUnlinker{}, endKept},
		{"last client", fakeUnlinker{unlinked: true, res: wa.UnlinkResult{DeviceLoggedOut: true}}, endUnlinked},
		{"unlink fails", fakeUnlinker{err: errors.New("db down: 33612345678@s.whatsapp.net")}, endError},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			var (
				sc   fakeClientScopes
				m    fakeEndMetrics
				logs bytes.Buffer
			)

			ul := c.unlinker
			newEnder(&sc, &ul, &m, &logs).handle(context.Background(), "u1", "client-a")

			if len(sc.deleted) != 1 || sc.deleted[0] != "u1|client-a" {
				t.Errorf("deleted scopes = %v, want [u1|client-a]", sc.deleted)
			}

			if len(ul.calls) != 1 || ul.calls[0] != "u1|client-a" || ul.grace != pairingGrace {
				t.Errorf("unlink calls = %v with grace %v, want [u1|client-a] with %v", ul.calls, ul.grace, pairingGrace)
			}

			if len(m.results) != 1 || m.results[0] != c.wantResult {
				t.Errorf("metric results = %v, want [%s]", m.results, c.wantResult)
			}

			// The error text of a failed store can quote a JID: logs carry the type.
			if strings.Contains(logs.String(), "s.whatsapp.net") {
				t.Errorf("logs quote an error text: %s", logs.String())
			}
		})
	}
}

// TestClientEnder_ScopeDeleteFailureStillAsksToUnlink: a failed delete of the
// client's scopes never keeps a phone linked that no client holds.
func TestClientEnder_ScopeDeleteFailureStillAsksToUnlink(t *testing.T) {
	t.Parallel()

	var (
		logs bytes.Buffer
		m    fakeEndMetrics
	)

	sc := fakeClientScopes{err: errors.New("disk full")}
	ul := fakeUnlinker{unlinked: true}

	newEnder(&sc, &ul, &m, &logs).handle(context.Background(), "u1", "client-a")

	if len(ul.calls) != 1 {
		t.Fatalf("unlink calls = %v, want one", ul.calls)
	}

	if !strings.Contains(logs.String(), "delete of its scopes failed") {
		t.Errorf("no warning for the failed delete: %s", logs.String())
	}
}

// accountsThatUnlink is tools.Accounts with the unlinking of an abandoned
// user, as the session manager is.
type accountsThatUnlink struct {
	tools.Accounts
	fakeUnlinker
}

// TestClientEndHook_Wiring pins when newApp installs the hook: only when the
// deps can unlink and hold a store, and never over a hook the caller set.
func TestClientEndHook_Wiring(t *testing.T) {
	t.Parallel()

	st := openTestStore(t)
	log := slog.New(slog.DiscardHandler)
	own := func(context.Context, string, string) {}

	if got := clientEndHook(appDeps{st: st, log: log}); got != nil {
		t.Error("hook installed with nothing to unlink with")
	}

	if got := clientEndHook(appDeps{accounts: &accountsThatUnlink{}, log: log}); got != nil {
		t.Error("hook installed with no store")
	}

	if got := clientEndHook(appDeps{st: st, accounts: &accountsThatUnlink{}, log: log}); got == nil {
		t.Error("no hook with a store and an unlinker")
	}

	d := appDeps{st: st, accounts: &accountsThatUnlink{}, log: log}
	d.auth.OnGrantEnded = own

	if got := clientEndHook(d); reflect.ValueOf(got).Pointer() != reflect.ValueOf(own).Pointer() {
		t.Error("the caller's own hook was replaced")
	}
}

// TestClientEnder_NilMetricsIsFine: the metrics are nullable.
func TestClientEnder_NilMetricsIsFine(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	e := clientEnder{scopes: &fakeClientScopes{}, unlinker: &fakeUnlinker{}, log: slog.New(slog.NewTextHandler(&logs, nil))}
	e.handle(context.Background(), "u1", "client-a")
}
