package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// publicTexts are the files a visitor or an operator reads; each must carry the
// disclosure of CLAUDE.md "Disclosure rule (every public text)".
var publicTexts = []string{
	"../../README.md",
	"../../docs/self-hosting.md",
	"../../docs/data-flows.md",
	"../../site/src/pages/privacy.astro",
	"../../site/src/pages/terms.astro",
	"../../site/src/pages/index.astro",
}

// groupMembersPhrase is the sentence every full-list public text carries since
// list_group_members returns third parties' names and numbers: they are read
// when asked, stored on disk per listed group, and the client library stores
// id-to-number mappings.
const groupMembersPhrase = "group member lists are read from whatsapp when asked; for each group whose members were listed, each member's id, name, phone number and admin flag are stored on disk until unlink, session death or 180 days of inactivity; the whatsapp client library also stores the id-to-number mappings of members with its other contact data"

// disclosurePhrases must appear in every public text, compared in lower case with
// whitespace runs collapsed so line wrapping does not matter.
var disclosurePhrases = []string{
	"linked device",
	"unofficial",
	"ban",
	"6 hours",
	"last message",
	"received, sent or fetched",
	"until unlink",
	groupMembersPhrase,
}

// warningDisclosurePhrases is the shorter list the pairing warning page must
// carry: it is a summary, and the full retention and disk-storage wording lives
// in the privacy page, README and server instructions.
var warningDisclosurePhrases = []string{
	"linked device",
	"unofficial",
	"ban",
	"never store your conversations",
}

// forbiddenPhrases must appear in no public text: each is a promise the code does
// not keep (a flat per-message age cap) or a leftover of the project this one was
// started from.
var forbiddenPhrases = []string{
	"at most 6 hours",
	"keeps no member list",
	"24 hours",
	"trakt",
	"chatgpt plugin",
	"openai plugin",
}

// homeSectionFiles are read together with the home page: its sections and the
// constants they render hold part of the disclosure, so index.astro alone does
// not carry the full list.
var homeSectionFiles = map[string][]string{
	"../../site/src/pages/index.astro": {
		"../../site/src/components/StoredCards.astro",
		"../../site/src/components/Closing.astro",
		"../../site/src/components/Faq.astro",
		"../../site/src/data/site.ts",
	},
}

var whitespaceRun = regexp.MustCompile(`\s+`)

// seeAlsoList matches the README "See also" list of the sibling MCP servers, up
// to the next heading. It names Trakt and other products by design, so the
// disclosure checks read the text without it, as the site gate does for the
// footer family links.
var seeAlsoList = regexp.MustCompile(`\*\*see also:\*\* .*?## `)

func readPublicText(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path) //nolint:gosec // G304: fixed repository paths
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	text := whitespaceRun.ReplaceAllString(strings.ToLower(string(raw)), " ")

	return seeAlsoList.ReplaceAllString(text, "## ")
}

func TestPublicTextsDisclosure(t *testing.T) {
	t.Parallel()

	for _, path := range publicTexts {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			text := readPublicText(t, path)
			for _, extra := range homeSectionFiles[path] {
				text += " " + readPublicText(t, extra)
			}

			for _, want := range disclosurePhrases {
				if !strings.Contains(text, want) {
					t.Errorf("%s lacks %q", path, want)
				}
			}

			for _, banned := range forbiddenPhrases {
				if strings.Contains(text, banned) {
					t.Errorf("%s contains %q", path, banned)
				}
			}
		})
	}
}

const (
	// pairingTemplates holds the pages the pairing flow renders; the warning
	// page is the consent text every user reads before linking.
	pairingTemplates = "../waauth/templates"
	// warningTemplate is the pairing page that carries the disclosure.
	warningTemplate = "whatsapp_warning.html"
	// retentionPlaceholder is filled with the configured window at render time;
	// the test reads it as the default window.
	retentionPlaceholder = "{{.Data.Retention}}"
	// defaultRetentionWords is how the pages spell the default window.
	defaultRetentionWords = "6 hours"
)

// TestPublicTextsDisclosure_PairingTemplates holds the pairing pages to the
// same lists: no page carries a forbidden phrase, and the warning page, read
// with the default retention, carries every required one.
func TestPublicTextsDisclosure_PairingTemplates(t *testing.T) {
	t.Parallel()

	pages, err := filepath.Glob(filepath.Join(pairingTemplates, "*.html"))
	if err != nil || len(pages) == 0 {
		t.Fatalf("templates = %v, %v; want the pairing pages", pages, err)
	}

	sawWarning := false

	for _, path := range pages {
		text := strings.ReplaceAll(readPublicText(t, path), strings.ToLower(retentionPlaceholder), defaultRetentionWords)

		for _, banned := range forbiddenPhrases {
			if strings.Contains(text, banned) {
				t.Errorf("%s contains %q", path, banned)
			}
		}

		if filepath.Base(path) != warningTemplate {
			continue
		}

		sawWarning = true

		for _, want := range warningDisclosurePhrases {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}

	if !sawWarning {
		t.Errorf("no %s among %v", warningTemplate, pages)
	}
}

func TestPublicTextsSelfHostingNamesRetentionSetting(t *testing.T) {
	t.Parallel()

	text := readPublicText(t, "../../docs/self-hosting.md")

	for _, want := range []string{"message_retention", "read_only", "read_only_allowlist", "trusted_proxy_header", "global_send_per_hour", "global_send_per_day"} {
		if !strings.Contains(text, want) {
			t.Errorf("docs/self-hosting.md lacks %q", want)
		}
	}
}

// TestPublicTextsSelfHostingCoversEveryFlag keeps the configuration table in step
// with internal/config: a flag added there without a row here fails.
func TestPublicTextsSelfHostingCoversEveryFlag(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("../config/config.go")
	if err != nil {
		t.Fatal(err)
	}

	text := readPublicText(t, "../../docs/self-hosting.md")

	for _, m := range regexp.MustCompile(`flag[A-Za-z]+\s+=\s+"([a-z-]+)"`).FindAllStringSubmatch(string(src), -1) {
		flagName := m[1]
		if !strings.Contains(text, "`--"+flagName+"`") {
			t.Errorf("docs/self-hosting.md has no row for --%s", flagName)
		}
	}
}
