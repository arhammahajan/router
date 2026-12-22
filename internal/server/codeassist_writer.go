package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
)

const (
	defaultMaxSSEEventBytes = 32 << 20
	jsonWrapPrefix          = `{"response":`
	sseWrapPrefix           = `data: {"response":`
)

type caMode uint8

const (
	modeUndecided caMode = iota
	modePassthrough
	modeSSE
	modeJSON
)

type caCRState uint8

const (
	crNone caCRState = iota
	crIgnore
	crEmit
	crBuffer
)

// codeAssistWriter wraps a 2xx Gemini response in the Code Assist envelope.
// See RTR-8 in docs/features.md. The caller must call Close when the handler
// returns.
type codeAssistWriter struct {
	w             http.ResponseWriter
	traceField    []byte // pre-encoded `,"traceId":"<id>"}`
	maxEventBytes int

	mode   caMode
	status int
	closed bool
	err    error

	jsonBuf bytes.Buffer

	// Linear SSE scanner state; buffered bytes are never rescanned on Write.
	eventBuf     []byte
	lineStart    int
	inEvent      bool
	inComment    bool
	overflow     bool
	overflowLine bool
	cr           caCRState
}

func newCodeAssistWriter(w http.ResponseWriter, traceID string) *codeAssistWriter {
	return &codeAssistWriter{
		w:             w,
		traceField:    encodeTraceField(traceID),
		maxEventBytes: defaultMaxSSEEventBytes,
	}
}

func encodeTraceField(traceID string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`,"traceId":`)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(traceID)
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b[len(b)-1] = '}'
	} else {
		b = append(b, '}')
	}
	return b
}

func (c *codeAssistWriter) Header() http.Header {
	return c.w.Header()
}

func (c *codeAssistWriter) WriteHeader(code int) {
	if c.mode != modeUndecided {
		return
	}
	// Interim 1xx responses pass through without committing a final status.
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		c.w.WriteHeader(code)
		return
	}
	if code < 200 || code >= 300 {
		c.mode = modePassthrough
		c.w.WriteHeader(code)
		return
	}
	// Any 2xx body may be wrapped, so an upstream Content-Length is no longer valid.
	c.w.Header().Del("Content-Length")
	if upstreamMediaType(c.w.Header().Get("Content-Type")) == "text/event-stream" {
		c.mode = modeSSE
		c.w.WriteHeader(code)
		return
	}
	c.mode = modeJSON
	c.status = code
}

func (c *codeAssistWriter) Write(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if c.mode == modeUndecided {
		c.WriteHeader(http.StatusOK)
	}
	switch c.mode {
	case modePassthrough:
		n, err := c.w.Write(p)
		if err != nil {
			c.err = err
		}
		return n, err
	case modeJSON:
		if len(p) > 0 {
			_, _ = c.jsonBuf.Write(p)
		}
		return len(p), nil
	case modeSSE:
		if len(p) == 0 {
			return 0, nil
		}
		if err := c.writeSSE(p); err != nil {
			return 0, err
		}
		return len(p), nil
	default:
		return 0, nil
	}
}

// Flush implements http.Flusher.
func (c *codeAssistWriter) Flush() {
	_ = c.FlushError()
}

// FlushError satisfies http.ResponseController.Flush. Buffered JSON and
// undecided responses must not flush downstream early, which would commit
// headers and an implicit 200.
func (c *codeAssistWriter) FlushError() error {
	if c.mode != modeSSE && c.mode != modePassthrough {
		return nil
	}
	if c.err != nil {
		return c.err
	}
	err := http.NewResponseController(c.w).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.err = err
	}
	return err
}

// Unwrap lets http.ResponseController reach SetWriteDeadline and
// SetReadDeadline and lets noteAttemptRouterError walk the writer chain.
// ResponseController checks FlushError before Unwrap, so Flush still routes
// through FlushError.
func (c *codeAssistWriter) Unwrap() http.ResponseWriter {
	return c.w
}

// Close writes whatever is still buffered. It is idempotent and does nothing
// if nothing was ever written.
func (c *codeAssistWriter) Close() error {
	if c.closed {
		return c.err
	}
	c.closed = true
	if c.err != nil {
		return c.err
	}
	switch c.mode {
	case modeJSON:
		c.w.Header().Del("Content-Length")
		c.w.WriteHeader(c.status)
		body := c.jsonBuf.Bytes()
		if len(body) == 0 {
			return nil
		}
		if trimmed, ok := shouldWrapJSON(body); ok {
			out := make([]byte, 0, len(jsonWrapPrefix)+len(trimmed)+len(c.traceField))
			out = append(out, jsonWrapPrefix...)
			out = append(out, trimmed...)
			out = append(out, c.traceField...)
			return c.writeDownstream(out)
		}
		return c.writeDownstream(body)
	case modeSSE:
		if len(c.eventBuf) == 0 {
			return nil
		}
		return c.flushSSEEvent(true, 0)
	default:
		return nil
	}
}

func (c *codeAssistWriter) writeDownstream(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	_, err := c.w.Write(b)
	if err != nil {
		c.err = err
	}
	return err
}

func (c *codeAssistWriter) eventLimit() int {
	if c.maxEventBytes > 0 {
		return c.maxEventBytes
	}
	return defaultMaxSSEEventBytes
}

func (c *codeAssistWriter) resetEventBuf() {
	if cap(c.eventBuf) > 64*1024 {
		c.eventBuf = nil
	} else {
		c.eventBuf = c.eventBuf[:0]
	}
	c.lineStart = 0
	c.inEvent = false
}

func (c *codeAssistWriter) enterOverflow(withLF bool) error {
	if len(c.eventBuf) > 0 {
		if err := c.writeDownstream(c.eventBuf); err != nil {
			return err
		}
	}
	if withLF {
		if err := c.writeDownstream([]byte{'\n'}); err != nil {
			return err
		}
		c.overflowLine = false
	} else {
		c.overflowLine = len(c.eventBuf) > c.lineStart
	}
	c.resetEventBuf()
	c.overflow = true
	return nil
}

func (c *codeAssistWriter) writeSSE(p []byte) error {
	limit := c.eventLimit()
	pos := 0
	for pos < len(p) {
		if c.cr != crNone {
			if p[pos] == '\n' {
				cr := c.cr
				c.cr = crNone
				pos++
				switch cr {
				case crIgnore:
				case crEmit:
					if err := c.writeDownstream([]byte{'\n'}); err != nil {
						return err
					}
				case crBuffer:
					if len(c.eventBuf)+1 > limit {
						if err := c.enterOverflow(true); err != nil {
							return err
						}
					} else {
						c.eventBuf = append(c.eventBuf, '\n')
						c.lineStart = len(c.eventBuf)
					}
				}
				continue
			}
			c.cr = crNone
		}

		if c.overflow {
			idx := bytes.IndexAny(p[pos:], "\r\n")
			if idx < 0 {
				if err := c.writeDownstream(p[pos:]); err != nil {
					return err
				}
				c.overflowLine = true
				return nil
			}
			eol := p[pos+idx]
			if err := c.writeDownstream(p[pos : pos+idx+1]); err != nil {
				return err
			}
			if idx > 0 || c.overflowLine {
				c.overflowLine = false
			} else {
				c.overflow = false
			}
			if eol == '\r' {
				c.cr = crEmit
			}
			pos += idx + 1
			continue
		}

		if c.inComment {
			idx := bytes.IndexAny(p[pos:], "\r\n")
			if idx < 0 {
				return c.writeDownstream(p[pos:])
			}
			eol := p[pos+idx]
			if err := c.writeDownstream(p[pos : pos+idx+1]); err != nil {
				return err
			}
			c.inComment = false
			if eol == '\r' {
				c.cr = crEmit
			}
			pos += idx + 1
			continue
		}

		if len(c.eventBuf) == c.lineStart && p[pos] == ':' {
			c.inComment = true
			continue
		}

		idx := bytes.IndexAny(p[pos:], "\r\n")
		if idx < 0 {
			seg := p[pos:]
			if len(c.eventBuf)+len(seg) > limit {
				if err := c.enterOverflow(false); err != nil {
					return err
				}
				continue
			}
			c.eventBuf = append(c.eventBuf, seg...)
			return nil
		}

		seg := p[pos : pos+idx]
		eol := p[pos+idx]

		if len(seg) == 0 && len(c.eventBuf) == c.lineStart {
			pos += idx + 1
			if !c.inEvent {
				if err := c.writeDownstream([]byte{eol}); err != nil {
					return err
				}
				if eol == '\r' {
					c.cr = crEmit
				}
				continue
			}
			if err := c.flushSSEEvent(false, eol); err != nil {
				return err
			}
			continue
		}

		if len(c.eventBuf)+len(seg)+1 > limit {
			if err := c.enterOverflow(false); err != nil {
				return err
			}
			continue
		}

		c.eventBuf = append(c.eventBuf, seg...)
		c.eventBuf = append(c.eventBuf, eol)
		c.inEvent = true
		c.lineStart = len(c.eventBuf)
		if eol == '\r' {
			c.cr = crBuffer
		}
		pos += idx + 1
	}
	return nil
}

func (c *codeAssistWriter) flushSSEEvent(eof bool, eol byte) error {
	data, hasData, otherFields := parseSSEEvent(c.eventBuf)
	if hasData {
		if trimmed, ok := shouldWrapJSON(data); ok {
			out := make([]byte, 0, len(otherFields)+len(sseWrapPrefix)+len(trimmed)+len(c.traceField)+2)
			out = append(out, otherFields...)
			out = append(out, sseWrapPrefix...)
			if bytes.IndexAny(trimmed, "\r\n") < 0 {
				out = append(out, trimmed...)
			} else {
				// Valid JSON cannot contain raw CR/LF inside strings, so
				// stripping them keeps the wrapped event on one valid SSE data line.
				for _, b := range trimmed {
					if b != '\r' && b != '\n' {
						out = append(out, b)
					}
				}
			}
			out = append(out, c.traceField...)
			out = append(out, '\n', '\n')
			c.resetEventBuf()
			if !eof && eol == '\r' {
				c.cr = crIgnore
			}
			return c.writeDownstream(out)
		}
	}

	var err error
	if eof {
		err = c.writeDownstream(c.eventBuf)
	} else {
		raw := make([]byte, 0, len(c.eventBuf)+1)
		raw = append(raw, c.eventBuf...)
		raw = append(raw, eol)
		err = c.writeDownstream(raw)
		if eol == '\r' {
			c.cr = crEmit
		}
	}
	c.resetEventBuf()
	return err
}

func parseSSEEvent(raw []byte) (data []byte, hasData bool, otherFields []byte) {
	var dataBuf []byte
	i := 0
	for i < len(raw) {
		lineStart := i
		for i < len(raw) && raw[i] != '\n' && raw[i] != '\r' {
			i++
		}
		line := raw[lineStart:i]
		if i < len(raw) {
			if raw[i] == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
		}
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field, val, found := bytes.Cut(line, []byte{':'})
		if found && len(val) > 0 && val[0] == ' ' {
			val = val[1:]
		}
		if bytes.Equal(field, []byte("data")) {
			if !hasData {
				data = val
				hasData = true
			} else {
				if dataBuf == nil {
					dataBuf = make([]byte, 0, len(data)+1+len(val))
					dataBuf = append(dataBuf, data...)
				}
				dataBuf = append(dataBuf, '\n')
				dataBuf = append(dataBuf, val...)
				data = dataBuf
			}
		} else {
			otherFields = append(otherFields, line...)
			otherFields = append(otherFields, '\n')
		}
	}
	return data, hasData, otherFields
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func trimJSONSpace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func shouldWrapJSON(b []byte) ([]byte, bool) {
	trimmed := trimJSONSpace(b)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	if !json.Valid(trimmed) {
		return nil, false
	}
	if isTopLevelErrorWithoutCandidates(trimmed) {
		return nil, false
	}
	return trimmed, true
}

// isTopLevelErrorWithoutCandidates reports whether a valid JSON object has a
// top-level "error" key and no top-level "candidates" key. Scanning top-level
// members directly avoids copying large candidate payloads.
func isTopLevelErrorWithoutCandidates(obj []byte) bool {
	hasError := false
	hasCandidates := false
	i := 1
	n := len(obj)
	for i < n {
		for i < n && isJSONSpace(obj[i]) {
			i++
		}
		if i >= n || obj[i] == '}' {
			break
		}
		if obj[i] != '"' {
			return false
		}
		keyStart := i
		keyEnd, hasEscape := scanJSONString(obj, i)
		if keyEnd < 0 {
			return false
		}
		rawKey := obj[keyStart+1 : keyEnd]
		if !hasEscape {
			if bytes.Equal(rawKey, []byte("error")) {
				hasError = true
			} else if bytes.Equal(rawKey, []byte("candidates")) {
				hasCandidates = true
			}
		} else {
			var decoded string
			if json.Unmarshal(obj[keyStart:keyEnd+1], &decoded) == nil {
				if decoded == "error" {
					hasError = true
				} else if decoded == "candidates" {
					hasCandidates = true
				}
			}
		}
		if hasError && hasCandidates {
			return false
		}
		i = keyEnd + 1
		for i < n && isJSONSpace(obj[i]) {
			i++
		}
		if i >= n || obj[i] != ':' {
			return false
		}
		i++
		for i < n && isJSONSpace(obj[i]) {
			i++
		}
		i = skipJSONValue(obj, i)
		if i < 0 {
			return false
		}
		for i < n && isJSONSpace(obj[i]) {
			i++
		}
		if i < n && obj[i] == ',' {
			i++
			continue
		}
		break
	}
	return hasError && !hasCandidates
}

func scanJSONString(b []byte, start int) (int, bool) {
	hasEscape := false
	for i := start + 1; i < len(b); i++ {
		if b[i] == '\\' {
			hasEscape = true
			i++
			continue
		}
		if b[i] == '"' {
			return i, hasEscape
		}
	}
	return -1, false
}

func skipJSONValue(b []byte, start int) int {
	if start >= len(b) {
		return -1
	}
	switch b[start] {
	case '"':
		end, _ := scanJSONString(b, start)
		if end < 0 {
			return -1
		}
		return end + 1
	case '{', '[':
		depth := 0
		for i := start; i < len(b); i++ {
			switch b[i] {
			case '"':
				end, _ := scanJSONString(b, i)
				if end < 0 {
					return -1
				}
				i = end
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return -1
	default:
		i := start
		for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' && !isJSONSpace(b[i]) {
			i++
		}
		return i
	}
}
