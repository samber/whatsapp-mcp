package wa

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// redactedMember replaces a member's data when a GroupMember is printed or
	// logged: it holds a name and a phone number of a third party.
	redactedMember = "GroupMember{[redacted]}"
	// e164Prefix starts the number of a member: "+" then the digits of the
	// phone-number JID.
	e164Prefix = "+"
)

// GroupMember is one member of a group. Name is untrusted third-party text,
// empty when unknown; Number is E.164 ("+" and digits), empty when neither the
// participant list nor the LID map gives it, never guessed.
type GroupMember struct {
	// JID is the participant id WhatsApp uses to address the member: a
	// phone-number or a hidden (LID) JID.
	JID    string
	Name   string
	Number string
	Admin  bool
}

// String prints no field: a member is personal data.
func (GroupMember) String() string { return redactedMember }

// GoString prints no field, for %#v.
func (GroupMember) GoString() string { return redactedMember }

// LogValue implements slog.LogValuer without the member's data.
func (GroupMember) LogValue() slog.Value { return slog.StringValue(redactedMember) }

// GroupMembers is the member list of one group, in the order WhatsApp gave it.
type GroupMembers struct {
	Members []GroupMember
}

// String prints the count only.
func (g GroupMembers) String() string { return fmt.Sprintf("GroupMembers{%d}", len(g.Members)) }

// GoString prints the count only, for %#v.
func (g GroupMembers) GoString() string { return g.String() }

// LogValue implements slog.LogValuer with the count only.
func (g GroupMembers) LogValue() slog.Value { return slog.IntValue(len(g.Members)) }

// ParseGroupJID reads a group chat id ("<digits>@g.us", or the older
// "<creator>-<time>@g.us"). A person's id, a phone number, a device JID or
// anything else is ErrInvalidGroup.
func ParseGroupJID(raw string) (types.JID, error) {
	r, err := ParseRecipient(raw)
	if err != nil || r.JID.Server != types.GroupServer {
		return types.JID{}, ErrInvalidGroup
	}

	return r.JID, nil
}

// GroupMembers implements Session.
func (s *liveSession) GroupMembers(ctx context.Context, groupJID string) (GroupMembers, error) {
	jid, err := ParseGroupJID(groupJID)
	if err != nil {
		return GroupMembers{}, err
	}

	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return GroupMembers{}, nerr
			}

			return ns.GroupMembers(ctx, groupJID)
		}

		return GroupMembers{}, err
	}
	defer s.leave()

	info, err := s.client().GroupInfo(ctx, jid)
	if err != nil {
		return GroupMembers{}, s.groupInfoError(ctx, err)
	}

	names := s.memberNames(ctx)
	out := make([]GroupMember, 0, len(info.Participants))

	for _, p := range info.Participants {
		number := s.memberNumber(ctx, p)

		out = append(out, GroupMember{
			JID:    p.JID.String(),
			Name:   memberName(names, p, number),
			Number: number,
			Admin:  p.IsAdmin || p.IsSuperAdmin,
		})
	}

	// After every whatsmeow call: no store write spans a request. An empty
	// answer is never stored, it would erase the rows of an earlier one.
	if len(out) > 0 {
		s.storeMembers(ctx, jid, out)
	}

	return GroupMembers{Members: out}, nil
}

// storeMembers makes the stored members of the group match members, which must
// be the complete answer of a successful request. A failed write is logged by
// type and never changes the answer of the call.
func (s *liveSession) storeMembers(ctx context.Context, jid types.JID, members []GroupMember) {
	rows := make([]store.GroupMember, 0, len(members))
	for _, m := range members {
		rows = append(rows, store.GroupMember{MemberJID: m.JID, Name: m.Name, Number: m.Number, Admin: m.Admin})
	}

	if err := s.m.st.ReplaceGroupMembers(ctx, s.userID, jid.String(), rows); err != nil {
		// Only the error's type: store errors can carry an id or a number.
		s.m.log.WarnContext(ctx, "group members not stored", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
	}
}

// groupInfoError maps a failed group request to the sentinel the tool shows.
func (s *liveSession) groupInfoError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if errors.Is(err, whatsmeow.ErrNotInGroup) || errors.Is(err, whatsmeow.ErrGroupNotFound) {
		return fmt.Errorf("wa: group info: %w", ErrNotGroupMember)
	}

	// Only the error's type: whatsmeow's errors can name a group.
	s.m.log.WarnContext(ctx, "group info failed", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

	return fmt.Errorf("wa: group info: %w", ErrPhoneUnavailable)
}

// memberNames reads the session store's contacts once, for the names of every
// member. A failed read leaves the names empty: the members are still useful.
func (s *liveSession) memberNames(ctx context.Context) map[types.JID]types.ContactInfo {
	contacts, err := s.client().Contacts(ctx)
	if err != nil {
		s.m.log.WarnContext(ctx, "member names unavailable", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return nil
	}

	return contacts
}

// memberNumber is the member's E.164 number: the participant's phone-number
// JID when WhatsApp sent one, else the LID map's answer; empty when neither
// knows it. A failed map read leaves the number empty.
func (s *liveSession) memberNumber(ctx context.Context, p types.GroupParticipant) string {
	pn := p.PhoneNumber

	if pn.IsEmpty() && p.JID.Server == types.DefaultUserServer {
		pn = p.JID
	}

	if pn.IsEmpty() {
		lid := cmp.Or(p.LID, p.JID)
		if lid.Server != types.HiddenUserServer {
			return ""
		}

		mapped, err := s.client().PhoneForLID(ctx, lid)
		if err != nil {
			s.m.log.WarnContext(ctx, "lid map unavailable", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

			return ""
		}

		pn = mapped
	}

	if pn.IsEmpty() || pn.Server != types.DefaultUserServer || pn.User == "" {
		return ""
	}

	return e164Prefix + pn.User
}

// memberName is the contact name of a member: the address-book name, else the
// push name. The member's own JID is tried first, then its phone-number form,
// since the store may key the row by either.
func memberName(contacts map[types.JID]types.ContactInfo, p types.GroupParticipant, number string) string {
	keys := []types.JID{p.JID, p.LID, p.PhoneNumber}
	if number != "" {
		keys = append(keys, types.NewJID(number[len(e164Prefix):], types.DefaultUserServer))
	}

	var push string

	for _, k := range keys {
		ci, ok := contacts[k]
		if !ok {
			continue
		}

		if name := cmp.Or(ci.FullName, ci.FirstName); name != "" {
			return name
		}

		push = cmp.Or(push, ci.PushName, ci.BusinessName)
	}

	return push
}
