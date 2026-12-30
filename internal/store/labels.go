package store

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// labelGrace is how long a deleted user's label stays in memory: log lines
// written just after the deletion ("user disconnected") still name the user.
const labelGrace = 5 * time.Minute

type labelEntry struct {
	label string
	// gone is the deletion time; zero while the user exists.
	gone time.Time
}

// userLabels maps user ids to the label logs show beside them. It lives in
// memory only, so a log line never waits for the database, whose single
// connection a transaction may hold.
type userLabels struct {
	mu sync.RWMutex
	m  map[string]labelEntry
}

const (
	// maskedHead and maskedTail are the digits of the account number a label
	// keeps: enough to tell users apart in a log, too few to dial.
	maskedHead = 2
	maskedTail = 4
	// minAccountDigits keeps at least 3 digits hidden between the head and the
	// tail: a shorter user part gets no label, so a short number is never shown
	// almost whole. Real numbers have 9 digits or more.
	minAccountDigits = maskedHead + maskedTail + 3
	// maskChar replaces every digit between the kept head and tail.
	maskChar = "*"
)

// userLabel is the one place that decides what a log line shows for a user: the
// account's phone number with all but its first 2 and last 4 digits hidden.
func userLabel(u User) string { return maskAccount(u.WAJID) }

// maskAccount masks the phone number inside an account JID (+33*****5678). A JID
// of another server or with a user part that is not a number gets no label, so
// nothing but a masked number is ever returned.
func maskAccount(waJID string) string {
	local, server, ok := strings.Cut(waJID, "@")
	if !ok || "@"+server != userJIDSuffix {
		return ""
	}

	local, _, _ = strings.Cut(local, ":")
	local, _, _ = strings.Cut(local, ".")

	if len(local) < minAccountDigits || strings.Trim(local, "0123456789") != "" {
		return ""
	}

	return e164Prefix + local[:maskedHead] + strings.Repeat(maskChar, len(local)-maskedHead-maskedTail) + local[len(local)-maskedTail:]
}

// UserLabel returns the human-readable label of a user for logs, or false for an
// unknown id. It answers from memory and never touches the database.
func (s *Store) UserLabel(id string) (string, bool) {
	s.labels.mu.RLock()
	defer s.labels.mu.RUnlock()

	e, ok := s.labels.m[id]

	return e.label, ok && e.label != ""
}

// rememberUser records the label of a user who just signed in.
func (s *Store) rememberUser(u User) {
	s.labels.mu.Lock()
	defer s.labels.mu.Unlock()

	s.sweepLabelsLocked()
	s.labels.m[u.ID] = labelEntry{label: userLabel(u)}
}

// retireUser marks a deleted user's label for removal after labelGrace.
func (s *Store) retireUser(id string) {
	s.labels.mu.Lock()
	defer s.labels.mu.Unlock()

	if e, ok := s.labels.m[id]; ok {
		e.gone = s.now()
		s.labels.m[id] = e
	}
}

func (s *Store) sweepLabelsLocked() {
	cutoff := s.now().Add(-labelGrace)

	for id, e := range s.labels.m {
		if !e.gone.IsZero() && e.gone.Before(cutoff) {
			delete(s.labels.m, id)
		}
	}
}

// loadLabels fills the labels of every stored user, at startup.
func (s *Store) loadLabels(ctx context.Context) (err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+` FROM users`)
	if err != nil {
		return fmt.Errorf("store: load user labels: %w", err)
	}

	users, err := collectUsers(rows)
	if err != nil {
		return fmt.Errorf("store: load user labels: %w", err)
	}

	for _, u := range users {
		s.rememberUser(u)
	}

	return nil
}
