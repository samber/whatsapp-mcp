package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

const (
	// MaxGroupMembersPerGroup caps the members kept for one group. WhatsApp
	// limits a group to 1024 participants.
	MaxGroupMembersPerGroup = 1024

	// MaxGroupMemberRowsPerUser caps the member rows of one user across all
	// groups, so a user in many large groups cannot grow the table unbounded.
	MaxGroupMemberRowsPerUser = 50000

	// MaxGroupMemberNameBytes caps a stored member name. A push name is at most
	// 100 characters of at most 4 bytes each; the cap keeps a hostile or buggy
	// value from growing the row.
	MaxGroupMemberNameBytes = 400

	// groupMemberPlus starts every stored phone number (E.164).
	groupMemberPlus = "+"

	// groupMemberRedacted is what a member prints: it holds personal data.
	groupMemberRedacted = "GroupMember{[redacted]}"
)

// Sentinels. Messages name the limit, never a value: values are ids or numbers.
var (
	// ErrGroupMembersLimit means the user's member rows would pass the cap.
	ErrGroupMembersLimit = errors.New("store: group members: too many member rows for this user")

	// ErrNoGroupMembers means the member list is empty. A group always has
	// members, so an empty list is a failed read, and storing it would erase
	// the stored members.
	ErrNoGroupMembers = errors.New("store: group members: empty member list")

	errMembersGroupJID  = errors.New("store: group members: id is not a group id")
	errMembersMemberJID = errors.New("store: group members: blank member id")
	errMembersNumber    = errors.New("store: group members: number is not E.164")
	errMembersTooMany   = errors.New("store: group members: too many members for one group")
)

// GroupMember is one participant of a joined group. Name is untrusted
// third-party text. Every field is personal data: never log them. Number is ""
// or "+" followed by digits.
type GroupMember struct {
	MemberJID string
	Name      string
	Number    string
	Admin     bool
}

// String hides the personal data of the member.
func (GroupMember) String() string { return groupMemberRedacted }

// GoString hides the personal data of the member (%#v).
func (GroupMember) GoString() string { return groupMemberRedacted }

// LogValue hides the personal data of the member from slog.
func (GroupMember) LogValue() slog.Value { return slog.StringValue(groupMemberRedacted) }

// Validate reports whether the member can be stored. Errors name the field,
// never the value.
func (m GroupMember) Validate() error {
	if strings.TrimSpace(m.MemberJID) == "" {
		return errMembersMemberJID
	}

	if m.Number == "" {
		return nil
	}

	digits, ok := strings.CutPrefix(m.Number, groupMemberPlus)
	if !ok || digits == "" {
		return errMembersNumber
	}

	for _, r := range digits {
		if r < '0' || r > '9' {
			return errMembersNumber
		}
	}

	return nil
}

// Statements. The upsert writes only when the data changed, so a refresh leaves
// unchanged rows (and their updated_at) alone. The delete takes the kept ids as
// one JSON array parameter, as deleteLeftGroupsSQL does.
const (
	upsertGroupMemberSQL = `INSERT INTO group_members (user_id, group_jid, member_jid, name, number, admin, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, group_jid, member_jid) DO UPDATE SET
    name = excluded.name, number = excluded.number, admin = excluded.admin, updated_at = excluded.updated_at
WHERE group_members.name <> excluded.name OR group_members.number <> excluded.number
    OR group_members.admin <> excluded.admin`
	deleteLeftMembersSQL = `DELETE FROM group_members WHERE user_id = ? AND group_jid = ?
AND member_jid NOT IN (SELECT value FROM json_each(?))`
	countOtherGroupMembersSQL = `SELECT count(*) FROM group_members WHERE user_id = ? AND group_jid <> ?`
)

// ReplaceGroupMembers makes the stored members of one group of a user equal to
// members: it writes the new and the changed ones and deletes the ones
// missing. Call it only with the complete answer of a successful group info
// read. Invalid input (not a group id, blank member id, a number that is not
// "" or "+" and digits, more than MaxGroupMembersPerGroup members) refuses the
// whole call before anything is written, and an empty list returns
// ErrNoGroupMembers. A repeated member id keeps the last entry. When the rows
// of the user's other groups plus the new ones pass the per-user cap, nothing
// is written and ErrGroupMembersLimit is returned. Names are cut to
// MaxGroupMemberNameBytes on a rune boundary. A user without a row (deleted
// meanwhile) gets nothing written, so a late refresh never resurrects data.
func (s *Store) ReplaceGroupMembers(ctx context.Context, userID, groupJID string, members []GroupMember) error {
	unique, kept, err := prepareGroupMembers(groupJID, members)
	if err != nil {
		return err
	}

	return s.replaceGroupMembers(ctx, userID, groupJID, unique, kept, MaxGroupMemberRowsPerUser)
}

// prepareGroupMembers runs every check that needs no database: group id, empty
// list, each member, dedupe and the per-group limit. It returns the distinct
// members and the JSON array of their ids.
func prepareGroupMembers(groupJID string, members []GroupMember) (unique []GroupMember, kept []byte, err error) {
	if !isGroupID(groupJID) {
		return nil, nil, errMembersGroupJID
	}

	if len(members) == 0 {
		return nil, nil, ErrNoGroupMembers
	}

	for _, m := range members {
		if err := m.Validate(); err != nil {
			return nil, nil, err
		}
	}

	unique = dedupeMembers(members)
	if len(unique) > MaxGroupMembersPerGroup {
		return nil, nil, errMembersTooMany
	}

	kept, err = json.Marshal(memberIDs(unique))
	if err != nil {
		return nil, nil, fmt.Errorf("store: replace group members: %w", err)
	}

	return unique, kept, nil
}

// replaceGroupMembers writes checked members in one transaction. rowCap is the
// per-user row limit: a parameter so a test can use a small one.
func (s *Store) replaceGroupMembers(ctx context.Context, userID, groupJID string, unique []GroupMember, kept []byte, rowCap int) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: replace group members: begin: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	// The write lock is held since BEGIN (_txlock=immediate), so the user
	// cannot disappear between this check and the writes.
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, userID).Scan(&exists); err != nil {
		return fmt.Errorf("store: replace group members: %w", err)
	}

	if exists == 0 {
		return tx.Rollback()
	}

	var others int
	if err = tx.QueryRowContext(ctx, countOtherGroupMembersSQL, userID, groupJID).Scan(&others); err != nil {
		return fmt.Errorf("store: replace group members: count: %w", err)
	}

	if others+len(unique) > rowCap {
		return ErrGroupMembersLimit
	}

	updatedAt := s.now().Unix()

	for _, m := range unique {
		if _, err = tx.ExecContext(ctx, upsertGroupMemberSQL,
			userID, groupJID, m.MemberJID, truncateName(m.Name, MaxGroupMemberNameBytes), m.Number, m.Admin, updatedAt); err != nil {
			return fmt.Errorf("store: replace group members: %w", err)
		}
	}

	if _, err = tx.ExecContext(ctx, deleteLeftMembersSQL, userID, groupJID, string(kept)); err != nil {
		return fmt.Errorf("store: replace group members: drop left members: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("store: replace group members: commit: %w", err)
	}

	return nil
}

// GroupMembers lists the stored members of one group of a user, ordered by
// member id.
func (s *Store) GroupMembers(ctx context.Context, userID, groupJID string) (members []GroupMember, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT member_jid, name, number, admin FROM group_members WHERE user_id = ? AND group_jid = ? ORDER BY member_jid`,
		userID, groupJID)
	if err != nil {
		return nil, fmt.Errorf("store: group members: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		var m GroupMember

		if scanErr := rows.Scan(&m.MemberJID, &m.Name, &m.Number, &m.Admin); scanErr != nil {
			return nil, fmt.Errorf("store: group members: %w", scanErr)
		}

		members = append(members, m)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: group members: %w", err)
	}

	return members, nil
}

// dedupeMembers keeps one entry per member id, the last one given, in the
// order of each id's first appearance.
func dedupeMembers(members []GroupMember) []GroupMember {
	index := make(map[string]int, len(members))
	out := make([]GroupMember, 0, len(members))

	for _, m := range members {
		if i, seen := index[m.MemberJID]; seen {
			out[i] = m

			continue
		}

		index[m.MemberJID] = len(out)
		out = append(out, m)
	}

	return out
}

func memberIDs(members []GroupMember) []string {
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.MemberJID)
	}

	return ids
}
