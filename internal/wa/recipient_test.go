package wa

import (
	"errors"
	"strings"
	"testing"
)

// TestResolveRecipient_Formats covers the recipient forms people and assistants
// type: separators are stripped, "00" reads as "+", and a national number or
// bare digits are refused, since the country code cannot be guessed.
func TestResolveRecipient_Formats(t *testing.T) {
	t.Parallel()

	const fr = "33612345678@s.whatsapp.net"

	ok := map[string]string{
		"+33 6 12 34 56 78":          fr,
		"0033612345678":              fr,
		"00 33 6 12 34 56 78":        fr,
		"+33-6.12(34)56 78":          fr,
		"  +33612345678  ":           fr,
		"+1234567":                   "1234567@s.whatsapp.net",         // 7 digits: shortest E.164 in use
		"+123456789012345":           "123456789012345@s.whatsapp.net", // 15 digits: E.164 maximum
		fr:                           fr,
		"120363012345678901@g.us":    "120363012345678901@g.us",
		"1234567890-1600000000@g.us": "1234567890-1600000000@g.us", // older group id form
		"123456789012345@lid":        "123456789012345@lid",
	}

	for raw, want := range ok {
		r, err := ParseRecipient(raw)
		if err != nil {
			t.Errorf("ParseRecipient(%q): %v", raw, err)
			continue
		}

		if got := r.JID.String(); got != want {
			t.Errorf("ParseRecipient(%q) = %s, want %s", raw, got, want)
		}
	}

	refused := []string{
		"",
		"   ",
		"0612345678",        // national format
		"33612345678",       // digits without "+" or "00"
		"+0612345678",       // a country code never starts with 0
		"000612345678",      // "00" then a 0
		"+123456",           // 6 digits
		"+1234567890123456", // 16 digits
		"+3361234567a",
		"+33 6 12 34 56 78 ext 2",
		"+",
		"00",
		"++33612345678",
		"33612345678:12@s.whatsapp.net", // a device, not a chat
		"33612345678.0:12@s.whatsapp.net",
		"status@broadcast",
		"123@newsletter",
		"33612345678@c.us",
		"33612345678@S.WHATSAPP.NET",
		"@s.whatsapp.net",
		"abc@s.whatsapp.net",
		"33 612345678@s.whatsapp.net",
		"12a@lid",
		"group name@g.us",
		"33612345678@s.whatsapp.net@g.us",
	}

	for _, raw := range refused {
		if r, err := ParseRecipient(raw); !errors.Is(err, ErrInvalidRecipient) {
			t.Errorf("ParseRecipient(%q) = %v, %v; want ErrInvalidRecipient", raw, r, err)
		}
	}
}

// TestParseRecipient_ErrorNamesNoInput keeps the typed value out of the error:
// errors are logged, and the input can be a phone number.
func TestParseRecipient_ErrorNamesNoInput(t *testing.T) {
	t.Parallel()

	_, err := ParseRecipient("0612345678")
	if err == nil || strings.Contains(err.Error(), "0612345678") {
		t.Fatalf("err = %v, want an error without the input", err)
	}
}
