package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	argGroup = "group"
	// memberOne is a member id the tests repeat.
	memberOne = "1@s.whatsapp.net"
	// memberJIDPrefix and memberNumberPrefix build distinct ids and numbers.
	memberJIDPrefix    = "1555000%04d@s.whatsapp.net"
	memberNumberPrefix = "+1555000%04d"
	// overCapMembers is the member count of the bound test: one over the cap.
	overCapMembers = maxGroupMembers + 1
)

// onlyMemberTools limits a harness to list_group_members.
func onlyMemberTools(t *testing.T, opts ...harnessOption) *harness {
	t.Helper()

	return newHarness(t, append([]harnessOption{withOnlyTools(toolListGroupMembers)}, opts...)...)
}

func membersOf(members ...wa.GroupMember) func(context.Context, string) (wa.GroupMembers, error) {
	return func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{Members: members}, nil
	}
}

func TestListGroupMembers_MapsAndOrdersAdminsFirstThenName(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t)
	h.sessions.sess.groupMembers = membersOf(
		wa.GroupMember{JID: "3@s.whatsapp.net", Name: "zoe", Number: "+3"},
		wa.GroupMember{JID: "2@s.whatsapp.net", Name: "Bob", Number: "+2", Admin: true},
		wa.GroupMember{JID: memberOne, Name: "alice", Number: "+1"},
		wa.GroupMember{JID: "4@s.whatsapp.net", Name: "Zed", Number: "+4", Admin: true},
	)

	var out listGroupMembersOut

	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, &out)

	var got []string
	for _, m := range out.Members {
		got = append(got, m.Name)
	}

	if want := []string{"Bob", "Zed", "alice", "zoe"}; !equalStrings(got, want) {
		t.Errorf("order = %v, want admins first then by name %v", got, want)
	}

	if out.Count != 4 || out.HasMore {
		t.Errorf("count %d has_more %v, want 4 and false", out.Count, out.HasMore)
	}

	if first := out.Members[0]; first != (groupMemberEntry{ID: "2@s.whatsapp.net", Name: "Bob", Number: "+2", Admin: true}) {
		t.Errorf("first member = %+v", first)
	}

	if args := h.sessions.sess.memberArgs; len(args) != 1 || args[0] != testChatID {
		t.Errorf("session got %v, want the group id once", args)
	}
}

var scopesWriteOnly = []string{store.ScopeWrite}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

func TestListGroupMembers_EmptyNameAndUnknownNumberStayEmpty(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t)
	h.sessions.sess.groupMembers = membersOf(wa.GroupMember{JID: "99@lid"})

	var out listGroupMembersOut

	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, &out)

	if len(out.Members) != 1 || out.Members[0] != (groupMemberEntry{ID: "99@lid"}) {
		t.Errorf("members = %+v, want one with empty name, empty number, not admin", out.Members)
	}
}

func TestListGroupMembers_NamesAreBounded(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t)
	h.sessions.sess.groupMembers = membersOf(wa.GroupMember{JID: memberOne, Name: strings.Repeat("x", textOverBound)})

	var out listGroupMembersOut

	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, &out)

	if n := utf8.RuneCountInString(out.Members[0].Name); n != maxNameRunes {
		t.Errorf("name has %d runes, want it bounded to %d", n, maxNameRunes)
	}
}

func TestListGroupMembers_BoundsTheListAndSaysMore(t *testing.T) {
	t.Parallel()

	members := make([]wa.GroupMember, 0, overCapMembers)
	for i := range overCapMembers {
		members = append(members, wa.GroupMember{JID: fmt.Sprintf(memberJIDPrefix, i), Name: fmt.Sprintf("m%05d", i), Number: fmt.Sprintf(memberNumberPrefix, i)})
	}

	h := onlyMemberTools(t)
	h.sessions.sess.groupMembers = membersOf(members...)

	var out listGroupMembersOut

	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, &out)

	if len(out.Members) != maxGroupMembers || out.Count != maxGroupMembers || !out.HasMore {
		t.Errorf("got %d members, count %d, has_more %v, want %d, %d and true", len(out.Members), out.Count, out.HasMore, maxGroupMembers, maxGroupMembers)
	}

	// Exactly the cap: nothing is cut, so no more.
	h.sessions.sess.groupMembers = membersOf(members[:maxGroupMembers]...)

	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, &out)

	if len(out.Members) != maxGroupMembers || out.HasMore {
		t.Errorf("at the cap: %d members, has_more %v, want %d and false", len(out.Members), out.HasMore, maxGroupMembers)
	}
}

// TestListGroupMembers_RefusesNonGroupIds is the tool-layer guard: the fake
// session accepts anything, so only the tool can refuse these.
func TestListGroupMembers_RefusesNonGroupIds(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t)
	h.sessions.sess.groupMembers = membersOf(wa.GroupMember{JID: memberOne})

	for _, bad := range []string{testPersonChat, "+33612345678", "33612345678@lid", "abc@g.us", "120363012345678901", "@g.us", "120363012345678901:7@g.us", "120363012345678901@g.us@g.us"} {
		h.fail(toolListGroupMembers, map[string]any{argGroup: bad}, msgInvalidGroup)
	}

	if calls := h.sessions.sess.callNames(); len(calls) != 0 {
		t.Errorf("session called for a refused id: %v", calls)
	}

	if !strings.Contains(msgInvalidGroup, "120363012345678901@g.us") {
		t.Error("the refusal shows no example id")
	}
}

func TestListGroupMembers_AcceptsOlderGroupIdFormat(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t)
	h.sessions.sess.groupMembers = membersOf()

	h.ok(toolListGroupMembers, map[string]any{argGroup: "15550000001-1600000000@g.us"}, nil)
}

func TestListGroupMembers_NotAMemberAndPhoneErrors(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t)

	h.sessions.sess.groupMembers = func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{}, fmt.Errorf("wa: group info: %w", wa.ErrNotGroupMember)
	}

	h.fail(toolListGroupMembers, map[string]any{argGroup: testChatID}, msgNotGroupMember)

	h.sessions.sess.groupMembers = nil // answers ErrPhoneUnavailable
	h.fail(toolListGroupMembers, map[string]any{argGroup: testChatID}, msgPhoneUnavailable)

	h.sessions.sess.groupMembers = func(context.Context, string) (wa.GroupMembers, error) {
		return wa.GroupMembers{}, errors.New("raw failure naming 120363012345678901@g.us")
	}

	h.fail(toolListGroupMembers, map[string]any{argGroup: testChatID}, msgInternal)
}

func TestListGroupMembers_ChargesOneReadToken(t *testing.T) {
	t.Parallel()

	h := onlyMemberTools(t, withLimiterReads(1))
	h.sessions.sess.groupMembers = membersOf()

	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, nil)

	res := h.call(toolListGroupMembers, map[string]any{argGroup: testChatID})
	if !res.IsError || !strings.HasPrefix(resultText(res), msgRateLimitedPrefix) {
		t.Fatalf("second call = %q, want rate limited", resultText(res))
	}

	if n := len(h.sessions.sess.memberArgs); n != 1 {
		t.Errorf("session asked %d times, want once: the refused call must not reach WhatsApp", n)
	}
}

func TestListGroupMembers_RequiresReadScope(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withScopes(fakeScopes{testUserID: nil}), withOnlyTools(toolListGroupMembers))
	h.sessions.setErr(errors.New("session opened"))

	h.fail(toolListGroupMembers, map[string]any{argGroup: testChatID}, msgNoScope)

	// A write-only choice has no read scope either.
	h = newHarness(t, withScopes(fakeScopes{testUserID: scopesWriteOnly}), withOnlyTools(toolListGroupMembers))
	h.sessions.setErr(errors.New("session opened"))
	h.fail(toolListGroupMembers, map[string]any{argGroup: testChatID}, msgReadNotAllowed)

	// Positive control: a read scope runs the tool.
	h = newHarness(t, withScopes(fakeScopes{testUserID: scopesRead}), withOnlyTools(toolListGroupMembers))
	h.sessions.sess.groupMembers = membersOf()
	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, nil)
}

func TestListGroupMembers_StillListedInReadOnlyMode(t *testing.T) {
	t.Parallel()

	d := offlineDeps()
	d.ReadOnly = true

	if !hasSpec(NewServer(d).Specs(), toolListGroupMembers) {
		t.Fatal("read-only catalog lacks list_group_members")
	}

	h := onlyMemberTools(t, withReadOnly(fakeAccountJIDs{}))
	h.sessions.sess.groupMembers = membersOf(wa.GroupMember{JID: memberOne})
	h.ok(toolListGroupMembers, map[string]any{argGroup: testChatID}, nil)
}

func hasSpec(specs []Spec, name string) bool {
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}

	return false
}

func TestListGroupMembers_AnnotatedReadOnly(t *testing.T) {
	t.Parallel()

	for _, s := range NewServer(offlineDeps()).Specs() {
		if s.Name == toolListGroupMembers {
			if s.Access != Read || s.Unscoped || s.Free {
				t.Errorf("spec = %+v, want a scoped, charged Read tool", s)
			}

			if !strings.Contains(s.Description, "untrusted") {
				t.Error("description does not call names untrusted")
			}

			return
		}
	}

	t.Fatal("list_group_members is not registered")
}
