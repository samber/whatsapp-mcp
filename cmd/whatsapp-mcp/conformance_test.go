package main

import (
	"net/http/httptest"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

// TestConformanceWA runs the shared authorization suite against the server as
// serve wires it. Each case's upstream is replaced by a stub that signs every
// browser in as one fixed WhatsApp user.
func TestConformanceWA(t *testing.T) {
	t.Parallel()

	conformance.Run(t, func(t *testing.T, _ mcpauth.Upstream, opts mcpauth.Config) *httptest.Server {
		t.Helper()

		return newTestApp(t, opts).srv
	})
}
