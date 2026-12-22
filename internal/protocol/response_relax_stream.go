package protocol

import (
	"bufio"
	"bytes"
	"io"
)

// Stream wraps an upstream stream body so events reach the decoder already
// relaxed. array selects Gemini's JSON-array framing over SSE. Closing the
// returned body closes src; read errors pass through unchanged, after the
// bytes that preceded them.
func (r *ResponseRelaxer) Stream(src io.ReadCloser, array bool) io.ReadCloser {
	s := &relaxedStream{relax: r, src: src, br: bufio.NewReaderSize(src, 32<<10), array: array}
	return s
}

type relaxedStream struct {
	relax *ResponseRelaxer
	src   io.ReadCloser
	br    *bufio.Reader
	array bool

	out     []byte // ready for the reader
	pending []byte // bytes of the event being assembled
	err     error
	raw     bool // assembly bound exceeded: copy the rest untouched

	depth  int
	inStr  bool
	escape bool
}

func (s *relaxedStream) Close() error { return s.src.Close() }

func (s *relaxedStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(s.out) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		switch {
		case s.raw:
			n, err := s.br.Read(p)
			s.err = err
			if n > 0 {
				return n, nil
			}
		case s.array:
			s.readArray()
		default:
			s.readLine()
		}
		if s.err != nil || len(s.pending) > s.relax.lim.MaxFrameBytes {
			// Whatever is unfinished goes on as received; the decoder owns
			// the truncation and size-bound diagnostics.
			s.raw = true
			s.out = append(s.out, s.pending...)
			s.pending = nil
		}
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

// readLine adds one SSE line and flushes the event at its blank line.
func (s *relaxedStream) readLine() {
	chunk, err := s.br.ReadSlice('\n')
	lineStart := len(s.pending) == 0 || s.pending[len(s.pending)-1] == '\n'
	s.pending = append(s.pending, chunk...)
	if err == bufio.ErrBufferFull {
		return
	}
	s.err = err
	if err == nil && lineStart && len(bytes.TrimRight(chunk, "\r\n")) == 0 {
		s.out = s.event(s.pending)
		s.pending = s.pending[:0]
	}
}

// event relaxes one complete SSE event, framing included.
func (s *relaxedStream) event(raw []byte) []byte {
	var name string
	var data, rest []byte
	hasData := false
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		text := bytes.TrimRight(line, "\r\n")
		if value, ok := bytes.CutPrefix(text, []byte("data:")); ok {
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
			hasData = true
			continue
		}
		if value, ok := bytes.CutPrefix(text, []byte("event:")); ok {
			name = string(bytes.TrimPrefix(value, []byte(" ")))
		}
		if len(text) > 0 {
			rest = append(rest, line...)
		}
	}
	if !hasData {
		return append([]byte(nil), raw...)
	}
	relaxed, keep := s.relax.Event(name, data)
	if !keep {
		return nil
	}
	if bytes.Equal(relaxed, data) {
		return append([]byte(nil), raw...)
	}
	out := append(rest, "data: "...)
	out = append(out, relaxed...)
	return append(out, "\n\n"...)
}

// readArray copies array punctuation through and assembles each element
// object, relaxing it at its closing brace.
func (s *relaxedStream) readArray() {
	for {
		b, err := s.br.ReadByte()
		if err != nil {
			s.err = err
			return
		}
		if s.depth == 0 && b != '{' {
			s.out = append(s.out, b)
			if s.br.Buffered() == 0 {
				return
			}
			continue
		}
		s.pending = append(s.pending, b)
		switch {
		case s.escape:
			s.escape = false
		case s.inStr:
			if b == '\\' {
				s.escape = true
			} else if b == '"' {
				s.inStr = false
			}
		case b == '"':
			s.inStr = true
		case b == '{':
			s.depth++
		case b == '}':
			s.depth--
			if s.depth == 0 {
				relaxed, _ := s.relax.Event("", s.pending)
				s.out = append(s.out, relaxed...)
				s.pending = s.pending[:0]
				return
			}
		}
		if len(s.pending) > s.relax.lim.MaxFrameBytes {
			return
		}
	}
}
