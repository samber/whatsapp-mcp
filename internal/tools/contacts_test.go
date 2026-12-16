package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/samber/whatsapp-mcp/internal/wa"
)

func TestListContacts_QueryAndLimitReachTheSession(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.contacts = func(context.Context, string, int) ([]wa.Contact, error) {
		return []wa.Contact{{JID: testPersonChat, Name: nameCarol}}, nil
	}

	var out listContactsOut

	h.ok(toolListContacts, map[string]any{}, &out)

	// The tool asks for one more than it returns to know whether the list was
	// cut.
	if got := h.sessions.sess.contactArgs; !slices.Equal(got, []string{""}) {
		t.Errorf("queries = %q, want one empty query (list all)", got)
	}

	if got := h.sessions.sess.contactLims; !slices.Equal(got, []int{defaultContactsLimit + 1}) {
		t.Errorf("limits = %v, want the default %d plus one", got, defaultContactsLimit)
	}

	if want := []contactEntry{{ID: testPersonChat, Name: nameCarol}}; !slices.Equal(out.Contacts, want) || out.HasMore {
		t.Errorf("output = %+v, want %+v, no more", out, want)
	}

	h.ok(toolListContacts, map[string]any{argQuery: "car", argLimit: 5}, &out)

	if got := h.sessions.sess.contactArgs[1]; got != "car" {
		t.Errorf("query = %q, want car", got)
	}

	if got := h.sessions.sess.contactLims[1]; got != 6 {
		t.Errorf("limit = %d, want 5 plus one", got)
	}
}

func TestListContacts_HasMoreWhenTheSessionHoldsMore(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.contacts = func(_ context.Context, _ string, limit int) ([]wa.Contact, error) {
		out := make([]wa.Contact, limit)
		for i := range out {
			out[i] = wa.Contact{JID: testPersonChat, Name: strings.Repeat("n", textOverBound)}
		}

		return out, nil
	}

	var out listContactsOut

	h.ok(toolListContacts, map[string]any{argLimit: 3}, &out)

	if len(out.Contacts) != 3 || !out.HasMore {
		t.Errorf("got %d contacts, has_more %v, want 3 and true", len(out.Contacts), out.HasMore)
	}

	if n := utf8.RuneCountInString(out.Contacts[0].Name); n != maxNameRunes {
		t.Errorf("name has %d runes, want it bounded to %d", n, maxNameRunes)
	}
}

func TestListContacts_Bounds(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.contacts = func(context.Context, string, int) ([]wa.Contact, error) { return nil, nil }

	for _, limit := range []int{0, -1, maxDirectoryItems + 1} {
		if res := h.call(toolListContacts, map[string]any{argLimit: limit}); !res.IsError {
			t.Errorf("limit %d accepted, want refused", limit)
		}
	}

	if res := h.call(toolListContacts, map[string]any{argQuery: strings.Repeat("q", maxQueryLen+1)}); !res.IsError {
		t.Error("oversized query accepted")
	}

	if n := len(h.sessions.sess.callNames()); n != 0 {
		t.Errorf("session called %d times for refused input", n)
	}

	h.ok(toolListContacts, map[string]any{argLimit: maxDirectoryItems, argQuery: strings.Repeat("q", maxQueryLen)}, nil)

	sess := &fakeSession{}
	for _, in := range []listContactsIn{{Limit: -1}, {Limit: maxDirectoryItems + 1}, {Query: strings.Repeat("q", maxQueryLen+1)}} {
		if _, err := listContactsHandler(t.Context(), sess, in); err == nil || !strings.HasPrefix(err.Error(), "invalid argument: ") {
			t.Errorf("handler %+v error = %v, want an invalid argument", in, err)
		}
	}
}

func TestListContacts_EmptyIsNotNullAndIsFree(t *testing.T) {
	t.Parallel()

	// One read token only: a free tool still answers after the bucket is empty.
	h := onlyChatTools(t, withLimiterReads(1))
	h.sessions.sess.contacts = func(context.Context, string, int) ([]wa.Contact, error) { return nil, nil }

	for range 3 {
		res := h.ok(toolListContacts, map[string]any{}, nil)
		if !strings.Contains(resultText(res), `"contacts":[]`) {
			t.Fatalf("result %s, want an empty array", resultText(res))
		}
	}
}

func TestListContacts_StoreErrorIsMapped(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.contacts = func(context.Context, string, int) ([]wa.Contact, error) {
		return nil, errors.New("sqlite: disk I/O error")
	}
	h.fail(toolListContacts, map[string]any{}, msgInternal)
}

func TestListGroups_MapsAndCounts(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.groups = func(context.Context, int) ([]wa.Group, error) {
		return []wa.Group{{JID: testChatID, Name: nameClub, Members: 12}}, nil
	}

	var out listGroupsOut

	h.ok(toolListGroups, map[string]any{}, &out)

	if got := h.sessions.sess.groupLimits; !slices.Equal(got, []int{defaultGroupsLimit + 1}) {
		t.Errorf("limits = %v, want the default %d plus one", got, defaultGroupsLimit)
	}

	if want := []groupEntry{{ID: testChatID, Name: nameClub, Members: 12}}; !slices.Equal(out.Groups, want) || out.HasMore {
		t.Errorf("output = %+v, want %+v", out, want)
	}
}

func TestListGroups_BoundsAndPhoneError(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)

	for _, limit := range []int{0, -1, maxDirectoryItems + 1} {
		if res := h.call(toolListGroups, map[string]any{argLimit: limit}); !res.IsError {
			t.Errorf("limit %d accepted, want refused", limit)
		}
	}

	h.fail(toolListGroups, map[string]any{}, msgPhoneUnavailable)

	sess := &fakeSession{}
	for _, limit := range []int{-1, maxDirectoryItems + 1} {
		if _, err := listGroupsHandler(t.Context(), sess, listGroupsIn{Limit: limit}); err == nil || err.Error() != "invalid argument: limit" {
			t.Errorf("handler limit %d error = %v, want invalid argument: limit", limit, err)
		}
	}
}

func TestListGroups_HasMore(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.groups = func(_ context.Context, limit int) ([]wa.Group, error) {
		return make([]wa.Group, limit), nil
	}

	var out listGroupsOut

	h.ok(toolListGroups, map[string]any{argLimit: 2}, &out)

	if len(out.Groups) != 2 || !out.HasMore {
		t.Errorf("got %d groups, has_more %v, want 2 and true", len(out.Groups), out.HasMore)
	}
}

func TestListContacts_ExactlyLimitHasNoMore(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.contacts = func(context.Context, string, int) ([]wa.Contact, error) {
		return make([]wa.Contact, 3), nil
	}

	var out listContactsOut

	h.ok(toolListContacts, map[string]any{argLimit: 3}, &out)

	if len(out.Contacts) != 3 || out.HasMore {
		t.Errorf("got %d contacts, has_more %v, want 3 and false when the list holds exactly the limit", len(out.Contacts), out.HasMore)
	}
}

func TestListGroups_ExactlyLimitHasNoMore(t *testing.T) {
	t.Parallel()

	h := onlyChatTools(t)
	h.sessions.sess.groups = func(context.Context, int) ([]wa.Group, error) {
		return make([]wa.Group, 2), nil
	}

	var out listGroupsOut

	h.ok(toolListGroups, map[string]any{argLimit: 2}, &out)

	if len(out.Groups) != 2 || out.HasMore {
		t.Errorf("got %d groups, has_more %v, want 2 and false when the list holds exactly the limit", len(out.Groups), out.HasMore)
	}
}
