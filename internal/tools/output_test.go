package tools

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// testBoundRunes is the bound the tests pass to boundText.
const testBoundRunes = 600

func TestNonNilMarshalsEmptyArray(t *testing.T) {
	t.Parallel()

	var nilStrings []string

	raw, err := json.Marshal(NonNil(nilStrings))
	if err != nil {
		t.Fatal(err)
	}

	if string(raw) != "[]" {
		t.Errorf("NonNil(nil) = %s, want []", raw)
	}

	full := []string{"a"}
	if got := NonNil(full); len(got) != 1 || &got[0] != &full[0] {
		t.Error("NonNil copied a non-nil slice")
	}
}

func TestBoundText(t *testing.T) {
	t.Parallel()

	if got := boundText("short", testBoundRunes); got != "short" {
		t.Errorf("short text changed: %q", got)
	}

	long := strings.Repeat("é", testBoundRunes+50)

	got := boundText(long, testBoundRunes)
	if n := utf8.RuneCountInString(got); n > testBoundRunes {
		t.Errorf("bounded text has %d runes, want at most %d", n, testBoundRunes)
	}

	if !utf8.ValidString(got) || !strings.HasSuffix(got, truncationMark) {
		t.Errorf("bounded text is not valid UTF-8 ending with the mark: %q", got[len(got)-10:])
	}

	if got := boundText(string([]byte{0xff, 'a'}), testBoundRunes); !utf8.ValidString(got) {
		t.Errorf("invalid UTF-8 kept: %q", got)
	}
}
