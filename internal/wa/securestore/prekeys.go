package securestore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/util/keys"
)

const (
	// preKeyPrivLen is the length of a stored pre-key private key.
	preKeyPrivLen = 32
	// preKeyRowArgs is the values bound per row: jid, key id and key.
	preKeyRowArgs = 3
	// maxPreKeyBatch bounds one batch insert. Each row binds preKeyRowArgs
	// values and SQLite refuses more than 32766 per statement, so 10000 rows
	// (30000 values) fit. whatsmeow asks for 812 at most.
	maxPreKeyBatch = 10000

	// selectUnuploadedPreKeys, selectLastPreKeyID and insertPreKeysPrefix are
	// whatsmeow's own pre-key queries (store/sqlstore, schema v16), in `?` form.
	selectUnuploadedPreKeys = `SELECT key_id, key FROM whatsmeow_pre_keys WHERE jid=? AND uploaded=false ORDER BY key_id LIMIT ?`
	selectLastPreKeyID      = `SELECT MAX(key_id) FROM whatsmeow_pre_keys WHERE jid=?`
	insertPreKeysPrefix     = `INSERT INTO whatsmeow_pre_keys (jid, key_id, key, uploaded) VALUES `
	// preKeyRowSQL is one row of the batch: the jid, key id and key are bound,
	// uploaded is false because the caller uploads the batch next.
	preKeyRowSQL = `(?, ?, ?, false)`
)

// errPreKeyBatch reports a pre-key request the wrapper refuses.
var errPreKeyBatch = errors.New("securestore: pre-key batch too large")

// errPreKeyLength reports a stored pre-key that is not 32 bytes.
var errPreKeyLength = errors.New("securestore: stored pre-key has an invalid length")

// GetOrGenPreKeys returns count unuploaded pre-keys, generating the missing
// ones. whatsmeow commits one INSERT per generated key: the first pairing asks
// for 812, which is 812 fsyncs holding the write lock, long enough to starve
// the app's own writers past their busy timeout. Here the missing keys go in
// one INSERT statement, so the batch commits once, and a failure stores none
// of it. The reads before it commit nothing.
//
// preKeyMu keeps two generators from picking the same next key id; every
// generator of this store takes it. This path takes none of whatsmeow's own
// locks, so it cannot wait on a lock a writer holds while it waits for this
// one's write lock.
func (s *Store) GetOrGenPreKeys(ctx context.Context, count uint32) ([]*keys.PreKey, error) {
	if count > maxPreKeyBatch {
		return nil, fmt.Errorf("%w: %d keys, at most %d", errPreKeyBatch, count, maxPreKeyBatch)
	}

	s.preKeyMu.Lock()
	defer s.preKeyMu.Unlock()

	out, err := s.unuploadedPreKeys(ctx, count)
	if err != nil {
		return nil, err
	}

	missing := int(count) - len(out)
	if missing <= 0 {
		return out, nil
	}

	next, err := s.nextPreKeyID(ctx)
	if err != nil {
		return nil, err
	}

	fresh := make([]*keys.PreKey, missing)
	for i := range fresh {
		fresh[i] = keys.NewPreKey(next + uint32(i))
	}

	if err := s.insertPreKeys(ctx, fresh); err != nil {
		return nil, fmt.Errorf("securestore: store pre-keys: %w", err)
	}

	return append(out, fresh...), nil
}

// GenOnePreKey generates one pre-key already marked uploaded, as whatsmeow
// does. It is whatsmeow's own single INSERT, run under preKeyMu so it cannot
// pick the id GetOrGenPreKeys is about to insert.
func (s *Store) GenOnePreKey(ctx context.Context) (*keys.PreKey, error) {
	s.preKeyMu.Lock()
	defer s.preKeyMu.Unlock()

	return s.SQLStore.GenOnePreKey(ctx)
}

// unuploadedPreKeys reads up to count stored pre-keys not yet uploaded.
func (s *Store) unuploadedPreKeys(ctx context.Context, count uint32) ([]*keys.PreKey, error) {
	rows, err := s.db.QueryContext(ctx, selectUnuploadedPreKeys, s.JID, count)
	if err != nil {
		return nil, fmt.Errorf("securestore: query existing pre-keys: %w", err)
	}

	defer func() { _ = rows.Close() }()

	out := make([]*keys.PreKey, 0, count)

	for rows.Next() {
		var (
			id   uint32
			priv []byte
		)

		if err := rows.Scan(&id, &priv); err != nil {
			return nil, fmt.Errorf("securestore: scan pre-key: %w", err)
		}

		if len(priv) != preKeyPrivLen {
			return nil, errPreKeyLength
		}

		out = append(out, &keys.PreKey{KeyPair: *keys.NewKeyPairFromPrivateKey([preKeyPrivLen]byte(priv)), KeyID: id})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("securestore: read pre-keys: %w", err)
	}

	return out, nil
}

// nextPreKeyID returns the id after the highest stored one, 1 when none.
func (s *Store) nextPreKeyID(ctx context.Context) (uint32, error) {
	var last *uint32

	if err := s.db.QueryRowContext(ctx, selectLastPreKeyID, s.JID).Scan(&last); err != nil {
		return 0, fmt.Errorf("securestore: query next pre-key id: %w", err)
	}

	if last == nil {
		return 1, nil
	}

	return *last + 1, nil
}

// insertPreKeys stores ks, not uploaded, in one INSERT statement: one commit.
func (s *Store) insertPreKeys(ctx context.Context, ks []*keys.PreKey) error {
	var q strings.Builder

	q.WriteString(insertPreKeysPrefix)

	args := make([]any, 0, len(ks)*preKeyRowArgs)

	for i, k := range ks {
		if i > 0 {
			q.WriteString(", ")
		}

		q.WriteString(preKeyRowSQL)

		args = append(args, s.JID, k.KeyID, k.Priv[:])
	}

	// The statement is built from a fixed template and ? placeholders only; the key ids and keys are bound arguments.
	// bearer:disable go_gosec_sql_concat_sqli
	_, err := s.db.ExecContext(ctx, q.String(), args...)

	return err
}
