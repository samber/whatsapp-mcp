// Package securestore wraps whatsmeow's SQL store so the session secrets it
// keeps in six blob columns are sealed with the app keyring (AES-256-GCM)
// before they reach the database. Everything else whatsmeow stores, the
// device row and pre-keys included, stays in clear: whatsmeow writes those
// itself, behind length CHECKs, where no wrapper can reach them.
//
// Each blob is bound to its table and column, never to its row:
// MigratePNToLID copies session and sender-key blobs between addresses in SQL,
// and a row-bound blob would stop decrypting there. The account (our_jid) is
// not bound either. So someone with write access to the database file can
// copy one account's secret into another account's row of the same table,
// and it decrypts there. That limit is accepted: the same access already
// reads the device private keys and pre-keys, which stay in clear.
//
// A value that does not
// decrypt is refused (ErrUnreadable), never returned as is: nothing was ever
// stored in clear by design, so such a value means a write bypassed the
// wrapper, the file was altered, or its key left ENCRYPTION_KEYS.
package securestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"

	"github.com/samber/whatsapp-mcp/internal/crypto"
)

// altTries is the most alternate spellings GetMessageSecret tries: the chat's,
// the sender's, both.
const altTries = 3

// ErrUnreadable reports a stored secret that does not decrypt. The error
// names the table and column, never the value or the row's address.
var ErrUnreadable = errors.New("securestore: stored secret does not decrypt")

// column names one encrypted blob column; the pair is the blob's AAD.
type column struct {
	table, name string
}

// The six encrypted columns (whatsmeow schema v16). No sqlstore query compares
// them in SQL or checks their length, so ciphertext breaks no lookup.
var (
	colSession         = column{"whatsmeow_sessions", "session"}
	colSenderKey       = column{"whatsmeow_sender_keys", "sender_key"}
	colAppStateSyncKey = column{"whatsmeow_app_state_sync_keys", "key_data"}
	colMessageSecret   = column{"whatsmeow_message_secrets", "key"}
	colPrivacyToken    = column{"whatsmeow_privacy_tokens", "token"}
	colNCTSalt         = column{"whatsmeow_nct_salt", "salt"}
)

// sealedColumns lists every encrypted column, for Rekey.
var sealedColumns = []column{colSession, colSenderKey, colAppStateSyncKey, colMessageSecret, colPrivacyToken, colNCTSalt}

// Store is whatsmeow's SQLStore with some methods overridden: those that read
// or write an encrypted column, and the two pre-key generators, overridden for
// commit batching and lock order, not encryption (pre-keys stay in clear).
// Every other method is the embedded one.
type Store struct {
	*sqlstore.SQLStore

	kr *crypto.Keyring
	// preKeyMu orders pre-key generation. GetOrGenPreKeys runs in one write
	// transaction, which takes the SQLite write lock at its first statement,
	// then whatsmeow's own preKeyLock (unexported, taken by both generators).
	// GenOnePreKey takes preKeyLock, then its INSERT needs the write lock. Run
	// together, each would hold what the other waits for until the busy
	// timeout. Both generators therefore take preKeyMu first, and
	// GetOrGenPreKeys keeps it until its transaction has ended. The order is
	// always preKeyMu, write transaction, preKeyLock.
	preKeyMu sync.Mutex
	// lids is the account's own LID store, the one the device holds. The
	// alternate-id lookups of GetMessageSecret and GetPrivacyToken go through
	// it: whatsmeow's SQL for them reads its shared LID table instead.
	lids wastore.LIDStore
}

var _ wastore.AllSessionSpecificStores = (*Store)(nil)

// Wrap returns inner sealing and opening its secret columns with kr, and
// resolving alternate ids (LID or phone number) through lids, the account's
// own LID store.
func Wrap(inner *sqlstore.SQLStore, kr *crypto.Keyring, lids wastore.LIDStore) *Store {
	return &Store{SQLStore: inner, kr: kr, lids: lids}
}

// GetOrGenPreKeys returns count unuploaded pre-keys, generating the missing
// ones. whatsmeow commits one INSERT per generated key: the first pairing asks
// for 812, which is 812 fsyncs holding the write lock, long enough to starve
// the app's own writers past their busy timeout. It runs in one transaction
// here, so the batch commits once and a failure stores none of it.
func (s *Store) GetOrGenPreKeys(ctx context.Context, count uint32) ([]*keys.PreKey, error) {
	s.preKeyMu.Lock()
	defer s.preKeyMu.Unlock()

	var out []*keys.PreKey

	err := s.DoDecryptionTxn(ctx, func(txCtx context.Context) error {
		ks, err := s.SQLStore.GetOrGenPreKeys(txCtx, count)
		if err != nil {
			return err
		}

		out = ks

		return nil
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// GenOnePreKey generates one pre-key: a single INSERT, so no transaction. It
// only takes preKeyMu, to keep the lock order of preKeyMu's comment.
func (s *Store) GenOnePreKey(ctx context.Context) (*keys.PreKey, error) {
	s.preKeyMu.Lock()
	defer s.preKeyMu.Unlock()

	return s.SQLStore.GenOnePreKey(ctx)
}

// seal encrypts v for col. nil stays nil, so a missing value stays missing
// (NULL) instead of becoming an encrypted empty one.
func seal(kr *crypto.Keyring, v []byte, col column) ([]byte, error) {
	if v == nil {
		return nil, nil
	}

	ct, err := kr.EncryptBlob(v, col.table, col.name)
	if err != nil {
		return nil, fmt.Errorf("securestore: seal %s.%s: %w", col.table, col.name, err)
	}

	return ct, nil
}

// open decrypts a stored value of col. nil (no row, or NULL) stays nil. The
// cause is not wrapped: for a value never encrypted, the crypto error could
// quote bytes of it as a key id.
func open(kr *crypto.Keyring, v []byte, col column) ([]byte, error) {
	if v == nil {
		return nil, nil
	}

	pt, err := kr.DecryptBlob(v, col.table, col.name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s.%s: written without encryption, altered, or sealed by a key no longer in ENCRYPTION_KEYS",
			ErrUnreadable, col.table, col.name)
	}

	return pt, nil
}

// GetSession returns the decrypted session at address, nil when none.
func (s *Store) GetSession(ctx context.Context, address string) ([]byte, error) {
	v, err := s.SQLStore.GetSession(ctx, address)
	if err != nil {
		return nil, err
	}

	return open(s.kr, v, colSession)
}

// GetManySessions returns the decrypted sessions; missing addresses map to nil.
func (s *Store) GetManySessions(ctx context.Context, addresses []string) (map[string][]byte, error) {
	sessions, err := s.SQLStore.GetManySessions(ctx, addresses)
	if err != nil {
		return nil, err
	}

	for addr, v := range sessions {
		pt, err := open(s.kr, v, colSession)
		if err != nil {
			return nil, err
		}

		sessions[addr] = pt
	}

	return sessions, nil
}

// PutSession stores session encrypted.
func (s *Store) PutSession(ctx context.Context, address string, session []byte) error {
	ct, err := seal(s.kr, session, colSession)
	if err != nil {
		return err
	}

	return s.SQLStore.PutSession(ctx, address, ct)
}

// PutManySessions stores every session encrypted, in whatsmeow's one transaction.
func (s *Store) PutManySessions(ctx context.Context, sessions map[string][]byte) error {
	sealed := make(map[string][]byte, len(sessions))

	for addr, v := range sessions {
		ct, err := seal(s.kr, v, colSession)
		if err != nil {
			return err
		}

		sealed[addr] = ct
	}

	return s.SQLStore.PutManySessions(ctx, sealed)
}

// PutSenderKey stores a group sender key encrypted.
func (s *Store) PutSenderKey(ctx context.Context, group, user string, session []byte) error {
	ct, err := seal(s.kr, session, colSenderKey)
	if err != nil {
		return err
	}

	return s.SQLStore.PutSenderKey(ctx, group, user, ct)
}

// GetSenderKey returns the decrypted sender key, nil when none.
func (s *Store) GetSenderKey(ctx context.Context, group, user string) ([]byte, error) {
	v, err := s.SQLStore.GetSenderKey(ctx, group, user)
	if err != nil {
		return nil, err
	}

	return open(s.kr, v, colSenderKey)
}

// PutAppStateSyncKey stores the key with its Data encrypted; the fingerprint
// and timestamp stay in clear (whatsmeow compares the timestamp in SQL).
func (s *Store) PutAppStateSyncKey(ctx context.Context, id []byte, key wastore.AppStateSyncKey) error {
	ct, err := seal(s.kr, key.Data, colAppStateSyncKey)
	if err != nil {
		return err
	}

	key.Data = ct

	return s.SQLStore.PutAppStateSyncKey(ctx, id, key)
}

// GetAppStateSyncKey returns the key with its Data decrypted, nil when none.
func (s *Store) GetAppStateSyncKey(ctx context.Context, id []byte) (*wastore.AppStateSyncKey, error) {
	key, err := s.SQLStore.GetAppStateSyncKey(ctx, id)
	if err != nil || key == nil {
		return key, err
	}

	if key.Data, err = open(s.kr, key.Data, colAppStateSyncKey); err != nil {
		return nil, err
	}

	return key, nil
}

// GetAllAppStateSyncKeys returns every key, newest first, with Data decrypted.
func (s *Store) GetAllAppStateSyncKeys(ctx context.Context) ([]*wastore.AppStateSyncKey, error) {
	keys, err := s.SQLStore.GetAllAppStateSyncKeys(ctx)
	if err != nil {
		return nil, err
	}

	for _, key := range keys {
		if key.Data, err = open(s.kr, key.Data, colAppStateSyncKey); err != nil {
			return nil, err
		}
	}

	return keys, nil
}

// PutMessageSecrets stores the secrets encrypted. An empty secret is passed
// through as is: whatsmeow skips it without writing.
func (s *Store) PutMessageSecrets(ctx context.Context, inserts []wastore.MessageSecretInsert) error {
	sealed := make([]wastore.MessageSecretInsert, len(inserts))

	for i, in := range inserts {
		if len(in.Secret) > 0 {
			ct, err := seal(s.kr, in.Secret, colMessageSecret)
			if err != nil {
				return err
			}

			in.Secret = ct
		}

		sealed[i] = in
	}

	return s.SQLStore.PutMessageSecrets(ctx, sealed)
}

// PutMessageSecret stores one message secret encrypted.
func (s *Store) PutMessageSecret(ctx context.Context, chat, sender types.JID, id types.MessageID, secret []byte) error {
	ct, err := seal(s.kr, secret, colMessageSecret)
	if err != nil {
		return err
	}

	return s.SQLStore.PutMessageSecret(ctx, chat, sender, id, ct)
}

// altJID returns the other spelling of a user's id, the phone-number JID of a
// LID or the LID of a phone-number JID, from the account's own pairs; the zero
// JID when there is none or the id is of another kind (groups, bots).
func (s *Store) altJID(ctx context.Context, jid types.JID) (types.JID, error) {
	if s.lids == nil {
		return types.JID{}, nil
	}

	switch jid.Server {
	case types.DefaultUserServer:
		return s.lids.GetLIDForPN(ctx, jid)
	case types.HiddenUserServer:
		return s.lids.GetPNForLID(ctx, jid)
	default:
		return types.JID{}, nil
	}
}

// GetMessageSecret returns the decrypted secret and its real sender, nil when
// none. A miss under the ids asked is retried under their alternate spellings
// (LID or phone number) as whatsmeow's own SQL does, but through the account's
// pairs: its SQL reads the database-wide LID table, which no account may.
func (s *Store) GetMessageSecret(ctx context.Context, chat, sender types.JID, id types.MessageID) ([]byte, types.JID, error) {
	v, realSender, err := s.SQLStore.GetMessageSecret(ctx, chat, sender, id)
	if err != nil {
		return nil, realSender, err
	}

	if v == nil {
		if v, realSender, err = s.alternateMessageSecret(ctx, chat, sender, id); err != nil {
			return nil, realSender, err
		}
	}

	pt, err := open(s.kr, v, colMessageSecret)
	if err != nil {
		return nil, types.EmptyJID, err
	}

	return pt, realSender, nil
}

// alternateMessageSecret looks the secret up with the chat, the sender or both
// replaced by their alternate spelling, as whatsmeow's SQL does with its map.
func (s *Store) alternateMessageSecret(ctx context.Context, chat, sender types.JID, id types.MessageID) ([]byte, types.JID, error) {
	chatAlt, err := s.altJID(ctx, chat.ToNonAD())
	if err != nil {
		return nil, types.EmptyJID, err
	}

	senderAlt, err := s.altJID(ctx, sender.ToNonAD())
	if err != nil {
		return nil, types.EmptyJID, err
	}

	tries := make([][2]types.JID, 0, altTries)
	if !chatAlt.IsEmpty() {
		tries = append(tries, [2]types.JID{chatAlt, sender})
	}

	if !senderAlt.IsEmpty() {
		tries = append(tries, [2]types.JID{chat, senderAlt})
	}

	if !chatAlt.IsEmpty() && !senderAlt.IsEmpty() {
		tries = append(tries, [2]types.JID{chatAlt, senderAlt})
	}

	for _, t := range tries {
		v, realSender, err := s.SQLStore.GetMessageSecret(ctx, t[0], t[1], id)
		if err != nil || v != nil {
			return v, realSender, err
		}
	}

	return nil, types.EmptyJID, nil
}

// PutPrivacyTokens stores the tokens encrypted; their timestamps stay in clear
// (whatsmeow compares them in SQL).
func (s *Store) PutPrivacyTokens(ctx context.Context, tokens ...wastore.PrivacyToken) error {
	sealed := make([]wastore.PrivacyToken, len(tokens))

	for i, tok := range tokens {
		ct, err := seal(s.kr, tok.Token, colPrivacyToken)
		if err != nil {
			return err
		}

		tok.Token = ct
		sealed[i] = tok
	}

	return s.SQLStore.PutPrivacyTokens(ctx, sealed...)
}

// GetPrivacyToken returns the token for user with Token decrypted, nil when
// none. The token may be stored under the user's other spelling (LID or phone
// number): both are read, through the account's own pairs, and the newer one
// wins, as whatsmeow's SQL does with its database-wide map.
func (s *Store) GetPrivacyToken(ctx context.Context, user types.JID) (*wastore.PrivacyToken, error) {
	tok, err := s.SQLStore.GetPrivacyToken(ctx, user)
	if err != nil {
		return nil, err
	}

	alt, err := s.altJID(ctx, user.ToNonAD())
	if err != nil {
		return nil, err
	}

	if !alt.IsEmpty() {
		other, err := s.SQLStore.GetPrivacyToken(ctx, alt)
		if err != nil {
			return nil, err
		}

		if other != nil && (tok == nil || other.Timestamp.After(tok.Timestamp)) {
			other.User = user.ToNonAD()
			tok = other
		}
	}

	if tok == nil {
		return nil, nil
	}

	if tok.Token, err = open(s.kr, tok.Token, colPrivacyToken); err != nil {
		return nil, err
	}

	return tok, nil
}

// PutNCTSalt stores the salt encrypted.
func (s *Store) PutNCTSalt(ctx context.Context, salt []byte) error {
	ct, err := seal(s.kr, salt, colNCTSalt)
	if err != nil {
		return err
	}

	return s.SQLStore.PutNCTSalt(ctx, ct)
}

// GetNCTSalt returns the decrypted salt, nil when none.
func (s *Store) GetNCTSalt(ctx context.Context) ([]byte, error) {
	v, err := s.SQLStore.GetNCTSalt(ctx)
	if err != nil {
		return nil, err
	}

	return open(s.kr, v, colNCTSalt)
}

// sealedRow is one stored value of an encrypted column, by SQLite rowid (every
// whatsmeow table has one: none is declared WITHOUT ROWID).
type sealedRow struct {
	rowid int64
	value []byte
}

// Rekey re-encrypts, inside tx, every value of the encrypted columns that is
// not sealed by kr's active key, and returns how many it rewrote. Every value
// is decrypted first, so a value that does not decrypt fails the run with
// ErrUnreadable; the caller then rolls tx back and the file stays as it was.
// beforeWrite, when not nil, runs before each rewrite; an error from it stops
// the run (tests inject a failure there).
func Rekey(ctx context.Context, tx *sql.Tx, kr *crypto.Keyring, beforeWrite func() error) (int, error) {
	rewritten := 0

	for _, col := range sealedColumns {
		rows, err := readColumn(ctx, tx, col)
		if err != nil {
			return rewritten, err
		}

		for _, r := range rows {
			pt, err := open(kr, r.value, col)
			if err != nil {
				return rewritten, err
			}

			// open succeeded, so the header parses.
			if id, err := kr.KeyID(r.value); err != nil || id == kr.ActiveID() {
				continue
			}

			ct, err := seal(kr, pt, col)
			if err != nil {
				return rewritten, err
			}

			if beforeWrite != nil {
				if err := beforeWrite(); err != nil {
					return rewritten, err
				}
			}

			//nolint:gosec // G201: table and column come from the fixed sealedColumns list
			query := fmt.Sprintf(`UPDATE %s SET %s = ? WHERE rowid = ?`, col.table, col.name)
			if _, err := tx.ExecContext(ctx, query, ct, r.rowid); err != nil {
				return rewritten, fmt.Errorf("securestore: rekey %s.%s: %w", col.table, col.name, err)
			}

			rewritten++
		}
	}

	return rewritten, nil
}

// readColumn loads every non-NULL value of col before any rewrite, so no
// UPDATE runs while the SELECT's cursor is open on the transaction.
func readColumn(ctx context.Context, tx *sql.Tx, col column) (out []sealedRow, err error) {
	//nolint:gosec // G201: table and column come from the fixed sealedColumns list
	query := fmt.Sprintf(`SELECT rowid, %s FROM %s WHERE %s IS NOT NULL`, col.name, col.table, col.name)

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("securestore: rekey read %s.%s: %w", col.table, col.name, err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var r sealedRow
		if err := rows.Scan(&r.rowid, &r.value); err != nil {
			return nil, fmt.Errorf("securestore: rekey read %s.%s: %w", col.table, col.name, err)
		}

		out = append(out, r)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("securestore: rekey read %s.%s: %w", col.table, col.name, err)
	}

	return out, nil
}
