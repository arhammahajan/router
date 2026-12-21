package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/upstreamerr"
)

const (
	// streamStartPeekBytes is the bufio.Reader buffer size used while
	// inspecting the start of a streaming response.
	streamStartPeekBytes = 4 * 1024

	// maxStreamStartBytes bounds how much of an SSE stream is held back while
	// looking for its first data event. Pure keepalive comments and blank lines
	// beyond this bound are dropped while waiting; a single line or event
	// preamble that exceeds it stops inspection and streams through unchanged.
	maxStreamStartBytes = 64 * 1024

	// emptyStreamMessage is the fixed pre-commit 502 error message returned
	// when a 200 stream ends cleanly before delivering any data.
	emptyStreamMessage = "upstream returned an empty stream"
)

// embeddedErrorResourceKeys identify JSON objects that represent normal API
// responses or stream events rather than bare error payloads.
var embeddedErrorResourceKeys = [...]string{
	"id", "object", "choices", "data", "output", "content",
	"candidates", "usage", "response", "delta", "content_block",
}

// streamPrefixBody replays any buffered bytes ahead of the live upstream body
// while ensuring Close always closes the underlying upstream body.
type streamPrefixBody struct {
	io.Reader
	closer io.Closer
}

func (b *streamPrefixBody) Close() error {
	return b.closer.Close()
}

// inspectStreamStart checks the beginning of an HTTP 200 streaming response
// before the caller commits downstream response headers:
//   - For any Content-Type, an empty body fails with pre-commit HTTP 502.
//   - For non-SSE Content-Types (e.g. Gemini JSON-array streams), the stream
//     passes through byte-identically once at least one byte is available.
//   - For text/event-stream, whole lines are read up to the first complete
//     event carrying a data: field (holding back at most 64 KiB). If the first
//     data payload is an in-band error, it is mapped to an HTTP status and
//     returned as a Failed result eligible for the retry policy. If the stream
//     ends cleanly before any data event, it fails with pre-commit HTTP 502.
//   - Any non-EOF read error during inspection surfaces as a pre-commit read
//     failure (504 on timeout/deadline, 502 truncated otherwise) and is never
//     retried.
//   - Otherwise, all held-back bytes are replayed byte-identically ahead of
//     the live stream.
//
// On error, resp.Body is closed before returning.
func inspectStreamStart(ctx, reqCtx context.Context, retry config.Retry, resp *http.Response) (io.ReadCloser, *Result, bool, *attemptError) {
	reader := bufio.NewReaderSize(resp.Body, streamStartPeekBytes)
	if _, err := reader.Peek(1); err != nil {
		resp.Body.Close()
		if errors.Is(err, io.EOF) {
			return nil, nil, retryableStatus(retry, http.StatusBadGateway), &attemptError{
				RouterError: &protocol.RouterError{
					Status: http.StatusBadGateway,
					Code:   protocol.CodeUpstreamTruncated,
					Msg:    emptyStreamMessage,
				},
				retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
				detail:     attemptDetail{emptyStream: true},
			}
		}
		return nil, nil, false, &attemptError{
			RouterError: bodyReadRouterError(ctx, reqCtx, err),
		}
	}

	if !isSSEContentType(resp.Header.Get("Content-Type")) {
		return &streamPrefixBody{Reader: reader, closer: resp.Body}, nil, false, nil
	}

	head, payload, ended, readErr := readFirstSSEData(reader, maxStreamStartBytes)
	if readErr != nil {
		resp.Body.Close()
		return nil, nil, false, &attemptError{
			RouterError: bodyReadRouterError(ctx, reqCtx, readErr),
		}
	}
	if ended {
		resp.Body.Close()
		return nil, nil, retryableStatus(retry, http.StatusBadGateway), &attemptError{
			RouterError: &protocol.RouterError{
				Status: http.StatusBadGateway,
				Code:   protocol.CodeUpstreamTruncated,
				Msg:    emptyStreamMessage,
			},
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			detail:     attemptDetail{emptyStream: true},
		}
	}
	if payload != nil {
		if embedded := parseEmbeddedStreamError(payload); embedded != nil {
			resp.Body.Close()
			errHeader := resp.Header.Clone()
			errHeader.Set("Content-Type", "application/json")
			ra := parseRetryAfter(resp.Header.Get("Retry-After"))
			cls := upstreamerr.Classify(embedded.status, errHeader, embedded.body)
			if strings.TrimSpace(resp.Header.Get("Retry-After")) == "" && cls.RetryDelay > 0 {
				ra = cls.RetryDelay
			}
			return nil, &Result{
				Status:         embedded.status,
				Header:         errHeader,
				Body:           embedded.body,
				Failed:         true,
				Classification: cls,
			}, retryableStatus(retry, embedded.status) && !cls.NonRetryable, &attemptError{
				RouterError: upErr(embedded.status),
				retryAfter:  ra,
				detail:      attemptDetail{httpFailed: true},
			}
		}
	}

	return &streamPrefixBody{
		Reader: io.MultiReader(bytes.NewReader(head), reader),
		closer: resp.Body,
	}, nil, false, nil
}

func isSSEContentType(ct string) bool {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return false
	}
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	return strings.EqualFold(ct, "text/event-stream")
}

// readFirstSSEData reads whole lines from r until the first complete SSE event
// carrying a data: field, returning the exact held bytes and joined data
// payload. ended is true when r reaches io.EOF before any data: field.
//
// While waiting for the first data event, comment lines (starting with ':')
// and blank lines are held and replayed when total buffered bytes stay within
// limit; if pure keepalive comments/blank lines push past limit, the leading
// keepalive prefix is dropped so inspection continues in bounded memory. If a
// single line or non-comment event preamble exceeds limit, inspection stops
// and all held bytes are returned for unchanged passthrough.
func readFirstSSEData(r *bufio.Reader, limit int) (head, payload []byte, ended bool, err error) {
	var data [][]byte
	fields := false   // pending event has at least one non-comment field
	eventStart := 0   // byte offset in head where the pending event starts
	firstLine := true // strip optional UTF-8 BOM when parsing line 1 only

	for {
		lineStart := len(head)
		line, readErr := r.ReadSlice('\n')
		for errors.Is(readErr, bufio.ErrBufferFull) {
			if len(head)+len(line) >= limit {
				if len(data) == 0 {
					dropBefore := eventStart
					if !fields {
						dropBefore = lineStart
					}
					if dropBefore > 0 {
						head = append(head[:0], head[dropBefore:]...)
						lineStart -= dropBefore
						eventStart = 0
					}
				}
				if len(head)+len(line) >= limit {
					break
				}
			}
			head = append(head, line...)
			line, readErr = r.ReadSlice('\n')
		}
		head = append(head, line...)
		if errors.Is(readErr, bufio.ErrBufferFull) {
			return head, nil, false, nil
		}

		// If a keepalive prefix sits ahead of a pending event and this line
		// pushed total held bytes past limit, drop only the leading keepalive
		// comments/blank lines before extracting data slices.
		if len(head) > limit && len(data) == 0 && eventStart > 0 {
			head = append(head[:0], head[eventStart:]...)
			lineStart -= eventStart
			eventStart = 0
		}

		rawLine := head[lineStart:]
		if firstLine {
			firstLine = false
			rawLine = bytes.TrimPrefix(rawLine, []byte{0xEF, 0xBB, 0xBF})
		}
		trimmed := bytes.TrimRight(rawLine, "\r\n")

		if value, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
			if !fields {
				fields = true
				eventStart = lineStart
			}
			data = append(data, bytes.Clone(bytes.TrimPrefix(value, []byte(" "))))
		}

		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return head, nil, false, readErr
			}
			// A final SSE event may end at EOF without a trailing blank line.
			if len(data) > 0 {
				return head, bytes.Join(data, []byte("\n")), false, nil
			}
			return head, nil, true, nil
		}

		if len(data) > 0 {
			if len(trimmed) == 0 {
				return head, bytes.Join(data, []byte("\n")), false, nil
			}
			if len(head) > limit {
				return head, nil, false, nil
			}
			continue
		}

		switch {
		case len(trimmed) == 0:
			// A blank line ends a data-less event; nothing pending belongs to
			// the event that will carry the first data field.
			fields = false
			eventStart = len(head)
		case trimmed[0] != ':':
			if !fields {
				fields = true
				eventStart = lineStart
			}
		}

		if len(head) > limit {
			if !fields {
				head = head[:0]
				eventStart = 0
				continue
			}
			if eventStart > 0 {
				head = append(head[:0], head[eventStart:]...)
				eventStart = 0
			}
			if len(head) > limit {
				return head, nil, false, nil
			}
		}
	}
}

type embeddedStreamError struct {
	status int
	body   []byte
}

// parseEmbeddedStreamError classifies the first SSE data payload as an in-band
// upstream error across OpenAI Chat, OpenAI Responses, Anthropic Messages, and
// Gemini SSE formats. Returns nil for ordinary streaming chunks, including
// legitimate Responses response.failed / response.incomplete events.
func parseEmbeddedStreamError(payload []byte) *embeddedStreamError {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' || !bytes.Contains(trimmed, []byte(`"error"`)) {
		return nil
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil
	}

	for _, key := range embeddedErrorResourceKeys {
		if _, exists := top[key]; exists {
			return nil
		}
	}

	rawErr, hasErr := top["error"]
	hasNonNullErr := hasErr && !isJSONNull(rawErr)
	topType := jsonStringValue(top["type"])

	if !hasNonNullErr && topType != "error" {
		return nil
	}

	var nested map[string]json.RawMessage
	if hasNonNullErr {
		_ = json.Unmarshal(rawErr, &nested)
	}

	status := embeddedErrorStatus(top, nested)
	body := trimmed
	if !hasNonNullErr {
		// Flat Responses SSE {"type":"error","code":...,"message":...} lacks
		// the HTTP {"error":{...}} envelope expected by OpenAI clients.
		body = wrapOpenAIErrorEnvelope(status, top)
	}
	return &embeddedStreamError{
		status: status,
		body:   body,
	}
}

// embeddedErrorStatus maps an embedded error payload to an HTTP status:
//  1. A numeric 4xx/5xx code (integer or numeric string) in error.code,
//     error.status, top-level code, or top-level status.
//  2. A known symbolic error type/code/status string:
//     rate_limit_error / rate_limit_exceeded -> 429
//     overloaded_error -> 503
//     authentication_error -> 401
//     permission_error -> 403
//     invalid_request_error -> 400
//     not_found_error -> 404
//     api_error / server_error -> 500
//     (plus google.rpc status fallbacks when numeric code is omitted).
//  3. Otherwise 502 Bad Gateway.
func embeddedErrorStatus(top, nested map[string]json.RawMessage) int {
	for _, raw := range []json.RawMessage{
		nested["code"],
		nested["status"],
		top["code"],
		top["status"],
	} {
		if code, ok := jsonHTTPStatus(raw); ok {
			return code
		}
	}

	for _, raw := range []json.RawMessage{
		nested["type"],
		nested["code"],
		nested["status"],
		top["code"],
		top["status"],
	} {
		if status, ok := mapKnownErrorType(jsonStringValue(raw)); ok {
			return status
		}
	}

	return http.StatusBadGateway
}

func mapKnownErrorType(v string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "rate_limit_error", "rate_limit_exceeded", "resource_exhausted", "insufficient_quota":
		return http.StatusTooManyRequests, true
	case "overloaded_error", "unavailable":
		return http.StatusServiceUnavailable, true
	case "authentication_error", "unauthenticated":
		return http.StatusUnauthorized, true
	case "permission_error", "permission_denied":
		return http.StatusForbidden, true
	case "invalid_request_error", "invalid_argument", "context_length_exceeded":
		return http.StatusBadRequest, true
	case "not_found_error", "not_found":
		return http.StatusNotFound, true
	case "api_error", "server_error", "internal":
		return http.StatusInternalServerError, true
	default:
		return 0, false
	}
}

func wrapOpenAIErrorEnvelope(status int, top map[string]json.RawMessage) []byte {
	msg := jsonStringValue(top["message"])
	if msg == "" {
		msg = upErr(status).Msg
	}
	errObj := map[string]any{
		"message": msg,
		"type":    openAIErrorTypeForStatus(status),
		"param":   nil,
		"code":    nil,
	}
	if raw, ok := top["param"]; ok && len(bytes.TrimSpace(raw)) > 0 {
		errObj["param"] = raw
	}
	if raw, ok := top["code"]; ok && len(bytes.TrimSpace(raw)) > 0 {
		errObj["code"] = raw
	}
	b, err := json.Marshal(map[string]any{"error": errObj})
	if err != nil {
		return nil
	}
	return b
}

func openAIErrorTypeForStatus(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		if status >= 500 {
			return "server_error"
		}
		return "invalid_request_error"
	}
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func jsonStringValue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return ""
	}
	return s
}

func jsonHTTPStatus(raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var token string
	if trimmed[0] == '"' {
		if err := json.Unmarshal(trimmed, &token); err != nil {
			return 0, false
		}
		token = strings.TrimSpace(token)
	} else {
		token = string(trimmed)
	}
	n, err := strconv.Atoi(token)
	if err != nil || n < 400 || n > 599 {
		return 0, false
	}
	return n, true
}
