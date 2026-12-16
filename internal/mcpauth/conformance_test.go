package mcpauth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/mcpauth/conformance"
)

// testApp is the smallest app that satisfies the conformance suite: the auth
// server mounted beside a /mcp endpoint guarded by its verifier.
func testApp(t *testing.T, up mcpauth.Upstream, opts mcpauth.Config) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	opts.Issuer = srv.URL
	opts.Resource = srv.URL + "/mcp"

	as, err := mcpauth.New(opts, mcpauth.OpenStore(openTestDB(t), opts.Now), up)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	as.Mount(mux)
	mux.Handle("/mcp", auth.RequireBearerToken(as.Verifier(), &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: as.ResourceMetadataURL(),
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))

	return srv
}

func TestConformance(t *testing.T) {
	t.Parallel()

	conformance.Run(t, testApp)
}
