package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

const (
	// lidScanSlice is how many rows one read of the reference scan takes. A
	// slice reads in a few milliseconds, so a writer waiting for the file
	// commits between two slices instead of behind the whole scan.
	lidScanSlice = 5000
	// lidDeleteBatch is how many LID pairs one delete transaction removes: the
	// write lock stays short whatever number of contacts the account had.
	lidDeleteBatch = 500
	// legacyAgentSuffix is the agent part of the pre-v5 JID spelling
	// ("user.0:device@server") whatsmeow once wrote in privacy_tokens.our_jid.
	legacyAgentSuffix = ".0"
)

// refSource is one place that names a JID: a keyset-paged read of the JID
// columns of one table, in rowid order. whatsmeow's tables and the app's are
// rowid tables (none is WITHOUT ROWID).
type refSource struct {
	// query selects rowid, then cols JID columns, with two parameters: the
	// rowid already read, and the slice size.
	query string
	cols  int
}

// whatsmeowRefSources are the whatsmeow columns that keep a LID pair alive,
// the ones the full purge (purgeUnreferencedLIDPairs) reads. Keep both lists
// in step: TestDeleteDevice_MatchesFullPurge compares their results.
var whatsmeowRefSources = []refSource{
	{`SELECT rowid, jid, lid FROM whatsmeow_device WHERE rowid > ? ORDER BY rowid LIMIT ?`, 2},
	{`SELECT rowid, their_id FROM whatsmeow_identity_keys WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
	{`SELECT rowid, their_id FROM whatsmeow_sessions WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
	{`SELECT rowid, chat_id, sender_id FROM whatsmeow_sender_keys WHERE rowid > ? ORDER BY rowid LIMIT ?`, 2},
	{`SELECT rowid, their_jid FROM whatsmeow_contacts WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
	{`SELECT rowid, chat_jid FROM whatsmeow_chat_settings WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
	{`SELECT rowid, chat_jid, sender_jid FROM whatsmeow_message_secrets WHERE rowid > ? ORDER BY rowid LIMIT ?`, 2},
	{`SELECT rowid, their_jid FROM whatsmeow_privacy_tokens WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
	{`SELECT rowid, chat_jid FROM whatsmeow_retry_buffer WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
}

// appRefSources are the app's columns that keep a LID pair alive.
var appRefSources = []refSource{
	{`SELECT rowid, wa_jid, device_jid FROM users WHERE rowid > ? ORDER BY rowid LIMIT ?`, 2},
	{`SELECT rowid, chat_jid FROM chat_anchors WHERE rowid > ? ORDER BY rowid LIMIT ?`, 1},
}

// userPart is the part of a JID or Signal address that whatsmeow_lid_map
// stores: the text before the first '@' (server), then ':' (device), then '_'
// (agent suffix). It is the SQL chain of purgeUnreferencedLIDPairs.
func userPart(v string) string {
	v, _, _ = strings.Cut(v, "@")
	v, _, _ = strings.Cut(v, ":")
	v, _, _ = strings.Cut(v, "_")

	return v
}

// lidPair is one row of whatsmeow_lid_map.
type lidPair struct{ lid, pn string }

// accountNames returns the user parts the rows of one device name, read by
// the primary-key prefix of its JID: the names whose LID pairs the device's
// deletion can orphan. It must run before the device rows are deleted.
func accountNames(ctx context.Context, db *sql.DB, device types.JID) (map[string]struct{}, error) {
	jid, legacy := device.String(), legacyDeviceJID(device)
	names := make(map[string]struct{})

	queries := []struct {
		query string
		args  []any
		cols  int
	}{
		{`SELECT jid, lid FROM whatsmeow_device WHERE jid = ?`, []any{jid}, 2},
		{`SELECT their_id FROM whatsmeow_identity_keys WHERE our_jid = ?`, []any{jid}, 1},
		{`SELECT their_id FROM whatsmeow_sessions WHERE our_jid = ?`, []any{jid}, 1},
		{`SELECT chat_id, sender_id FROM whatsmeow_sender_keys WHERE our_jid = ?`, []any{jid}, 2},
		{`SELECT their_jid FROM whatsmeow_contacts WHERE our_jid = ?`, []any{jid}, 1},
		{`SELECT chat_jid FROM whatsmeow_chat_settings WHERE our_jid = ?`, []any{jid}, 1},
		{`SELECT DISTINCT chat_jid, sender_jid FROM whatsmeow_message_secrets WHERE our_jid = ?`, []any{jid}, 2},
		{`SELECT their_jid FROM whatsmeow_privacy_tokens WHERE our_jid IN (?, ?)`, []any{jid, legacy}, 1},
		{`SELECT DISTINCT chat_jid FROM whatsmeow_retry_buffer WHERE our_jid = ?`, []any{jid}, 1},
	}

	for _, q := range queries {
		if err := collectNames(ctx, db, q.query, q.args, q.cols, func(v string) {
			if name := userPart(v); name != "" {
				names[name] = struct{}{}
			}
		}); err != nil {
			return nil, err
		}
	}

	return names, nil
}

// legacyDeviceJID is the pre-v5 spelling of a device JID, "user.0:device@server".
func legacyDeviceJID(d types.JID) string {
	return fmt.Sprintf("%s%s:%d@%s", d.User, legacyAgentSuffix, d.Device, d.Server)
}

// collectNames runs a read of cols nullable text columns and hands each value
// to visit.
func collectNames(ctx context.Context, db *sql.DB, query string, args []any, cols int, visit func(string)) (err error) {
	// Every caller passes a literal statement; values go through args.
	// bearer:disable go_gosec_sql_concat_sqli
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	vals := make([]sql.NullString, cols)
	dest := make([]any, cols)

	for i := range vals {
		dest[i] = &vals[i]
	}

	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}

		for _, v := range vals {
			if v.Valid {
				visit(v.String)
			}
		}
	}

	return rows.Err()
}

// candidatePairs returns the LID pairs that have a side in names.
func candidatePairs(ctx context.Context, db *sql.DB, names map[string]struct{}) (_ []lidPair, err error) {
	stmt, err := db.PrepareContext(ctx,
		`SELECT lid, pn FROM whatsmeow_lid_map WHERE lid = ? UNION SELECT lid, pn FROM whatsmeow_lid_map WHERE pn = ?`)
	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, stmt.Close()) }()

	seen := make(map[lidPair]struct{})

	var pairs []lidPair

	for name := range names {
		found, err := pairsNamed(ctx, stmt, name)
		if err != nil {
			return nil, err
		}

		for _, p := range found {
			if _, dup := seen[p]; !dup {
				seen[p] = struct{}{}
				pairs = append(pairs, p)
			}
		}
	}

	return pairs, nil
}

// pairsNamed returns the pairs that have name as a side, through the
// statement candidatePairs prepared.
func pairsNamed(ctx context.Context, stmt *sql.Stmt, name string) (_ []lidPair, err error) {
	rows, err := stmt.QueryContext(ctx, name, name)
	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	var found []lidPair

	for rows.Next() {
		var p lidPair
		if err := rows.Scan(&p.lid, &p.pn); err != nil {
			return nil, err
		}

		found = append(found, p)
	}

	return found, rows.Err()
}

// scanSource reads src slice by slice and hands every non-NULL value to
// visit. Each slice is its own short read, so no lock outlives it.
func scanSource(ctx context.Context, db *sql.DB, src refSource, visit func(string)) error {
	var after int64

	for {
		read, last, err := scanSlice(ctx, db, src, after, visit)
		if err != nil {
			return err
		}

		if read < lidScanSlice {
			return nil
		}

		after = last
	}
}

// scanSlice reads one slice of src after the given rowid and returns how many
// rows it read and the last rowid.
func scanSlice(ctx context.Context, db *sql.DB, src refSource, after int64, visit func(string)) (n int, last int64, err error) {
	rows, err := db.QueryContext(ctx, src.query, after, lidScanSlice)
	if err != nil {
		return 0, 0, err
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	vals := make([]sql.NullString, src.cols)
	dest := make([]any, 0, src.cols+1)
	dest = append(dest, &last)

	for i := range vals {
		dest = append(dest, &vals[i])
	}

	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return 0, 0, err
		}

		n++

		for _, v := range vals {
			if v.Valid {
				visit(v.String)
			}
		}
	}

	return n, last, rows.Err()
}

// unreferencedPairs returns the candidate pairs that no row still names. A
// pair stays while either side is named by a remaining row, the rule of the
// full purge. The scan stops as soon as every pair is kept.
func (s *Store) unreferencedPairs(ctx context.Context, wm *sql.DB, pairs []lidPair) ([]lidPair, error) {
	sides := make(map[string][]int, 2*len(pairs))
	kept := make([]bool, len(pairs))

	for i, p := range pairs {
		sides[p.lid] = append(sides[p.lid], i)
		sides[p.pn] = append(sides[p.pn], i)
	}

	left := len(pairs)

	visit := func(v string) {
		for _, i := range sides[userPart(v)] {
			if !kept[i] {
				kept[i] = true
				left--
			}
		}
	}

	scans := []struct {
		db      *sql.DB
		sources []refSource
	}{{wm, whatsmeowRefSources}, {s.db, appRefSources}}

	for _, scan := range scans {
		for _, src := range scan.sources {
			if left == 0 {
				return nil, nil
			}

			if err := scanSource(ctx, scan.db, src, visit); err != nil {
				return nil, err
			}
		}
	}

	var doomed []lidPair

	for i, p := range pairs {
		if !kept[i] {
			doomed = append(doomed, p)
		}
	}

	return doomed, nil
}

// deleteLIDPairs removes the pairs, lidDeleteBatch per transaction.
func deleteLIDPairs(ctx context.Context, db *sql.DB, pairs []lidPair) error {
	for len(pairs) > 0 {
		n := min(lidDeleteBatch, len(pairs))
		batch := pairs[:n]
		pairs = pairs[n:]

		err := whatsmeowTx(ctx, db, "delete lid pairs", func(tx *sql.Tx) error {
			for _, p := range batch {
				if _, err := tx.ExecContext(ctx, `DELETE FROM whatsmeow_lid_map WHERE lid = ? AND pn = ?`, p.lid, p.pn); err != nil {
					return err
				}
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// purgeAccountPairs deletes the LID pairs the account's rows named and no
// remaining row names. It holds no lock across the scan: candidates come from
// the account's own rows by primary key, the other rows are read in short
// slices, and the deletes are short transactions. Another writer that
// commits a reference to a candidate pair while the scan runs can lose that
// pair; whatsmeow stores the pair again from the next message or lookup that
// carries it, as it does for any pair it has not met.
func (s *Store) purgeAccountPairs(ctx context.Context, wm *sql.DB, names map[string]struct{}) error {
	if len(names) == 0 {
		return nil
	}

	pairs, err := candidatePairs(ctx, wm, names)
	if err != nil {
		return fmt.Errorf("candidate lid pairs: %w", err)
	}

	if len(pairs) == 0 {
		return nil
	}

	doomed, err := s.unreferencedPairs(ctx, wm, pairs)
	if err != nil {
		return fmt.Errorf("scan references: %w", err)
	}

	if err := deleteLIDPairs(ctx, wm, doomed); err != nil {
		return fmt.Errorf("delete lid pairs: %w", err)
	}

	return nil
}
