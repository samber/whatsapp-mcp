package tools

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	batchOfOneCall = `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connection_status","arguments":{}}}]`
	singleCall     = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
)

// postMCP sends body to the harness's /mcp with the bearer token (empty
// token: none) and the given MCP-Protocol-Version (empty: no header).
func postMCP(t *testing.T, h *harness, token, version, body string) (int, string, http.Header) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	if version != "" {
		req.Header.Set("Mcp-Protocol-Version", version)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(raw), resp.Header
}

func TestRefuseBatches(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		version string
		body    string
	}{
		"no version header":        {"", batchOfOneCall},
		"old version header":       {"2025-03-26", batchOfOneCall},
		"current version header":   {"2025-06-18", batchOfOneCall},
		"newest version header":    {"2026-07-28", batchOfOneCall},
		"leading space":            {"", "   " + batchOfOneCall},
		"leading mixed whitespace": {"", " \t\r\n \n" + batchOfOneCall},
		"empty batch":              {"", "[]"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, withOnlyTools(toolConnectionStatus))

			status, body, header := postMCP(t, h, testToken, c.version, c.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %q", status, body)
			}

			if ct := header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}

			const want = `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"JSON-RPC batches are not supported: send one request per HTTP call"}}`
			if strings.TrimSpace(body) != want {
				t.Errorf("body = %q, want %q", body, want)
			}

			if n := h.accounts.statusReads(); n != 0 {
				t.Errorf("%d status reads: a tool handler ran for a refused batch", n)
			}

			if got := unlabeledMetricValue(t, h.reg, "whatsapp_mcp_batch_requests_refused_total"); got != 1 {
				t.Errorf("batch_requests_refused_total = %v, want 1", got)
			}
		})
	}
}

func TestRefuseBatches_TooMuchLeadingWhitespace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolConnectionStatus))

	status, body, _ := postMCP(t, h, testToken, "", strings.Repeat(" ", maxLeadingWhitespace+1)+singleCall)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}

	var got struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body %q is not JSON: %v", body, err)
	}

	if got.Error.Code != -32600 || got.Error.Message != "invalid request" {
		t.Errorf("error = %+v, want code -32600 message invalid request", got.Error)
	}

	// Exactly the bound is still read.
	if status, _, _ := postMCP(t, h, testToken, "", strings.Repeat(" ", maxLeadingWhitespace)+singleCall); status != http.StatusOK {
		t.Errorf("status with %d leading spaces = %d, want 200", maxLeadingWhitespace, status)
	}
}

func TestRefuseBatches_SingleRequestsPass(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolConnectionStatus))

	for name, body := range map[string]string{
		"plain":              singleCall,
		"leading whitespace": "\n\t " + singleCall,
		"array inside":       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connection_status","arguments":{"extra":[1]}}}`,
	} {
		status, got, _ := postMCP(t, h, testToken, "", body)
		if status != http.StatusOK {
			t.Errorf("%s: status = %d, want 200; body %q", name, status, got)
		}
	}

	if got := unlabeledMetricValue(t, h.reg, "whatsapp_mcp_batch_requests_refused_total"); got != 0 {
		t.Errorf("batch_requests_refused_total = %v, want 0", got)
	}
}

func TestRefuseBatches_UnauthenticatedGets401(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolConnectionStatus))

	status, _, header := postMCP(t, h, "", "", batchOfOneCall)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}

	if header.Get("WWW-Authenticate") == "" {
		t.Error("401 without a WWW-Authenticate challenge")
	}

	if got := unlabeledMetricValue(t, h.reg, "whatsapp_mcp_batch_requests_refused_total"); got != 0 {
		t.Errorf("batch_requests_refused_total = %v, want 0: the bearer check must run first", got)
	}
}

func TestRequestBodyCap(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolConnectionStatus))

	pad := strings.Repeat("a", maxRequestBodyBytes)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connection_status","arguments":{"pad":"` + pad + `"}}}`

	status, got, _ := postMCP(t, h, testToken, "", body)
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413; body %.100q", status, got)
	}
}

// TestRefuseBatches_NoPrefixSmugglesABatch guards the one assumption
// refuseBatches rests on: go-sdk's decoder skips the same four whitespace
// bytes and nothing else. Were it to skip another byte (a byte order mark, a
// form feed, a no-break space), a batch behind that byte would pass the peek
// and still run.
func TestRefuseBatches_NoPrefixSmugglesABatch(t *testing.T) {
	t.Parallel()

	h := newHarness(t, withOnlyTools(toolConnectionStatus))

	prefixes := []string{"\xef\xbb\xbf", "\xc2\xa0", "\xe2\x80\x8b", "\xe2\x80\xa8", "//\n", "/**/"}
	for b := range 256 {
		prefixes = append(prefixes, string([]byte{byte(b)}))
	}

	for _, prefix := range prefixes {
		status, _, _ := postMCP(t, h, testToken, "", prefix+batchOfOneCall)

		if n := h.accounts.statusReads(); n != 0 {
			t.Fatalf("prefix %q: a batched tool call ran (status %d, %d status reads)", prefix, status, n)
		}

		if status == http.StatusOK {
			t.Fatalf("prefix %q: status 200 for a batch", prefix)
		}
	}
}
