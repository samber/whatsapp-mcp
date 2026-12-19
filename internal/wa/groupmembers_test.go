package wa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

const (
	gmGroup = "120363000000000009@g.us"
	gmPN1   = "15550000001"
	gmPN2   = "15550000002"
	gmLID1  = "900000000001"
	gmLID2  = "900000000002"
	gmLID3  = "900000000003"
	// Names the contact rows of the naming test hold.
	gmCarolName = "Carol Diaz"
	gmBobPush   = "bob"
)

func gmJID(user, server string) types.JID { return types.NewJID(user, server) }

// gmFixture links a user and gives its fake client a group with participants.
func gmFixture(t *testing.T, parts ...types.GroupParticipant) (Session, *watest.Client) {
	t.Helper()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")
	s, c := f.live(t, userID)

	g := gmJID("120363000000000009", types.GroupServer)
	info := &types.GroupInfo{JID: g, Participants: parts}
	c.GroupInfos = map[types.JID]*types.GroupInfo{g: info}

	return s, c
}

func TestGroupMembers_PhoneNumberFromParticipant(t *testing.T) {
	t.Parallel()

	s, c := gmFixture(t, types.GroupParticipant{
		JID: gmJID(gmLID1, types.HiddenUserServer), LID: gmJID(gmLID1, types.HiddenUserServer),
		PhoneNumber: gmJID(gmPN1, types.DefaultUserServer), IsAdmin: true,
	})

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil {
		t.Fatalf("GroupMembers: %v", err)
	}

	want := GroupMember{JID: gmLID1 + "@lid", Number: "+" + gmPN1, Admin: true}
	if len(got.Members) != 1 || got.Members[0] != want {
		t.Fatalf("got %d members, first %+v, want exactly [%+v]", len(got.Members), got.Members, want)
	}

	if n := c.Count(watest.CallGroupInfo); n != 1 {
		t.Errorf("GroupInfo called %d times, want one request", n)
	}

	if n := c.Count(watest.CallPhoneForLID); n != 0 {
		t.Errorf("the LID map was read although the participant carried the number")
	}
}

func TestGroupMembers_PhoneJIDMemberNeedsNoMap(t *testing.T) {
	t.Parallel()

	s, c := gmFixture(t, types.GroupParticipant{JID: gmJID(gmPN1, types.DefaultUserServer)})

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil || len(got.Members) != 1 || got.Members[0].Number != "+"+gmPN1 {
		t.Fatalf("members = %v, %v, want the number from the phone JID", len(got.Members), err)
	}

	if c.Count(watest.CallPhoneForLID) != 0 {
		t.Error("the LID map was read for a phone JID")
	}
}

func TestGroupMembers_LIDOnlyUsesTheMapOrStaysEmpty(t *testing.T) {
	t.Parallel()

	hit, miss := gmJID(gmLID2, types.HiddenUserServer), gmJID(gmLID3, types.HiddenUserServer)
	s, c := gmFixture(t, types.GroupParticipant{JID: hit}, types.GroupParticipant{JID: miss})
	c.LIDPhones = map[types.JID]types.JID{hit: gmJID(gmPN2, types.DefaultUserServer)}

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil || len(got.Members) != 2 {
		t.Fatalf("GroupMembers = %d, %v", len(got.Members), err)
	}

	if got.Members[0].Number != "+"+gmPN2 {
		t.Errorf("map hit number = %q, want +%s", got.Members[0].Number, gmPN2)
	}

	if got.Members[1].Number != "" {
		t.Errorf("map miss number = %q, want empty, never guessed", got.Members[1].Number)
	}
}

func TestGroupMembers_LIDMapErrorLeavesNumberEmpty(t *testing.T) {
	t.Parallel()

	lid := gmJID(gmLID1, types.HiddenUserServer)
	s, c := gmFixture(t, types.GroupParticipant{JID: lid})
	c.PhoneForLIDErr = errors.New("disk")

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil || len(got.Members) != 1 || got.Members[0].Number != "" {
		t.Fatalf("members = %v, %v, want one member with an empty number", len(got.Members), err)
	}
}

func TestGroupMembers_AdminFlags(t *testing.T) {
	t.Parallel()

	s, _ := gmFixture(t,
		types.GroupParticipant{JID: gmJID(gmPN1, types.DefaultUserServer), IsAdmin: true},
		types.GroupParticipant{JID: gmJID(gmPN2, types.DefaultUserServer), IsSuperAdmin: true},
		types.GroupParticipant{JID: gmJID("15550000003", types.DefaultUserServer)},
	)

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil {
		t.Fatalf("GroupMembers: %v", err)
	}

	admins := []bool{got.Members[0].Admin, got.Members[1].Admin, got.Members[2].Admin}
	if want := []bool{true, true, false}; fmt.Sprint(admins) != fmt.Sprint(want) {
		t.Errorf("admin flags = %v, want %v (admin and super admin both count)", admins, want)
	}
}

func TestGroupMembers_NamesAddressBookThenPush(t *testing.T) {
	t.Parallel()

	lid := gmJID(gmLID1, types.HiddenUserServer)
	pn1, pn2 := gmJID(gmPN1, types.DefaultUserServer), gmJID(gmPN2, types.DefaultUserServer)
	s, c := gmFixture(t,
		types.GroupParticipant{JID: lid, LID: lid, PhoneNumber: pn1},
		types.GroupParticipant{JID: pn2},
		types.GroupParticipant{JID: gmJID("15550000003", types.DefaultUserServer)},
	)
	c.ContactsMap = map[types.JID]types.ContactInfo{
		pn1: {Found: true, FullName: gmCarolName, PushName: "carol"}, // keyed by phone JID, member listed by LID
		pn2: {Found: true, PushName: gmBobPush},
	}

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil {
		t.Fatalf("GroupMembers: %v", err)
	}

	names := []string{got.Members[0].Name, got.Members[1].Name, got.Members[2].Name}
	if want := []string{gmCarolName, gmBobPush, ""}; fmt.Sprint(names) != fmt.Sprint(want) {
		t.Errorf("names = %q, want %q", names, want)
	}
}

func TestGroupMembers_ContactStoreErrorKeepsMembers(t *testing.T) {
	t.Parallel()

	s, c := gmFixture(t, types.GroupParticipant{JID: gmJID(gmPN1, types.DefaultUserServer)})
	c.ContactsErr = errors.New("disk")

	got, err := s.GroupMembers(context.Background(), gmGroup)
	if err != nil || len(got.Members) != 1 || got.Members[0].Name != "" || got.Members[0].Number != "+"+gmPN1 {
		t.Fatalf("members = %v, %v, want the member with an empty name", len(got.Members), err)
	}
}

func TestGroupMembers_UpstreamErrorKinds(t *testing.T) {
	t.Parallel()

	iqForbidden := fmt.Errorf("%w: %w", whatsmeow.ErrNotInGroup, whatsmeow.ErrIQForbidden)

	cases := map[string]struct {
		err  error
		want error
	}{
		"not in group":    {whatsmeow.ErrNotInGroup, ErrNotGroupMember},
		"wrapped forbid":  {iqForbidden, ErrNotGroupMember},
		"group not found": {whatsmeow.ErrGroupNotFound, ErrNotGroupMember},
		"timeout":         {whatsmeow.ErrIQTimedOut, ErrPhoneUnavailable},
		"not connected":   {whatsmeow.ErrNotConnected, ErrPhoneUnavailable},
		"server error":    {&whatsmeow.IQError{Code: 500, Text: "internal-server-error"}, ErrPhoneUnavailable},
		"raw failure":     {errors.New("boom for " + gmGroup), ErrPhoneUnavailable},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s, c := gmFixture(t)
			c.GroupInfoErr = tc.err

			_, err := s.GroupMembers(context.Background(), gmGroup)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}

			if strings.Contains(err.Error(), gmGroup) {
				t.Errorf("error text %q names the group", err)
			}
		})
	}
}

func TestGroupMembers_CanceledContextIsReturned(t *testing.T) {
	t.Parallel()

	s, c := gmFixture(t)
	c.GroupInfoErr = errors.New("aborted")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.GroupMembers(ctx, gmGroup); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// TestGroupMembers_RefusesNonGroupIdsBeforeAnyRequest is the session-layer
// guard; the tool layer has its own test with the fake session.
func TestGroupMembers_RefusesNonGroupIdsBeforeAnyRequest(t *testing.T) {
	t.Parallel()

	s, c := gmFixture(t)

	for _, bad := range []string{"", dirCarolJID, "+15550000001", gmLID1 + "@lid", "abc@g.us", "120363000000000009", "120363000000000009:3@g.us", "-1@g.us"} {
		if _, err := s.GroupMembers(context.Background(), bad); !errors.Is(err, ErrInvalidGroup) {
			t.Errorf("GroupMembers(%q) err = %v, want ErrInvalidGroup", bad, err)
		}
	}

	if n := c.Count(watest.CallGroupInfo); n != 0 {
		t.Errorf("GroupInfo called %d times for refused ids", n)
	}
}

func TestParseGroupJID(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{gmGroup, "15550000001-1600000000@g.us"} {
		if _, err := ParseGroupJID(ok); err != nil {
			t.Errorf("ParseGroupJID(%q) = %v, want ok", ok, err)
		}
	}

	if _, err := ParseGroupJID(dirCarolJID); !errors.Is(err, ErrInvalidGroup) {
		t.Errorf("a person's id gave %v, want ErrInvalidGroup", err)
	}
}

// TestGroupMember_PrintsNothingPersonal: a member holds a name and a phone
// number of a third party, so no verb or logger may show them.
func TestGroupMember_PrintsNothingPersonal(t *testing.T) {
	t.Parallel()

	const (
		leakName   = "Zelda Secret"
		leakNumber = "+15559998877"
		leakJID    = "15559998877@s.whatsapp.net"
	)

	m := GroupMember{JID: leakJID, Name: leakName, Number: leakNumber, Admin: true}
	list := GroupMembers{Members: []GroupMember{m}}

	var buf bytes.Buffer

	log := slog.New(slog.NewTextHandler(&buf, nil))
	log.Info("member", slog.Any("m", m), slog.Any("list", list))

	out := fmt.Sprintf("%v|%+v|%#v|%s|%v|%+v|%#v|%s", m, m, m, m, list, list, list, buf.String())
	// A positive control: the data is really in the value.
	if m.Name != leakName {
		t.Fatal("control value changed")
	}

	for _, leak := range []string{leakName, leakNumber, "15559998877", "Zelda"} {
		if strings.Contains(out, leak) {
			t.Errorf("printed output leaks %q: %s", leak, out)
		}
	}

	if !strings.Contains(out, "redacted") {
		t.Errorf("output %q shows no redaction marker", out)
	}
}
