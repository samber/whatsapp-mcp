package tools

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	// repoRoot is the repository root, relative to this package.
	repoRoot = "../.."
	// claudePluginDir is the Claude directory plugin folder, relative to this package.
	claudePluginDir = "../../plugin/claude"
	// claudeBaseURL is the hosted instance's --base-url: public HTTPS, also the OAuth issuer.
	claudeBaseURL = "https://mcp.whatsapp-mcp.samber.dev"
	// claudeSiteURL is the hosted instance's --site-url: the website that serves /privacy and /terms.
	claudeSiteURL = "https://whatsapp-mcp.samber.dev"
	// claudeMCPPath equals pathMCP in internal/web/server.go (unexported there).
	claudeMCPPath = "/mcp"
	// claudeAuthMetadataPath is the RFC 8414 authorization server metadata
	// path the server serves, which the bundle's authServerMetadataUrl names.
	claudeAuthMetadataPath = "/.well-known/oauth-authorization-server"
	// claudeScope equals authScope in cmd/whatsapp-mcp/serve.go; a main package cannot be imported.
	claudeScope = "whatsapp"
	// claudeMinReadmeWords is the README length the directory's validation
	// requires (words inside code blocks excluded); shorter blocks submission.
	claudeMinReadmeWords = 40
	// claudeMaxNameLen is the directory's limit on a plugin name.
	claudeMaxNameLen = 64
	// claudeIconPath is the site icon the manifest's icon URL points at.
	claudeIconPath = "/web-app-manifest-512x512.png"
)

// claudePluginNamePattern is the directory's plugin name rule: lowercase
// letters, digits and hyphens, starting and ending with a letter or digit.
var claudePluginNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

type claudeManifest struct {
	Name              string `json:"name"`
	DisplayName       string `json:"displayName"`
	Version           string `json:"version"`
	Description       string `json:"description"`
	License           string `json:"license"`
	Homepage          string `json:"homepage"`
	Icon              string `json:"icon"`
	PrivacyPolicyURL  string `json:"privacyPolicyUrl"`
	DocumentationURL  string `json:"documentationUrl"`
	TermsOfServiceURL string `json:"termsOfServiceUrl"`
	Author            struct {
		Name string `json:"name"`
	} `json:"author"`
}

// TestClaudePluginPackage pins the rules the Claude directory's validation
// applies to plugin/claude: manifest fields, one remote https MCP server on the
// hosted instance, and a README of enough words.
func TestClaudePluginPackage(t *testing.T) {
	t.Parallel()

	var manifest claudeManifest

	readJSON(t, filepath.Join(claudePluginDir, ".claude-plugin/plugin.json"), &manifest)

	if len(manifest.Name) > claudeMaxNameLen || !claudePluginNamePattern.MatchString(manifest.Name) {
		t.Errorf("plugin name %q breaks the directory's name rule", manifest.Name)
	}

	if manifest.DisplayName == "" || manifest.Version == "" || manifest.Description == "" || manifest.Author.Name == "" {
		t.Errorf("displayName, version, description and author.name are required, got %+v", manifest)
	}

	if manifest.License != "MIT" {
		t.Errorf("license = %q, want MIT", manifest.License)
	}

	for field, pair := range map[string][2]string{
		"homepage":          {manifest.Homepage, claudeSiteURL},
		"icon":              {manifest.Icon, claudeSiteURL + claudeIconPath},
		"privacyPolicyUrl":  {manifest.PrivacyPolicyURL, claudeSiteURL + "/privacy"},
		"documentationUrl":  {manifest.DocumentationURL, claudeSiteURL},
		"termsOfServiceUrl": {manifest.TermsOfServiceURL, claudeSiteURL + "/terms"},
	} {
		if !strings.HasPrefix(pair[0], "https://") || pair[0] != pair[1] {
			t.Errorf("%s = %q, want the https URL %q", field, pair[0], pair[1])
		}
	}

	checkClaudeMCP(t)

	if words := countReadmeWords(readText(t, filepath.Join(claudePluginDir, "README.md"))); words < claudeMinReadmeWords {
		t.Errorf("README has %d words outside code blocks, the directory requires at least %d", words, claudeMinReadmeWords)
	}
}

// checkClaudeMCP checks the bundle's one remote server.
func checkClaudeMCP(t *testing.T) {
	t.Helper()

	var mcp struct {
		MCPServers map[string]struct {
			Type  string `json:"type"`
			URL   string `json:"url"`
			OAuth struct {
				AuthServerMetadataURL string `json:"authServerMetadataUrl"`
				Scopes                string `json:"scopes"`
			} `json:"oauth"`
		} `json:"mcpServers"`
	}

	readJSON(t, filepath.Join(claudePluginDir, ".mcp.json"), &mcp)

	if len(mcp.MCPServers) != 1 {
		t.Fatalf(".mcp.json declares %d servers, want 1", len(mcp.MCPServers))
	}

	for name, server := range mcp.MCPServers {
		if server.Type != "http" || !strings.HasPrefix(server.URL, "https://") || server.URL != claudeBaseURL+claudeMCPPath {
			t.Errorf("server %q: type=%q url=%q, want type http and %q", name, server.Type, server.URL, claudeBaseURL+claudeMCPPath)
		}

		if want := claudeBaseURL + claudeAuthMetadataPath; server.OAuth.AuthServerMetadataURL != want {
			t.Errorf("server %q authServerMetadataUrl = %q, want %q", name, server.OAuth.AuthServerMetadataURL, want)
		}

		if server.OAuth.Scopes != claudeScope {
			t.Errorf("server %q oauth.scopes = %q, want %q", name, server.OAuth.Scopes, claudeScope)
		}
	}
}

// TestCountReadmeWords_SkipsCodeBlocks checks the counter ignores fenced code.
func TestCountReadmeWords_SkipsCodeBlocks(t *testing.T) {
	t.Parallel()

	prose := strings.TrimSpace(strings.Repeat("word ", 39))
	code := strings.TrimSpace(strings.Repeat("code ", 20))
	doc := prose + "\n\n```sh\n" + code + "\n```\n"

	if got := countReadmeWords(doc); got != 39 {
		t.Errorf("countReadmeWords = %d, want 39", got)
	}
}

// The description and the README carry the shared disclosure phrases of
// disclosure_test.go, plus the read-only launch notice; the README adds the
// retention, storage and read-receipt wording. The description is too short
// to mention the unlink lifetime of the stored anchors.
var (
	claudeDescriptionExtra = []string{"memory", "not available yet"}
	claudeReadmeExtra      = []string{
		"memory", "not available yet", "whatsapp web", "whatsmeow", "180 days", "message ids",
		"message_retention", "never sends an online or typing signal",
	}
	// claudeForbiddenExtra extends the shared forbidden list with the other
	// directories' names, which the Claude bundle must not mention.
	claudeForbiddenExtra = []string{"openai", "chatgpt", "google contacts"}
	// claudeDescriptionSkipped are shared phrases the description is too short
	// to carry: the unlink lifetime, what restarts the retention window and
	// the group member lists sentence.
	claudeDescriptionSkipped = []string{"until unlink", "received, sent or fetched", groupMembersPhrase}
)

// claudePhrases returns the phrases a text must contain and must not contain.
func claudePhrases(readme bool) (required, forbidden []string) {
	for _, phrase := range disclosurePhrases {
		if readme || !slices.Contains(claudeDescriptionSkipped, phrase) {
			required = append(required, phrase)
		}
	}

	if readme {
		required = append(required, claudeReadmeExtra...)
	} else {
		required = append(required, claudeDescriptionExtra...)
	}

	return required, append(append([]string{}, forbiddenPhrases...), claudeForbiddenExtra...)
}

// TestClaudePluginDisclosure checks the manifest description and README carry
// the disclosure and none of the forbidden promises.
func TestClaudePluginDisclosure(t *testing.T) {
	t.Parallel()

	var manifest claudeManifest

	readJSON(t, filepath.Join(claudePluginDir, ".claude-plugin/plugin.json"), &manifest)

	readme := readText(t, filepath.Join(claudePluginDir, "README.md"))

	for name, text := range map[string]string{"description": manifest.Description, "README": readme} {
		required, forbidden := claudePhrases(name == "README")
		text = whitespaceRun.ReplaceAllString(strings.ToLower(text), " ")

		for _, want := range required {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}

		for _, banned := range forbidden {
			if strings.Contains(text, banned) {
				t.Errorf("%s contains %q", name, banned)
			}
		}
	}
}

var codeFence = regexp.MustCompile("(?s)```.*?```")

// countReadmeWords counts the words outside fenced code blocks.
func countReadmeWords(doc string) int {
	return len(strings.Fields(codeFence.ReplaceAllString(doc, "")))
}

// readText returns the repository-relative file at path.
func readText(t *testing.T, path string) string {
	t.Helper()

	// fs.ReadFile on the repository root, not os.ReadFile on a variable path
	// (gosec G304): paths are repository-relative.
	raw, err := fs.ReadFile(os.DirFS(repoRoot), strings.TrimPrefix(filepath.ToSlash(path), repoRoot+"/"))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(raw)
}

// readJSON decodes the JSON file at path into v.
func readJSON(t *testing.T, path string, v any) {
	t.Helper()

	if err := json.Unmarshal([]byte(readText(t, path)), v); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}
