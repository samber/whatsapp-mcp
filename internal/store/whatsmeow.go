package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	// whatsmeowDialect names the SQL dialect whatsmeow applies to modernc's
	// "sqlite" driver; it matches the dialect by name prefix.
	whatsmeowDialect = "sqlite"
	// whatsmeowMaxOpenConns lets a whatsmeow read run beside a write, which a
	// single connection would serialize behind open transactions; the rollback
	// journal and busy_timeout order the writers.
	whatsmeowMaxOpenConns = 4
	// whatsmeowDeviceTable is whatsmeow's table of linked devices, owned by its own migrations.
	whatsmeowDeviceTable = "whatsmeow_device"
	// clearSharedLIDMap empties whatsmeow's own LID table at each start: its
	// rows cannot be attributed to an account and may have been written by one
	// account for all (see AccountLIDs). Each account learns its pairs again
	// from WhatsApp.
	clearSharedLIDMap = `DELETE FROM whatsmeow_lid_map`
	// deleteAccountLIDs removes the LID pairs one device learned.
	deleteAccountLIDs = `DELETE FROM account_lid_map WHERE our_jid = ?`
	// purgeOrphanAccountLIDs removes the LID pairs of devices that no longer
	// exist (a deletion that failed halfway).
	purgeOrphanAccountLIDs = `DELETE FROM account_lid_map WHERE our_jid NOT IN (SELECT jid FROM whatsmeow_device)`
)

// WhatsmeowContainer returns whatsmeow's device store, upgraded to its latest
// schema. It runs on a second *sql.DB over the same file with the same pragmas:
// the app pool holds one connection and whatsmeow opens its own transactions,
// which would deadlock against it. busy_timeout orders the writers of the two
// pools. Calls after the first return the same container.
func (s *Store) WhatsmeowContainer(log waLog.Logger) (*sqlstore.Container, error) {
	s.wmMu.Lock()
	defer s.wmMu.Unlock()

	if s.closed {
		return nil, ErrClosed
	}

	if s.wmContainer != nil {
		return s.wmContainer, nil
	}

	db, err := sql.Open(driverName, s.path+dsnPragmas)
	if err != nil {
		return nil, fmt.Errorf("store: open whatsmeow pool: %w", err)
	}

	db.SetMaxOpenConns(whatsmeowMaxOpenConns)

	c := sqlstore.NewWithDB(db, whatsmeowDialect, log)
	if err := c.Upgrade(context.Background()); err != nil {
		return nil, errors.Join(fmt.Errorf("store: upgrade whatsmeow schema: %w", err), db.Close())
	}

	// whatsmeow's LID map is one table for every account, so its rows belong to
	// no account and one account may have forged them. Devices read and write
	// account_lid_map instead (AccountLIDs); this table stays empty.
	if err := emptySharedLIDMap(context.Background(), db); err != nil {
		return nil, errors.Join(fmt.Errorf("store: empty shared LID map: %w", err), db.Close())
	}

	s.wmDB, s.wmContainer = db, c

	return c, nil
}

// emptySharedLIDMap deletes the rows of whatsmeow's shared LID table. It writes
// nothing when the table is empty, which is every start but the first after an
// upgrade: a read-only start (rekey, which leaves the file as it was on a
// refusal) must not touch the file for nothing.
func emptySharedLIDMap(ctx context.Context, db *sql.DB) error {
	var present int

	switch err := db.QueryRowContext(ctx, `SELECT 1 FROM whatsmeow_lid_map LIMIT 1`).Scan(&present); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}

	_, err := db.ExecContext(ctx, clearSharedLIDMap)

	return err
}

// MaintenanceTx runs fn in one write transaction on the app connection and
// commits only when fn returns nil; any error rolls every change back. It is
// for offline maintenance commands (rekey) that rewrite whatsmeow's tables
// while serve is stopped. fn must not call other Store methods: they wait on
// the same single connection.
func (s *Store) MaintenanceTx(ctx context.Context, fn func(*sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: maintenance: begin: %w", err)
	}

	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: maintenance: commit: %w", err)
	}

	return nil
}

// errMalformedDevice refuses a device id that is not a WhatsApp JID. It does
// not quote the id: callers log the error, and the id holds a phone number.
var errMalformedDevice = errors.New("store: delete device: malformed device JID")

// DeleteDevice removes a whatsmeow device and every whatsmeow row of its
// account. One short transaction deletes the device row (its foreign keys
// cascade to the sessions, keys, contacts, chat settings, message secrets, app
// state, buffers and salt), the device's privacy tokens, which have no
// foreign key, and its account_lid_map rows. Then the leftover LID pairs of
// whatsmeow's shared map (empty since each start) that the account's rows named, and no remaining
// row names, go (purgeAccountPairs): that scan reads in short slices and
// deletes in short batches, so no write lock outlives a few milliseconds
// whatever the size of the database. Pairs no deleted row named are not
// looked at: the hourly sweep (PurgeUnreferenced) removes those. Call it
// after the commit of DeleteUser or DeleteUserIfInactive, with the device JID
// they return; an empty JID is a no-op. deviceJID uses the string form
// whatsmeow stores ("user:device@server", types.JID.String). A failure after
// the first transaction leaves the pairs to the sweep.
func (s *Store) DeleteDevice(ctx context.Context, deviceJID string) error {
	if deviceJID == "" {
		return nil
	}

	jid, err := types.ParseJID(deviceJID)
	if err != nil {
		return errMalformedDevice
	}

	db, err := s.whatsmeowDB()
	if err != nil {
		return err
	}

	// Read before the rows go: the names are the only record of what the
	// account's deletion can orphan.
	names, err := accountNames(ctx, db, jid)
	if err != nil {
		return fmt.Errorf("store: delete device: names: %w", err)
	}

	err = whatsmeowTx(ctx, db, "delete device", func(tx *sql.Tx) error {
		// The same statement whatsmeow's Container.DeleteDevice runs.
		if _, err := tx.ExecContext(ctx, `DELETE FROM whatsmeow_device WHERE jid = ?`, jid.String()); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, deleteAccountLIDs, jid.String()); err != nil {
			return err
		}

		// Both spellings of the device JID: the current one and the pre-v5 one.
		_, err := tx.ExecContext(ctx, `DELETE FROM whatsmeow_privacy_tokens WHERE our_jid IN (?, ?)`,
			jid.String(), legacyDeviceJID(jid))

		return err
	})
	if err != nil {
		return err
	}

	if err := s.purgeAccountPairs(ctx, db, names); err != nil {
		return fmt.Errorf("store: delete device: %w", err)
	}

	return nil
}

// PurgeUnreferenced deletes the whatsmeow rows no remaining device owns or
// names, as purgeUnreferenced describes: the leftovers of a deletion an
// earlier version made, or of one that failed halfway. The hourly sweep runs
// it. It does nothing while whatsmeow's tables do not exist yet.
func (s *Store) PurgeUnreferenced(ctx context.Context) error {
	var tables int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, whatsmeowDeviceTable).Scan(&tables); err != nil {
		return fmt.Errorf("store: purge unreferenced: %w", err)
	}

	if tables == 0 {
		return nil
	}

	db, err := s.whatsmeowDB()
	if err != nil {
		return err
	}

	return whatsmeowTx(ctx, db, "purge unreferenced", func(tx *sql.Tx) error { return purgeUnreferenced(ctx, tx) })
}

// WhatsmeowPool returns the whatsmeow pool, opening and upgrading it first. The
// securestore wrapper runs its one-statement pre-key batch insert on it.
func (s *Store) WhatsmeowPool() (*sql.DB, error) {
	return s.whatsmeowDB()
}

// whatsmeowDB returns the whatsmeow pool, opening and upgrading it first.
func (s *Store) whatsmeowDB() (*sql.DB, error) {
	if _, err := s.WhatsmeowContainer(nil); err != nil {
		return nil, err
	}

	s.wmMu.Lock()
	defer s.wmMu.Unlock()

	return s.wmDB, nil
}

// whatsmeowTx runs fn in one write transaction on the whatsmeow pool: the app
// pool's single connection may be held by a caller's transaction.
func whatsmeowTx(ctx context.Context, db *sql.DB, op string, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: %s: begin: %w", op, err)
	}

	if err := fn(tx); err != nil {
		return errors.Join(fmt.Errorf("store: %s: %w", op, err), tx.Rollback())
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: %s: commit: %w", op, err)
	}

	return nil
}

const (
	// purgeOrphanPrivacyTokens deletes the privacy tokens of devices that no
	// longer exist. whatsmeow_privacy_tokens has no foreign key to
	// whatsmeow_device, so the device delete does not cascade to it. whatsmeow
	// writes our_jid as the device's types.JID.String, the same string as
	// whatsmeow_device.jid; matching every row against the remaining devices,
	// rather than one spelling of the deleted one, also removes rows in the
	// pre-v5 form ("user.0:device@server") and rows of devices deleted before
	// this purge existed.
	purgeOrphanPrivacyTokens = `DELETE FROM whatsmeow_privacy_tokens
		WHERE our_jid IS NULL OR our_jid NOT IN (SELECT jid FROM whatsmeow_device)`

	// purgeUnreferencedLIDPairs deletes the LID-to-phone-number pairs no
	// remaining row names. whatsmeow_lid_map is shared by every device and keyed
	// by none. A pair stays while its lid or its pn appears, as the user part of
	// a JID or Signal address, in one of these columns:
	//   - whatsmeow_device: jid, lid (each remaining account's own pair);
	//   - whatsmeow_identity_keys.their_id, whatsmeow_sessions.their_id;
	//   - whatsmeow_sender_keys: chat_id, sender_id;
	//   - whatsmeow_contacts.their_jid, whatsmeow_chat_settings.chat_jid;
	//   - whatsmeow_message_secrets: chat_jid, sender_jid;
	//   - whatsmeow_privacy_tokens.their_jid (its our_jid is a device's jid once
	//     the orphan tokens are gone);
	//   - whatsmeow_retry_buffer.chat_jid;
	//   - the app's users (wa_jid, device_jid) and chat_anchors.chat_jid.
	// The other whatsmeow tables (pre_keys, app_state_*, nct_salt,
	// event_buffer) hold only their own device's JID, already listed through
	// whatsmeow_device. The user part is the text before the first '@' (JID
	// server), ':' (device) or '_' (Signal agent suffix, "lid_1:0"): lid_map
	// stores bare user parts. Keeping a pair when either
	// side is named is the conservative reading: a pair is only lost when no
	// row of any remaining account could need it.
	purgeUnreferencedLIDPairs = `
		WITH refs(v) AS (
			SELECT jid FROM whatsmeow_device
			UNION SELECT lid FROM whatsmeow_device
			UNION SELECT their_id FROM whatsmeow_identity_keys
			UNION SELECT their_id FROM whatsmeow_sessions
			UNION SELECT chat_id FROM whatsmeow_sender_keys
			UNION SELECT sender_id FROM whatsmeow_sender_keys
			UNION SELECT their_jid FROM whatsmeow_contacts
			UNION SELECT chat_jid FROM whatsmeow_chat_settings
			UNION SELECT chat_jid FROM whatsmeow_message_secrets
			UNION SELECT sender_jid FROM whatsmeow_message_secrets
			UNION SELECT their_jid FROM whatsmeow_privacy_tokens
			UNION SELECT chat_jid FROM whatsmeow_retry_buffer
			UNION SELECT wa_jid FROM users
			UNION SELECT device_jid FROM users
			UNION SELECT chat_jid FROM chat_anchors
		),
		at(v) AS (SELECT CASE WHEN instr(v, '@') > 0 THEN substr(v, 1, instr(v, '@') - 1) ELSE v END FROM refs WHERE v IS NOT NULL),
		dev(v) AS (SELECT CASE WHEN instr(v, ':') > 0 THEN substr(v, 1, instr(v, ':') - 1) ELSE v END FROM at),
		named(v) AS (SELECT CASE WHEN instr(v, '_') > 0 THEN substr(v, 1, instr(v, '_') - 1) ELSE v END FROM dev)
		DELETE FROM whatsmeow_lid_map
		WHERE lid NOT IN (SELECT v FROM named) AND pn NOT IN (SELECT v FROM named)`
)

// purgeUnreferenced deletes, inside tx, the whatsmeow rows that outlive a
// device delete because they have no foreign key to whatsmeow_device: the
// privacy tokens of devices that no longer exist, then the LID pairs no
// remaining row names. The order matters: the tokens are references, so
// stale ones would keep their pairs.
func purgeUnreferenced(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, purgeOrphanPrivacyTokens); err != nil {
		return fmt.Errorf("privacy tokens: %w", err)
	}

	if _, err := tx.ExecContext(ctx, purgeUnreferencedLIDPairs); err != nil {
		return fmt.Errorf("lid map: %w", err)
	}

	if _, err := tx.ExecContext(ctx, purgeOrphanAccountLIDs); err != nil {
		return fmt.Errorf("account lid map: %w", err)
	}

	return nil
}

// OrphanDevices lists the device JIDs whatsmeow holds that no user references:
// the leftovers of a failed pairing or deletion. It compares whatsmeow's jid
// column with users.device_jid as exact strings, so SetDevice must be given the
// string form whatsmeow stores ("user:device@server", types.JID.String);
// any other spelling reads as an orphan. It returns none while whatsmeow's
// tables do not exist yet.
func (s *Store) OrphanDevices(ctx context.Context) (devices []string, err error) {
	var tables int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, whatsmeowDeviceTable).Scan(&tables); err != nil {
		return nil, fmt.Errorf("store: orphan devices: %w", err)
	}

	if tables == 0 {
		return nil, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT jid FROM whatsmeow_device
		 WHERE jid NOT IN (SELECT device_jid FROM users WHERE device_jid IS NOT NULL)
		 ORDER BY jid`)
	if err != nil {
		return nil, fmt.Errorf("store: orphan devices: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return nil, fmt.Errorf("store: orphan devices: %w", err)
		}

		devices = append(devices, jid)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: orphan devices: %w", err)
	}

	return devices, nil
}
