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
	"sync"
	"time"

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

// defaultStreamStartInspectCap bounds how long stream-start inspection waits
// for the first data: event after at least one byte (e.g. keepalive comments)
// arrives when neither first_byte_timeout nor stream_idle_timeout is configured.
// On expiry, held bytes are released uninspected and the stream continues.
// Tests may override this variable synchronously.
var defaultStreamStartInspectCap = 10 * time.Second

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

type streamChunk struct {
	data []byte
	err  error
}

// streamPump reads chunks from an upstream body on a single background
// goroutine so inspectCap can stop inspecting without racing the underlying
// Reader or losing in-flight bytes.
type streamPump struct {
	ch        chan streamChunk
	done      chan struct{}
	closer    io.Closer
	closeOnce sync.Once
	closeErr  error
}

func newStreamPump(rc io.ReadCloser) *streamPump {
	p := &streamPump{
		ch:     make(chan streamChunk),
		done:   make(chan struct{}),
		closer: rc,
	}
	go func() {
		defer close(p.ch)
		for {
			buf := make([]byte, streamStartPeekBytes)
			n, err := rc.Read(buf)
			if n > 0 {
				select {
				case p.ch <- streamChunk{data: buf[:n], err: err}:
				case <-p.done:
					return
				}
			}
			if err != nil {
				if n == 0 {
					select {
					case p.ch <- streamChunk{err: err}:
					case <-p.done:
					}
				}
				return
			}
		}
	}()
	return p
}

func (p *streamPump) Close() error {
	p.closeOnce.Do(func() {
		close(p.done)
		p.closeErr = p.closer.Close()
	})
	return p.closeErr
}

type streamPumpReader struct {
	prefix     []byte
	pendingErr error
	pump       *streamPump
	eof        bool
}

func (r *streamPumpReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	if r.pendingErr != nil {
		err := r.pendingErr
		r.pendingErr = nil
		r.eof = true
		return 0, err
	}
	if r.eof {
		return 0, io.EOF
	}
	c, ok := <-r.pump.ch
	if !ok {
		r.eof = true
		return 0, io.EOF
	}
	if len(c.data) > 0 {
		n := copy(p, c.data)
		if n < len(c.data) {
			r.prefix = c.data[n:]
			r.pendingErr = c.err
			return n, nil
		}
		if c.err != nil {
			r.eof = true
		}
		return n, c.err
	}
	if c.err != nil {
		r.eof = true
		return 0, c.err
	}
	return 0, nil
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
//   - When inspectCap > 0 (neither first_byte_timeout nor stream_idle_timeout
//     is configured) and the cap elapses while waiting for the first data:
//     event after at least one byte has arrived, inspection stops and held
//     bytes are released uninspected so the stream continues normally.
//   - Any non-EOF read error during inspection surfaces as a pre-commit read
//     failure (504 on timeout/deadline, 502 truncated otherwise) and is never
//     retried.
//   - Otherwise, all held-back bytes are replayed byte-identically ahead of
//     the live stream.
//
// On error, resp.Body is closed before returning.
func inspectStreamStart(ctx, reqCtx context.Context, retry config.Retry, resp *http.Response, inspectCap time.Duration) (io.ReadCloser, *Result, bool, *attemptError) {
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

	if inspectCap > 0 {
		n := reader.Buffered()
		initial := make([]byte, n)
		_, _ = io.ReadFull(reader, initial)
		scanner := newSSEStartScanner(maxStreamStartBytes)
		done, rest, payload, ended := scanner.feed(initial, false)
		if done {
			tail := io.Reader(resp.Body)
			if len(rest) > 0 {
				tail = io.MultiReader(bytes.NewReader(rest), resp.Body)
			}
			return finalizeStreamStart(retry, resp, scanner.head, payload, ended, tail, resp.Body)
		}
		return inspectStreamStartWithCap(ctx, reqCtx, retry, resp, scanner, inspectCap)
	}

	head, rest, payload, ended, readErr := readFirstSSEData(reader, maxStreamStartBytes)
	if readErr != nil {
		resp.Body.Close()
		return nil, nil, false, &attemptError{
			RouterError: bodyReadRouterError(ctx, reqCtx, readErr),
		}
	}
	tail := io.Reader(reader)
	if len(rest) > 0 {
		tail = io.MultiReader(bytes.NewReader(rest), reader)
	}
	return finalizeStreamStart(retry, resp, head, payload, ended, tail, resp.Body)
}

func inspectStreamStartWithCap(ctx, reqCtx context.Context, retry config.Retry, resp *http.Response, scanner *sseStartScanner, inspectCap time.Duration) (io.ReadCloser, *Result, bool, *attemptError) {
	pump := newStreamPump(resp.Body)
	timer := time.NewTimer(inspectCap)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			return &streamPrefixBody{
				Reader: &streamPumpReader{prefix: scanner.head, pump: pump},
				closer: pump,
			}, nil, false, nil
		case c, ok := <-pump.ch:
			if !ok {
				_, _, payload, ended := scanner.feed(nil, true)
				return finalizeStreamStart(retry, resp, scanner.head, payload, ended, &streamPumpReader{pump: pump}, pump)
			}
			var feedErr error
			isEOF := false
			if c.err != nil {
				if errors.Is(c.err, io.EOF) {
					isEOF = true
				} else {
					feedErr = c.err
				}
			}
			if len(c.data) > 0 || isEOF {
				done, rest, payload, ended := scanner.feed(c.data, isEOF)
				if done {
					if feedErr != nil && payload == nil && !ended {
						_ = pump.Close()
						return nil, nil, false, &attemptError{
							RouterError: bodyReadRouterError(ctx, reqCtx, feedErr),
						}
					}
					r := &streamPumpReader{prefix: rest, pendingErr: c.err, pump: pump}
					return finalizeStreamStart(retry, resp, scanner.head, payload, ended, r, pump)
				}
			}
			if feedErr != nil {
				_ = pump.Close()
				return nil, nil, false, &attemptError{
					RouterError: bodyReadRouterError(ctx, reqCtx, feedErr),
				}
			}
		}
	}
}

func finalizeStreamStart(retry config.Retry, resp *http.Response, head, payload []byte, ended bool, tail io.Reader, closer io.Closer) (io.ReadCloser, *Result, bool, *attemptError) {
	if ended {
		_ = closer.Close()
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
			_ = closer.Close()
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
		Reader: io.MultiReader(bytes.NewReader(head), tail),
		closer: closer,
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

// sseStartScanner incrementally parses SSE bytes up to the first complete
// event carrying a data: field, while bounding buffered memory to limit.
//
// Comment lines (starting with ':') and blank lines are held and replayed when
// total buffered bytes stay within limit; if pure keepalive comments/blank
// lines push past limit, the leading keepalive prefix is dropped so inspection
// continues in bounded memory. If a single line or non-comment event preamble
// exceeds limit, inspection stops and held bytes are returned for unchanged
// passthrough.
type sseStartScanner struct {
	limit      int
	head       []byte
	data       [][]byte
	fields     bool // pending event has at least one non-comment field
	eventStart int  // byte offset in head where the pending event starts
	lineStart  int  // byte offset in head where the current line starts
	firstLine  bool // strip optional UTF-8 BOM when parsing line 1 only
}

func newSSEStartScanner(limit int) *sseStartScanner {
	return &sseStartScanner{
		limit:     limit,
		firstLine: true,
	}
}

func (s *sseStartScanner) dropPrefix(n int) {
	s.head = append(s.head[:0], s.head[n:]...)
	s.lineStart -= n
	s.eventStart -= n
	if s.eventStart < 0 {
		s.eventStart = 0
	}
}

func (s *sseStartScanner) feed(chunk []byte, eof bool) (done bool, rest, payload []byte, ended bool) {
	pos := 0
	for pos < len(chunk) {
		nl := bytes.IndexByte(chunk[pos:], '\n')
		if nl < 0 {
			rem := chunk[pos:]
			if len(s.head)+len(rem) >= s.limit {
				if len(s.data) == 0 {
					dropBefore := s.eventStart
					if !s.fields {
						dropBefore = s.lineStart
					}
					if dropBefore > 0 {
						s.dropPrefix(dropBefore)
					}
				}
				if len(s.head)+len(rem) >= s.limit {
					space := s.limit - len(s.head)
					if space > 0 {
						s.head = append(s.head, rem[:space]...)
						pos += space
					}
					return true, chunk[pos:], nil, false
				}
			}
			s.head = append(s.head, rem...)
			pos = len(chunk)
			break
		}
		lineEnd := pos + nl + 1
		part := chunk[pos:lineEnd]
		pos = lineEnd
		if len(s.head)+len(part) >= s.limit && len(s.data) == 0 {
			dropBefore := s.eventStart
			if !s.fields {
				dropBefore = s.lineStart
			}
			if dropBefore > 0 {
				s.dropPrefix(dropBefore)
			}
		}
		s.head = append(s.head, part...)
		if done, payload = s.finishLine(false); done {
			return true, chunk[pos:], payload, false
		}
	}
	if eof {
		if len(s.head) > s.lineStart {
			if done, payload = s.finishLine(true); done {
				return true, nil, payload, false
			}
		}
		if len(s.data) > 0 {
			return true, nil, bytes.Join(s.data, []byte("\n")), false
		}
		return true, nil, nil, true
	}
	return false, nil, nil, false
}

func (s *sseStartScanner) finishLine(atEOF bool) (done bool, payload []byte) {
	if len(s.head) > s.limit && len(s.data) == 0 && s.eventStart > 0 {
		s.dropPrefix(s.eventStart)
	}
	rawLine := s.head[s.lineStart:]
	if s.firstLine {
		s.firstLine = false
		rawLine = bytes.TrimPrefix(rawLine, []byte{0xEF, 0xBB, 0xBF})
	}
	trimmed := bytes.TrimRight(rawLine, "\r\n")
	curLineStart := s.lineStart
	s.lineStart = len(s.head)

	if value, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
		if !s.fields {
			s.fields = true
			s.eventStart = curLineStart
		}
		s.data = append(s.data, bytes.Clone(bytes.TrimPrefix(value, []byte(" "))))
	}

	if atEOF {
		if len(s.data) > 0 {
			return true, bytes.Join(s.data, []byte("\n"))
		}
		return false, nil
	}

	if len(s.data) > 0 {
		if len(trimmed) == 0 {
			return true, bytes.Join(s.data, []byte("\n"))
		}
		if len(s.head) > s.limit {
			return true, nil
		}
		return false, nil
	}

	switch {
	case len(trimmed) == 0:
		// A blank line ends a data-less event; nothing pending belongs to
		// the event that will carry the first data field.
		s.fields = false
		s.eventStart = len(s.head)
	case trimmed[0] != ':':
		if !s.fields {
			s.fields = true
			s.eventStart = curLineStart
		}
	}

	if len(s.head) > s.limit {
		if !s.fields {
			if curLineStart == 0 {
				return true, nil
			}
			s.head = s.head[:0]
			s.lineStart = 0
			s.eventStart = 0
			return false, nil
		}
		if s.eventStart > 0 {
			s.dropPrefix(s.eventStart)
		}
		if len(s.head) > s.limit {
			return true, nil
		}
	}
	return false, nil
}

// readFirstSSEData reads from r until the first complete SSE event carrying a
// data: field, returning the exact held bytes, any unconsumed bytes from the
// final read, and the joined data payload. ended is true when r reaches io.EOF
// before any data: field.
func readFirstSSEData(r *bufio.Reader, limit int) (head, rest, payload []byte, ended bool, err error) {
	scanner := newSSEStartScanner(limit)
	buf := make([]byte, streamStartPeekBytes)
	for {
		n, readErr := r.Read(buf)
		isEOF := errors.Is(readErr, io.EOF)
		if n > 0 || isEOF {
			done, rem, pay, end := scanner.feed(buf[:n], isEOF)
			if done {
				if readErr != nil && !isEOF && pay == nil && !end {
					return scanner.head, nil, nil, false, readErr
				}
				return scanner.head, rem, pay, end, nil
			}
		}
		if readErr != nil && !isEOF {
			return scanner.head, nil, nil, false, readErr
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
