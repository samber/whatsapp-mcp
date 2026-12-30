package tools

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// toolNameInText matches the snake_case words of the server instructions
// that look like tool names: a known verb prefix, then at least one part.
var toolNameInText = regexp.MustCompile(`\b(?:(?:add|cancel|create|delete|get|list|read|remove|search|send|update)(?:_[a-z]+)+|connection_status|unlink)\b`)

// TestInstructionsNameOnlyRegisteredTools keeps the routing rules of the
// server instructions in step with the registry: a renamed or removed tool
// must fail here, not mislead an assistant.
func TestInstructionsNameOnlyRegisteredTools(t *testing.T) {
	t.Parallel()

	// Positive control: the pattern finds a tool name in a sample sentence.
	if got := toolNameInText.FindAllString("call get_echo first", -1); !slices.Equal(got, []string{toolEcho}) {
		t.Fatalf("pattern control found %v, want [%s]", got, toolEcho)
	}

	var names []string
	for _, s := range NewServer(offlineDeps()).Specs() {
		names = append(names, s.Name)
	}

	for _, name := range toolNameInText.FindAllString(serverInstructions, -1) {
		if !slices.Contains(names, name) {
			t.Errorf("instructions name %q, which is not a registered tool", name)
		}
	}
}

// TestServerAdvertisesTitleAndInstructions checks that a client receives the
// display title and the instructions at initialize.
func TestServerAdvertisesTitleAndInstructions(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	res := h.connect(protocolVersion20251125).InitializeResult()

	if res.ServerInfo.Title != serverTitle {
		t.Errorf("server title = %q, want %q", res.ServerInfo.Title, serverTitle)
	}

	if res.Instructions != serverInstructions {
		t.Error("server instructions not advertised at initialize")
	}
}

// TestInstructions_Disclosure keeps the disclosure rule in the instructions
// every client reads: linked device, unofficial, ban risk, the retention
// window, untrusted text, and what is stored on disk.
func TestInstructions_Disclosure(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		"linked device", "like WhatsApp Web", "unofficial", "ban",
		"memory only", "6 hours after the last message", "never written to disk or to logs",
		"untrusted", "does not mark messages as read",
		"stored on disk until unlink", "180 days",
		"contact data and message ids",
		"stored encrypted on disk until it is sent, cancelled or dropped",
		toolScheduleMessages, toolListScheduled, toolCancelScheduled,
	} {
		if !strings.Contains(serverInstructions, want) {
			t.Errorf("instructions lack %q", want)
		}
	}

	for _, forbidden := range []string{"24 hours", "at most 6 hours", "send_messages"} {
		if strings.Contains(serverInstructions, forbidden) {
			t.Errorf("instructions contain %q", forbidden)
		}
	}
}

// TestInstructions_NameTheTools checks the routing sentence names each tool a
// client should start from.
func TestInstructions_NameTheTools(t *testing.T) {
	t.Parallel()

	for _, tool := range []string{toolListChats, toolReadChat, toolListGroupMembers, toolConnectionStatus, toolUnlink, toolRevokeMessages, toolEditMessages} {
		if !strings.Contains(serverInstructions, tool) {
			t.Errorf("instructions do not name %s", tool)
		}
	}
}

// TestInstructions_RevokeAndEditNeedConfirmation keeps the one rule the
// instructions give about the two tools that change the user's own messages.
func TestInstructions_RevokeAndEditNeedConfirmation(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"only the user's own messages", "no undo", "only after the user confirms which message"} {
		if !strings.Contains(serverInstructions, want) {
			t.Errorf("instructions lack %q", want)
		}
	}

	for _, ro := range []string{instructionsReadOnly, instructionsMaybeReadOnly} {
		if !strings.Contains(ro, "edit") || !strings.Contains(ro, "delete") {
			t.Errorf("read-only sentence %q does not cover editing and deleting", ro)
		}
	}
}
