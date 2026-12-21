package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

type stalledAfterReader struct {
	prefix []byte
	sent   bool
}

func (r *stalledAfterReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		if len(r.prefix) == 0 {
			r.sent = true
		}
		return n, nil
	}
	return 0, ErrStreamStalled
}

func TestFrameReadersClassifyStallAndTruncation(t *testing.T) {
	lim := DefaultLimits()

	t.Run("sse_stall_before_first_byte", func(t *testing.T) {
		fr := NewSSEFrameReader(&stalledAfterReader{}, lim)
		_, rerr := fr.Next()
		if rerr == nil || rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled || rerr.Msg != MsgUpstreamStreamStalled {
			t.Fatalf("got %+v, want 504 %s %q", rerr, CodeUpstreamStreamStalled, MsgUpstreamStreamStalled)
		}
	})

	t.Run("sse_stall_mid_line", func(t *testing.T) {
		fr := NewSSEFrameReader(&stalledAfterReader{prefix: []byte("data: partial")}, lim)
		_, rerr := fr.Next()
		if rerr == nil || rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled || rerr.Msg != MsgUpstreamStreamStalled {
			t.Fatalf("got %+v, want 504 %s %q", rerr, CodeUpstreamStreamStalled, MsgUpstreamStreamStalled)
		}
	})

	t.Run("sse_stall_between_frames", func(t *testing.T) {
		fr := NewSSEFrameReader(&stalledAfterReader{prefix: []byte("data: ok\n\n")}, lim)
		if _, rerr := fr.Next(); rerr != nil {
			t.Fatalf("first frame failed: %+v", rerr)
		}
		_, rerr := fr.Next()
		if rerr == nil || rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled || rerr.Msg != MsgUpstreamStreamStalled {
			t.Fatalf("got %+v, want 504 %s %q", rerr, CodeUpstreamStreamStalled, MsgUpstreamStreamStalled)
		}
	})

	t.Run("sse_eof_is_upstream_truncated", func(t *testing.T) {
		fr := NewSSEFrameReader(strings.NewReader("data: ok\n\n"), lim)
		if _, rerr := fr.Next(); rerr != nil {
			t.Fatalf("first frame failed: %+v", rerr)
		}
		_, rerr := fr.Next()
		if rerr == nil || rerr.Status != 502 || rerr.Code != CodeUpstreamTruncated {
			t.Fatalf("got %+v, want 502 %s", rerr, CodeUpstreamTruncated)
		}
	})

	t.Run("json_array_stall_at_each_boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			prefix    string
			wantFirst bool
		}{
			{"before_open", "", false},
			{"after_open", "[", false},
			{"mid_object", `[{"a":`, false},
			{"after_object", `[{"a":1}`, true},
			{"after_comma", `[{"a":1},`, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fr := NewJSONArrayFrameReader(&stalledAfterReader{prefix: []byte(tc.prefix)}, lim)
				if tc.wantFirst {
					if _, rerr := fr.Next(); rerr != nil {
						t.Fatalf("first elem failed: %+v", rerr)
					}
				}
				_, rerr := fr.Next()
				if rerr == nil || rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled || rerr.Msg != MsgUpstreamStreamStalled {
					t.Fatalf("got %+v, want 504 %s %q", rerr, CodeUpstreamStreamStalled, MsgUpstreamStreamStalled)
				}
			})
		}
	})

	t.Run("json_array_eof_is_upstream_truncated", func(t *testing.T) {
		fr := NewJSONArrayFrameReader(strings.NewReader(`[{"a":1}`), lim)
		if _, rerr := fr.Next(); rerr != nil {
			t.Fatalf("first elem failed: %+v", rerr)
		}
		_, rerr := fr.Next()
		if rerr == nil || rerr.Status != 502 || rerr.Code != CodeUpstreamTruncated {
			t.Fatalf("got %+v, want 502 %s", rerr, CodeUpstreamTruncated)
		}
	})
}

func TestEncodersAbortWithStreamStalled(t *testing.T) {
	lim := DefaultLimits()
	stalled := &RouterError{Status: 504, Code: CodeUpstreamStreamStalled, Msg: MsgUpstreamStreamStalled}

	t.Run("anthropic", func(t *testing.T) {
		enc := NewAnthropicEventEncoder("pub-model", lim)
		var buf bytes.Buffer
		if eerr := enc.Encode(&buf, nil, ResponseStart{ID: "r1", Model: "up", Source: DialectChat}); eerr != nil {
			t.Fatal(eerr.Err)
		}
		if eerr := enc.Encode(&buf, nil, BlockOpen{Item: "b0", Kind: BlockText}); eerr != nil {
			t.Fatal(eerr.Err)
		}
		buf.Reset()
		enc.AbortWithError(&buf, nil, stalled)
		out := buf.String()
		if !strings.HasPrefix(out, "event: error\ndata: ") {
			t.Fatalf("unexpected frame: %q", out)
		}
		var env struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		payload := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(out, "event: error\n")), "data: ")
		if err := json.Unmarshal([]byte(payload), &env); err != nil {
			t.Fatalf("invalid json: %v (%q)", err, payload)
		}
		if env.Type != "error" || env.Error.Type != "api_error" || env.Error.Message != MsgUpstreamStreamStalled {
			t.Fatalf("unexpected anthropic stall envelope: %+v", env)
		}
	})

	t.Run("responses", func(t *testing.T) {
		enc := NewResponsesEventEncoder("pub-model", lim)
		var buf bytes.Buffer
		if eerr := enc.Encode(&buf, nil, ResponseStart{ID: "r1", Model: "up", Source: DialectChat}); eerr != nil {
			t.Fatal(eerr.Err)
		}
		if eerr := enc.Encode(&buf, nil, BlockOpen{Item: "b0", Kind: BlockText}); eerr != nil {
			t.Fatal(eerr.Err)
		}
		buf.Reset()
		enc.AbortWithError(&buf, nil, stalled)
		out := buf.String()
		if !strings.HasPrefix(out, "event: response.failed\ndata: ") {
			t.Fatalf("unexpected frame: %q", out)
		}
		var env struct {
			Type     string `json:"type"`
			Response struct {
				Status string `json:"status"`
				Error  struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			} `json:"response"`
		}
		payload := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(out, "event: response.failed\n")), "data: ")
		if err := json.Unmarshal([]byte(payload), &env); err != nil {
			t.Fatalf("invalid json: %v (%q)", err, payload)
		}
		if env.Type != "response.failed" || env.Response.Status != "failed" ||
			env.Response.Error.Code != CodeUpstreamStreamStalled ||
			env.Response.Error.Message != MsgUpstreamStreamStalled {
			t.Fatalf("unexpected responses stall envelope: %+v", env)
		}
	})
}

type usageObservingBuffer struct {
	bytes.Buffer
	observed []ResponseUsage
}

func (b *usageObservingBuffer) ObserveStreamUsage(u ResponseUsage) {
	b.observed = append(b.observed, u)
}

func TestTranslateStreamNotifiesUsageObserver(t *testing.T) {
	lim := DefaultLimits()
	stream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-x","content":[],"usage":{"input_tokens":500,"cache_read_input_tokens":1500,"cache_creation_input_tokens":250,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":77}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")

	var out usageObservingBuffer
	tr := &SSETranslator{PublicModel: "pub", IncludeUsage: false, Limits: lim}
	if rerr := tr.Translate(io.NopCloser(strings.NewReader(stream)), &out, nil); rerr != nil {
		t.Fatalf("Translate failed: %+v", rerr)
	}
	if strings.Contains(out.String(), `"usage"`) {
		t.Fatalf("downstream must omit usage when IncludeUsage=false, got:\n%s", out.String())
	}
	if len(out.observed) != 1 {
		t.Fatalf("observed %d usage events, want 1", len(out.observed))
	}
	u := out.observed[0]
	if u.Prompt == nil || *u.Prompt != 2250 ||
		u.CacheRead == nil || *u.CacheRead != 1500 ||
		u.CacheCreation == nil || *u.CacheCreation != 250 ||
		u.Completion == nil || *u.Completion != 77 {
		t.Fatalf("unexpected observed usage: %+v", u)
	}

	// Truncated stream (missing message_stop) must not notify observer.
	trunc := strings.Split(stream, "event: message_stop")[0]
	var truncOut usageObservingBuffer
	if rerr := tr.Translate(strings.NewReader(trunc), &truncOut, nil); rerr == nil {
		t.Fatal("expected error for truncated stream")
	}
	if len(truncOut.observed) != 0 {
		t.Fatalf("truncated stream must not emit usage, got %+v", truncOut.observed)
	}
}
