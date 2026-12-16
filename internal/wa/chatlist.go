package wa

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/msgbuf"
	"github.com/samber/whatsapp-mcp/internal/store"
)

// groupRefreshInterval is the shortest time between two group-list requests of
// a session. The refresh runs only inside a chat-list call, so an idle user
// costs WhatsApp nothing; ten minutes keeps names and member counts fresh
// enough for a list, and one request per ten minutes of use is far below what
// WhatsApp Web sends on its own.
const groupRefreshInterval = 10 * time.Minute

// refreshGroupsIfStale stores the user's joined groups, at most once per
// groupRefreshInterval of this session. The attempt time is taken before the
// request, so a failed refresh waits a full interval instead of retrying on
// every call. A failure keeps the stored names and is logged by type only.
func (s *liveSession) refreshGroupsIfStale(ctx context.Context) {
	now := s.m.now()

	s.mu.Lock()
	due := s.groupsAt.IsZero() || now.Sub(s.groupsAt) >= groupRefreshInterval

	if due {
		s.groupsAt = now
	}
	s.mu.Unlock()

	if !due {
		return
	}

	groups, err := s.client().JoinedGroups(ctx)
	if err != nil {
		if ctx.Err() == nil {
			// Only the error's type: whatsmeow's errors can name a group.
			s.m.log.WarnContext(ctx, "group refresh failed", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
		}

		return
	}

	s.storeGroups(ctx, groups)
}

// storeGroups makes the stored group names match groups, which must be the
// complete answer of a successful group list: the store drops every stored
// group the list lacks.
func (s *liveSession) storeGroups(ctx context.Context, groups []*types.GroupInfo) {
	names := make([]store.GroupName, 0, len(groups))
	for _, g := range groups {
		names = append(names, store.GroupName{GroupJID: g.JID.String(), Name: g.Name, Members: len(g.Participants)})
	}

	if err := s.m.st.ReplaceGroupNames(ctx, s.userID, names); err != nil {
		s.m.log.WarnContext(ctx, "group names not stored", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))
	}
}

// storedChats lists the chats the server already knows without asking the phone:
// the chats of the buffer (live messages of this connection) and the stored
// anchors, newest first, with titles resolved. Unread counts exist only for
// buffer chats. ok is false when the server knows no chat or a source failed,
// so the caller falls back to asking the phone.
func (s *liveSession) storedChats(ctx context.Context, limit int) (ChatList, bool) {
	anchored, err := s.anchorChats(ctx)
	if err != nil {
		// Only the error's type: store errors can carry a chat id.
		s.m.log.WarnContext(ctx, "stored chats unavailable", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return ChatList{}, false
	}

	merged := mergeChats(summaries(s.m.buf.Chats(s.userID, msgbuf.MaxChatsPerUser)), anchored)
	if len(merged) == 0 {
		return ChatList{}, false
	}

	if len(merged) > limit {
		merged = merged[:limit]
	}

	s.resolveTitles(ctx, merged)

	return ChatList{Chats: merged, Partial: true, Stored: true}, true
}

// mergeChats joins the buffer's chats and the anchored ones, one entry per
// chat, newest first. The buffer's entry wins (it holds the unread count and
// the title); a missing last-message time comes from the anchor.
func mergeChats(buffered, anchored []ChatSummary) []ChatSummary {
	byJID := make(map[string]int, len(buffered)+len(anchored))
	out := make([]ChatSummary, 0, len(buffered)+len(anchored))

	for _, c := range append(slices.Clone(buffered), anchored...) {
		i, seen := byJID[c.JID]
		if !seen {
			byJID[c.JID] = len(out)
			out = append(out, c)

			continue
		}

		if out[i].LastMessageAt.IsZero() {
			out[i].LastMessageAt = c.LastMessageAt
		}
	}

	slices.SortStableFunc(out, func(a, b ChatSummary) int { return b.LastMessageAt.Compare(a.LastMessageAt) })

	return out
}

// resolveTitles fills the empty titles of chats, in place: a group takes the
// stored group name, a direct chat the name of the session store's contact.
// A name no source holds stays empty, which the tools report as unknown.
// Nothing here asks the phone.
func (s *liveSession) resolveTitles(ctx context.Context, chats []ChatSummary) {
	var groups map[string]string

	for i := range chats {
		c := &chats[i]
		if c.Title != "" {
			continue
		}

		if c.IsGroup {
			if groups == nil {
				groups = s.storedGroupNames(ctx)
			}

			c.Title = groups[c.JID]

			continue
		}

		jid, err := types.ParseJID(c.JID)
		if err != nil {
			continue
		}

		// A failed lookup leaves the title empty; the next call tries again.
		if ci, err := s.client().Contact(ctx, jid); err == nil {
			c.Title = cmp.Or(ci.FullName, ci.FirstName, ci.BusinessName, ci.PushName)
		}
	}
}

// storedGroupNames maps stored group ids to their names; a store failure gives
// an empty map.
func (s *liveSession) storedGroupNames(ctx context.Context) map[string]string {
	names := make(map[string]string)

	groups, err := s.m.st.GroupNames(ctx, s.userID)
	if err != nil {
		s.m.log.WarnContext(ctx, "group names unavailable", slog.String("user_id", s.userID), slog.String("error_type", logerr.Type(err)))

		return names
	}

	for _, g := range groups {
		names[g.GroupJID] = g.Name
	}

	return names
}
