package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// msgResponseFailed is the log line of every answer with a status of 400 or
	// more, whatever produced it: a tool call that reached its handler logs its
	// own line, but a bearer challenge, a refused request, a router 404 or an
	// OAuth error never does.
	msgResponseFailed = "http response failed"

	// minFailureStatus is the first status that is logged.
	minFailureStatus = http.StatusBadRequest
	// maxRouteLen bounds the path logged for a request no route matched: it comes
	// from the client.
	maxRouteLen = 80
	// routeUnmatched stands for the route of a request the mux did not match when
	// its pattern is unknown.
	routeUnmatched = "unmatched"
	// maxSniffedBody bounds the part of a failed JSON answer read to find its error code.
	maxSniffedBody = 4096
	// maxErrorCodeLen bounds an OAuth error code kept for the log.
	maxErrorCodeLen = 40
)

// errorCodePattern matches the error codes of RFC 6749 and RFC 6750
// (invalid_grant, invalid_token...): lowercase words with underscores. Anything
// else in an answer's "error" field is not logged, since it could quote data.
var errorCodePattern = regexp.MustCompile(`^[a-z][a-z_]*$`)

// LogFailures logs one line for each answer with a status of 400 or more:
// method, route, status, duration and, for a JSON answer, its OAuth error code
// or JSON-RPC error code. It never logs the query string, a header, a body or an
// error description, which can hold tokens, codes or user data.
//
// The level is error from 500, info for 401, 404 and 405 (a client probing, a
// stale link) and warn for the other 4xx. A nil logger selects slog.Default.
func LogFailures(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &failureRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()

		next.ServeHTTP(rec, r)

		if rec.status < minFailureStatus {
			return
		}

		l := log
		if l == nil {
			l = slog.Default()
		}

		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("route", routeOf(r)),
			slog.Int("status", rec.status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
		}

		attrs = append(attrs, rec.codeAttrs()...)

		l.LogAttrs(r.Context(), failureLevel(rec.status), msgResponseFailed, attrs...)
	})
}

// failureLevel is the log level of an answer with status.
func failureLevel(status int) slog.Level {
	switch {
	case status >= http.StatusInternalServerError:
		return slog.LevelError
	case status == http.StatusUnauthorized, status == http.StatusNotFound, status == http.StatusMethodNotAllowed:
		return slog.LevelInfo
	}

	return slog.LevelWarn
}

// routeOf is the mux pattern that served r, or a bounded copy of its path when
// no pattern is known (a 404, or a wrapper that copied the request).
func routeOf(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}

	if r.URL == nil || r.URL.Path == "" {
		return routeUnmatched
	}

	path := r.URL.Path
	if len(path) > maxRouteLen {
		path = path[:maxRouteLen]
		for !utf8.ValidString(path) {
			path = path[:len(path)-1]
		}
	}

	return path
}

// failureRecorder keeps the status an answer was written with and, for a failed
// JSON answer, the start of its body.
type failureRecorder struct {
	http.ResponseWriter

	status int
	wrote  bool
	body   []byte
}

func (f *failureRecorder) WriteHeader(code int) {
	if !f.wrote {
		f.status, f.wrote = code, true
	}

	f.ResponseWriter.WriteHeader(code)
}

func (f *failureRecorder) Write(p []byte) (int, error) {
	if !f.wrote {
		f.wrote = true
	}

	if f.status >= minFailureStatus && len(f.body) < maxSniffedBody &&
		strings.Contains(f.Header().Get("Content-Type"), "json") {
		room := maxSniffedBody - len(f.body)
		f.body = append(f.body, p[:min(room, len(p))]...)
	}

	return f.ResponseWriter.Write(p)
}

// Flush lets streamed answers (subscriptions/listen) reach the client.
func (f *failureRecorder) Flush() {
	if fl, ok := f.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Unwrap exposes the wrapped writer to http.ResponseController.
func (f *failureRecorder) Unwrap() http.ResponseWriter { return f.ResponseWriter }

// codeAttrs reads the error code of a failed JSON answer: oauth_error for
// {"error":"invalid_grant"}, rpc_code for {"error":{"code":-32602}}. Nothing
// else of the body is kept.
func (f *failureRecorder) codeAttrs() []slog.Attr {
	if len(f.body) == 0 {
		return nil
	}

	var doc struct {
		Error json.RawMessage `json:"error"`
	}

	if err := json.Unmarshal(f.body, &doc); err != nil || len(doc.Error) == 0 {
		return nil
	}

	var code string
	if err := json.Unmarshal(doc.Error, &code); err == nil {
		if len(code) <= maxErrorCodeLen && errorCodePattern.MatchString(code) {
			return []slog.Attr{slog.String("oauth_error", code)}
		}

		return nil
	}

	var rpc struct {
		Code *int `json:"code"`
	}

	if err := json.Unmarshal(doc.Error, &rpc); err == nil && rpc.Code != nil {
		return []slog.Attr{slog.Int("rpc_code", *rpc.Code)}
	}

	return nil
}
