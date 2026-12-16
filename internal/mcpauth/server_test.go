package mcpauth_test

import (
	"strings"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

func TestNewValidation(t *testing.T) {
	t.Parallel()

	good := mcpauth.Config{
		Issuer: "https://mcp.example.com", Scope: "s", Secret: []byte(strings.Repeat("k", 32)),
		CallbackPath: "/oauth/google/callback", RefreshTTL: 90 * 24 * time.Hour,
	}

	cases := map[string]func(*mcpauth.Config){
		"http non-loopback issuer":   func(c *mcpauth.Config) { c.Issuer = "http://mcp.example.com" },
		"trailing slash":             func(c *mcpauth.Config) { c.Issuer += "/" },
		"issuer with a path":         func(c *mcpauth.Config) { c.Issuer += "/auth" },
		"issuer with a query":        func(c *mcpauth.Config) { c.Issuer += "?tenant=1" },
		"issuer with an empty query": func(c *mcpauth.Config) { c.Issuer += "?" },
		"issuer with a fragment":     func(c *mcpauth.Config) { c.Issuer += "#top" },
		"issuer with userinfo":       func(c *mcpauth.Config) { c.Issuer = "https://user@mcp.example.com" },
		"resource on another path":   func(c *mcpauth.Config) { c.Resource = c.Issuer + "/other" },
		"resource with a slash":      func(c *mcpauth.Config) { c.Resource = c.Issuer + "/mcp/" },
		"resource on another host":   func(c *mcpauth.Config) { c.Resource = "https://other.example.com/mcp" },
		"zero refresh lifetime":      func(c *mcpauth.Config) { c.RefreshTTL = 0 },
		"negative refresh lifetime":  func(c *mcpauth.Config) { c.RefreshTTL = -time.Hour },
		"empty scope":                func(c *mcpauth.Config) { c.Scope = "" },
		"short secret":               func(c *mcpauth.Config) { c.Secret = []byte("short") },
		"short rotated secret": func(c *mcpauth.Config) {
			c.RotatedSecrets = [][]byte{[]byte(strings.Repeat("o", 32)), []byte("short")}
		},
		"empty rotated secret":     func(c *mcpauth.Config) { c.RotatedSecrets = [][]byte{nil} },
		"no callback path":         func(c *mcpauth.Config) { c.CallbackPath = "" },
		"callback outside /oauth/": func(c *mcpauth.Config) { c.CallbackPath = "/google/callback" },
		"callback on /oauth/":      func(c *mcpauth.Config) { c.CallbackPath = "/oauth/" },
		"callback not clean":       func(c *mcpauth.Config) { c.CallbackPath = "/oauth/../callback" },
		"callback with a wildcard": func(c *mcpauth.Config) { c.CallbackPath = "/oauth/{name}/callback" },
		"callback with a query":    func(c *mcpauth.Config) { c.CallbackPath = "/oauth/callback?x=1" },
		"callback on authorize":    func(c *mcpauth.Config) { c.CallbackPath = "/oauth/authorize" },
		"callback on consent":      func(c *mcpauth.Config) { c.CallbackPath = "/oauth/consent" },
		"callback on token":        func(c *mcpauth.Config) { c.CallbackPath = "/oauth/token" },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := good
			mutate(&cfg)

			if _, err := mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u")); err == nil {
				t.Fatal("New succeeded, want error")
			}
		})
	}

	explicit := good
	explicit.Resource = good.Issuer + "/mcp"

	rotated := good
	rotated.RotatedSecrets = [][]byte{[]byte(strings.Repeat("o", 32)), []byte(strings.Repeat("p", 64))}

	for _, cfg := range []mcpauth.Config{good, explicit, rotated} {
		if _, err := mcpauth.New(cfg, mcpauth.OpenStore(nil, nil), conformance.NewFakeUpstream("u")); err != nil {
			t.Fatalf("valid config (resource %q) refused: %v", cfg.Resource, err)
		}
	}
}
