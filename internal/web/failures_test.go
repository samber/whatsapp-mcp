package web

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// logged runs one request through LogFailures and returns the JSON log records.
func logged(t *testing.T, h http.Handler, method, target string) []map[string]any {
	t.Helper()

	var buf bytes.Buffer

	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := httptest.NewRecorder()

	LogFailures(log, h).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, target, nil))

	var out []map[string]any

	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}

		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}

		out = append(out, m)
	}

	return out
}

func status(code int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
}

func TestLogFailures_SuccessIsSilent(t *testing.T) {
	t.Parallel()

	for _, code := range []int{200, 204, 302, 399} {
		if got := logged(t, status(code), "GET", "/mcp"); len(got) != 0 {
			t.Fatalf("status %d logged %v", code, got)
		}
	}
}

func TestLogFailures_Levels(t *testing.T) {
	t.Parallel()

	cases := map[int]string{
		400: "WARN", 401: "INFO", 403: "WARN", 404: "INFO", 405: "INFO", 429: "WARN", 500: "ERROR", 503: "ERROR",
	}

	for code, level := range cases {
		got := logged(t, status(code), "POST", "/mcp")
		if len(got) != 1 {
			t.Fatalf("status %d: %d records", code, len(got))
		}

		if got[0]["level"] != level || got[0]["status"] != float64(code) || got[0]["method"] != "POST" {
			t.Fatalf("status %d: %v", code, got[0])
		}
	}
}

func TestLogFailures_NoQueryNoSecrets(t *testing.T) {
	t.Parallel()

	got := logged(t, status(400), "GET", "/oauth/callback?code=SECRETCODE&state=SECRETSTATE")
	if len(got) != 1 {
		t.Fatalf("records: %v", got)
	}

	raw, _ := json.Marshal(got[0])
	if strings.Contains(string(raw), "SECRET") {
		t.Fatalf("query leaked: %s", raw)
	}

	if got[0]["route"] != "/oauth/callback" {
		t.Fatalf("route: %v", got[0]["route"])
	}
}

func TestLogFailures_RouteIsBounded(t *testing.T) {
	t.Parallel()

	got := logged(t, status(404), "GET", "/"+strings.Repeat("a", 500))
	if route, _ := got[0]["route"].(string); len(route) > maxRouteLen {
		t.Fatalf("route length %d", len(route))
	}
}

func TestLogFailures_OAuthErrorCode(t *testing.T) {
	t.Parallel()

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)

		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"code abc123 expired for alice@example.com"}`))
	})

	got := logged(t, h, "POST", "/oauth/token")
	if got[0]["oauth_error"] != "invalid_grant" {
		t.Fatalf("oauth_error: %v", got[0])
	}

	raw, _ := json.Marshal(got[0])
	if strings.Contains(string(raw), "alice") || strings.Contains(string(raw), "abc123") {
		t.Fatalf("description leaked: %s", raw)
	}
}

func TestLogFailures_ErrorCodeMustLookLikeACode(t *testing.T) {
	t.Parallel()

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)

		_, _ = w.Write([]byte(`{"error":"user alice@example.com not found"}`))
	})

	got := logged(t, h, "POST", "/oauth/token")
	if _, ok := got[0]["oauth_error"]; ok {
		t.Fatalf("free text logged: %v", got[0])
	}
}

func TestLogFailures_RPCCode(t *testing.T) {
	t.Parallel()

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)

		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","error":{"code":-32600,"message":"bad id alice"}}`))
	})

	got := logged(t, h, "POST", "/mcp")
	if got[0]["rpc_code"] != float64(-32600) {
		t.Fatalf("rpc_code: %v", got[0])
	}

	raw, _ := json.Marshal(got[0])
	if strings.Contains(string(raw), "alice") {
		t.Fatalf("message leaked: %s", raw)
	}
}

func TestLogFailures_MuxPatternAndFlush(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush() // the test only needs the call to reach the recorder
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	got := logged(t, mux, "POST", "/mcp")
	if got[0]["route"] != "POST /mcp" {
		t.Fatalf("route: %v", got[0]["route"])
	}
}

func TestLogFailures_NilLoggerUsesDefault(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	LogFailures(nil, status(500)).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))

	if rec.Code != 500 {
		t.Fatalf("code %d", rec.Code)
	}
}
