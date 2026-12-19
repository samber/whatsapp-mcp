package tools

import (
	"bufio"
	"io"
	"net/http"
	"strconv"

	"github.com/samber/whatsapp-mcp/internal/obs"
)

const (
	// maxRequestBodyBytes caps a request body. The largest legitimate tool call
	// stays a few hundred KiB at most, so 1 MiB leaves a margin, while go-sdk's
	// default of 4 MiB makes each refused or queued request four times dearer.
	maxRequestBodyBytes = 1 << 20
	// maxLeadingWhitespace bounds the whitespace skipped before the first
	// JSON byte: a body that opens with more is not a request any client
	// sends, and the scan must not read without limit.
	maxLeadingWhitespace = 512
	// jsonRPCInvalidRequest is the JSON-RPC code for a body that is not a valid request.
	jsonRPCInvalidRequest = -32600
	// msgBatchRefused tells a client why its body was refused.
	msgBatchRefused = "JSON-RPC batches are not supported: send one request per HTTP call"
	// msgInvalidRequest answers a body the scan could not classify.
	msgInvalidRequest = "invalid request"
	// batchStart is the first byte of a JSON-RPC batch: a JSON array.
	batchStart = '['
)

// refuseBatches answers 400 to a POST whose body is a JSON-RPC batch (a JSON
// array), before go-sdk reads it. Every protocol version this server serves
// (2025-06-18 and later) removed batching, so no legitimate client is refused;
// go-sdk itself refuses a batch only when the MCP-Protocol-Version header is
// present, and one HTTP request would then run many calls past the in-flight
// cap. The body is peeked, not consumed: everything else reaches next intact.
func refuseBatches(metrics *obs.Metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}

		// One byte more than the whitespace bound: the byte after it is read too.
		br := bufio.NewReaderSize(r.Body, maxLeadingWhitespace+1)
		r.Body = readCloser{Reader: br, Closer: r.Body}

		first, tooLong := firstJSONByte(br)
		if tooLong {
			writeRPCError(w, msgInvalidRequest)
			return
		}

		if first == batchStart {
			metrics.BatchRefused()
			writeRPCError(w, msgBatchRefused)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// readCloser reads from the buffered reader and closes the original body.
type readCloser struct {
	io.Reader
	io.Closer
}

// firstJSONByte peeks at the first byte of br that is not JSON whitespace,
// without consuming anything. It returns 0 when the body ends or fails first
// (go-sdk then reports the same condition), and tooLong when more than
// maxLeadingWhitespace whitespace bytes come first.
func firstJSONByte(br *bufio.Reader) (first byte, tooLong bool) {
	for n := 1; n <= maxLeadingWhitespace+1; n++ {
		b, err := br.Peek(n)
		if err != nil {
			return 0, false
		}

		switch c := b[n-1]; c {
		case ' ', '\t', '\r', '\n':
		default:
			return c, false
		}
	}

	return 0, true
}

// writeRPCError answers 400 with a JSON-RPC error whose id is null, as the
// specification asks when the request id cannot be read.
func writeRPCError(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)

	// The message is one of two constants: no escaping is needed.
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":null,"error":{"code":`+strconv.Itoa(jsonRPCInvalidRequest)+`,"message":"`+message+`"}}`)
}
