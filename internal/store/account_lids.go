package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

const (
	// lidQueryChunk is how many numbers one IN list of GetManyLIDsForPNs holds:
	// well under SQLite's bound-variable limit (32766 in modernc's build, 999 in
	// older ones), whatever the size of a group.
	lidQueryChunk = 500
)

// errInvalidLIDPair refuses a pair whose sides are not a LID and a phone
// number. It does not quote the pair: callers log errors, and a pair holds a
// phone number.
var errInvalidLIDPair = errors.New("store: invalid LID mapping: want a hidden-user JID and a phone-number JID")

// errInvalidLIDQuery refuses a lookup with a JID of the wrong kind, without quoting it.
var errInvalidLIDQuery = errors.New("store: invalid LID lookup: JID of the wrong kind")

const (
	// accountDeleteOtherLID drops, inside one account, the row that holds the
	// number under another LID: a number has one LID (CachedLIDMap's statement,
	// scoped to the account).
	accountDeleteOtherLID = `DELETE FROM account_lid_map WHERE our_jid = ? AND lid <> ? AND pn = ?`
	// accountPutLID writes a pair, replacing the number of an existing LID.
	accountPutLID = `INSERT INTO account_lid_map (our_jid, lid, pn) VALUES (?, ?, ?)
		ON CONFLICT (our_jid, lid) DO UPDATE SET pn = excluded.pn WHERE account_lid_map.pn <> excluded.pn`
	accountGetLIDForPN = `SELECT lid FROM account_lid_map WHERE our_jid = ? AND pn = ?`
	accountGetPNForLID = `SELECT pn FROM account_lid_map WHERE our_jid = ? AND lid = ?`
)

// AccountLIDs is whatsmeow's LIDStore of one linked device: the pairs of
// hidden ids and phone numbers that device learned, read and written under its
// own our_jid. whatsmeow's own store is one map for the whole database, which
// let one account's pairs answer another's lookups. It keeps no cache, so no
// state is shared between accounts or between two stores of one account; it
// runs on the whatsmeow pool, like whatsmeow's own writes, never on the app's
// single connection.
type AccountLIDs struct {
	s   *Store
	our string
}

var _ wastore.LIDStore = (*AccountLIDs)(nil)

// AccountLIDs returns the LID store of the device with JID device. our_jid is
// the string whatsmeow writes in its per-device tables (types.JID.String,
// "user:device@server"), so a device's rows share one spelling.
func (s *Store) AccountLIDs(device types.JID) wastore.LIDStore {
	return &AccountLIDs{s: s, our: device.String()}
}

// validPair reports whether lid and pn are a hidden-user JID and a phone-number JID.
func validPair(lid, pn types.JID) bool {
	return lid.Server == types.HiddenUserServer && pn.Server == types.DefaultUserServer
}

// PutLIDMapping stores one pair, replacing the account's earlier pair of the
// same LID or the same number.
func (a *AccountLIDs) PutLIDMapping(ctx context.Context, lid, pn types.JID) error {
	if !validPair(lid, pn) {
		return errInvalidLIDPair
	}

	return a.put(ctx, []wastore.LIDMapping{{LID: lid, PN: pn}})
}

// PutManyLIDMappings stores the valid pairs in one transaction and skips the
// others, as whatsmeow's own store does. Later pairs win over earlier ones.
func (a *AccountLIDs) PutManyLIDMappings(ctx context.Context, mappings []wastore.LIDMapping) error {
	valid := make([]wastore.LIDMapping, 0, len(mappings))

	for _, m := range mappings {
		if validPair(m.LID, m.PN) {
			valid = append(valid, m)
		}
	}

	if len(valid) == 0 {
		return nil
	}

	return a.put(ctx, valid)
}

func (a *AccountLIDs) put(ctx context.Context, mappings []wastore.LIDMapping) error {
	db, err := a.s.whatsmeowDB()
	if err != nil {
		return err
	}

	return whatsmeowTx(ctx, db, "put LID mappings", func(tx *sql.Tx) error {
		for _, m := range mappings {
			if _, err := tx.ExecContext(ctx, accountDeleteOtherLID, a.our, m.LID.User, m.PN.User); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, accountPutLID, a.our, m.LID.User, m.PN.User); err != nil {
				return err
			}
		}

		return nil
	})
}

// GetLIDForPN returns the LID of a phone-number JID, with its device part, or
// the zero JID when this account has no pair for it.
func (a *AccountLIDs) GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error) {
	if pn.Server != types.DefaultUserServer {
		return types.JID{}, errInvalidLIDQuery
	}

	return a.lookup(ctx, accountGetLIDForPN, pn, types.HiddenUserServer)
}

// GetPNForLID returns the phone-number JID of a LID, with its device part, or
// the zero JID when this account has no pair for it.
func (a *AccountLIDs) GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error) {
	if lid.Server != types.HiddenUserServer {
		return types.JID{}, errInvalidLIDQuery
	}

	return a.lookup(ctx, accountGetPNForLID, lid, types.DefaultUserServer)
}

func (a *AccountLIDs) lookup(ctx context.Context, query string, source types.JID, targetServer string) (types.JID, error) {
	db, err := a.s.whatsmeowDB()
	if err != nil {
		return types.JID{}, err
	}

	var target string

	switch err := db.QueryRowContext(ctx, query, a.our, source.User).Scan(&target); {
	case errors.Is(err, sql.ErrNoRows):
		return types.JID{}, nil
	case err != nil:
		return types.JID{}, fmt.Errorf("store: LID lookup: %w", err)
	}

	return types.JID{User: target, Device: source.Device, Server: targetServer}, nil
}

// GetManyLIDsForPNs returns, per phone-number JID of the input that this
// account has a pair for, its LID JID with the same device part. Numbers
// are read lidQueryChunk at a time.
func (a *AccountLIDs) GetManyLIDsForPNs(ctx context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	if len(pns) == 0 {
		return nil, nil
	}

	db, err := a.s.whatsmeowDB()
	if err != nil {
		return nil, err
	}

	result := make(map[types.JID]types.JID, len(pns))
	devices := make(map[string][]types.JID)
	users := make([]string, 0, len(pns))

	for _, pn := range pns {
		if pn.Server != types.DefaultUserServer {
			continue
		}

		if _, seen := devices[pn.User]; !seen {
			users = append(users, pn.User)
		}

		devices[pn.User] = append(devices[pn.User], pn)
	}

	for start := 0; start < len(users); start += lidQueryChunk {
		chunk := users[start:min(start+lidQueryChunk, len(users))]

		if err := a.readChunk(ctx, db, chunk, func(lid, pn string) {
			for _, dev := range devices[pn] {
				lidDev := dev
				lidDev.Server = types.HiddenUserServer
				lidDev.User = lid
				result[dev] = lidDev
			}
		}); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// lidChunkSQL reads the pairs of one account for the numbers of a JSON array.
const lidChunkSQL = `SELECT lid, pn FROM account_lid_map WHERE our_jid = ? AND pn IN (SELECT value FROM json_each(?))`

// readChunk reads the pairs of one slice of numbers and hands each to visit.
func (a *AccountLIDs) readChunk(ctx context.Context, db *sql.DB, chunk []string, visit func(lid, pn string)) (err error) {
	// One bound JSON array instead of one placeholder per number: the
	// statement text never depends on the input.
	numbers, err := json.Marshal(chunk)
	if err != nil {
		return fmt.Errorf("store: LID lookup: %w", err)
	}

	rows, err := db.QueryContext(ctx, lidChunkSQL, a.our, string(numbers))
	if err != nil {
		return fmt.Errorf("store: LID lookup: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var lid, pn string
		if err := rows.Scan(&lid, &pn); err != nil {
			return fmt.Errorf("store: LID lookup: %w", err)
		}

		visit(lid, pn)
	}

	return rows.Err()
}
