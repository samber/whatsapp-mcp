package wa

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
)

// maxDirectoryLimit caps Contacts and Groups: the tools bound their own limits
// below it, and the cap keeps a direct caller from copying the whole address
// book of a large account into one answer.
const maxDirectoryLimit = 1000

// Contacts implements Session.
func (s *liveSession) Contacts(ctx context.Context, query string, limit int) ([]Contact, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return nil, nerr
			}

			return ns.Contacts(ctx, query, limit)
		}

		return nil, err
	}
	defer s.leave()

	contacts, err := s.client().Contacts(ctx)
	if err != nil {
		// Only the error's type: whatsmeow's errors can name a contact.
		s.m.log.WarnContext(ctx, "contact list failed", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return nil, fmt.Errorf("wa: contacts: %w", ErrPhoneUnavailable)
	}

	return matchContacts(contacts, query, clamp(limit, maxDirectoryLimit, maxDirectoryLimit)), nil
}

// matchContacts keeps the contacts whose name or JID user part contains query
// (case-insensitive, a leading plus ignored), sorted by name then JID, and
// returns the first limit.
func matchContacts(contacts map[types.JID]types.ContactInfo, query string, limit int) []Contact {
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "+"))
	out := make([]Contact, 0, len(contacts))

	for jid, ci := range contacts {
		name := cmp.Or(ci.FullName, ci.FirstName, ci.BusinessName, ci.PushName)
		if q != "" && !strings.Contains(strings.ToLower(name), q) && !strings.Contains(jid.User, q) {
			continue
		}

		out = append(out, Contact{JID: jid.String(), Name: name})
	}

	slices.SortFunc(out, func(a, b Contact) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.JID, b.JID))
	})

	if len(out) > limit {
		out = out[:limit]
	}

	return out
}

// Groups implements Session.
func (s *liveSession) Groups(ctx context.Context, limit int) ([]Group, error) {
	if err := s.enter(ctx); err != nil {
		if errors.Is(err, errSessionGone) {
			ns, nerr := s.m.Session(ctx, s.userID)
			if nerr != nil {
				return nil, nerr
			}

			return ns.Groups(ctx, limit)
		}

		return nil, err
	}
	defer s.leave()

	groups, err := s.client().JoinedGroups(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Only the error's type: whatsmeow's errors can name a group.
		s.m.log.WarnContext(ctx, "group list failed", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return nil, fmt.Errorf("wa: joined groups: %w", ErrPhoneUnavailable)
	}

	// The answer is the complete group list, so it also refreshes the stored names.
	s.storeGroups(ctx, groups)

	out := make([]Group, 0, len(groups))
	for _, g := range groups {
		out = append(out, Group{JID: g.JID.String(), Name: g.Name, Members: len(g.Participants)})
	}

	slices.SortFunc(out, func(a, b Group) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.JID, b.JID))
	})

	if bound := clamp(limit, maxDirectoryLimit, maxDirectoryLimit); len(out) > bound {
		out = out[:bound]
	}

	return out, nil
}
