package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/telemetry"
)

func TestCodeAssistWriterNon2xxPassthrough(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
	}{
		{
			name:        "400_error_json",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT"}}`,
		},
		{
			name:        "404_candidates_not_wrapped",
			status:      http.StatusNotFound,
			contentType: "application/json",
			body:        `{"candidates":[{"content":{"parts":[{"text":"never wrap non-2xx"}]}}]}`,
		},
		{
			name:        "429_rate_limit",
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":429,"message":"quota"}}`,
		},
		{
			name:        "500_sse_content_type_passthrough",
			status:      http.StatusInternalServerError,
			contentType: "text/event-stream",
			body:        "data: {\"candidates\":[]}\n\n",
		},
		{
			name:        "302_redirect_plain_body",
			status:      http.StatusFound,
			contentType: "text/plain",
			body:        "redirecting",
		},
		{
			name:        "502_bad_gateway_passthrough",
			status:      http.StatusBadGateway,
			contentType: "application/json",
			body:        `{"error":{"code":502,"message":"upstream failed","status":"UNAVAILABLE"}}`,
		},
		{
			name:        "101_switching_protocols_passthrough",
			status:      http.StatusSwitchingProtocols,
			contentType: "",
			body:        "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			cw := newCodeAssistWriter(rec, "trace-err")

			cw.Header().Set("Content-Type", tc.contentType)
			cw.Header().Set("Content-Length", "999")
			cw.Header().Set("X-Custom", "keep")
			cw.WriteHeader(tc.status)

			if tc.body != "" {
				n, err := cw.Write([]byte(tc.body))
				if err != nil {
					t.Fatalf("Write error = %v", err)
				}
				if n != len(tc.body) {
					t.Fatalf("Write n = %d, want %d", n, len(tc.body))
				}
			}
			if err := cw.Close(); err != nil {
				t.Fatalf("Close error = %v", err)
			}

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if got := rec.Header().Get("Content-Length"); got != "999" {
				t.Fatalf("Content-Length = %q, want %q (must not be removed on non-2xx)", got, "999")
			}
			if got := rec.Header().Get("X-Custom"); got != "keep" {
				t.Fatalf("X-Custom = %q, want keep", got)
			}
			if got := rec.Body.String(); got != tc.body {
				t.Fatalf("body = %q, want %q", got, tc.body)
			}
		})
	}
}

func TestCodeAssistWriterJSONResponses(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		implicit200 bool
		contentType string
		traceID     string
		chunks      []string
		wantStatus  int
		wantBody    string
	}{
		{
			name:        "basic_gemini_response",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "abc123",
			chunks:      []string{`{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]},"traceId":"abc123"}`,
		},
		{
			name:        "preserves_precision_key_order_and_html",
			status:      http.StatusOK,
			contentType: "application/json; charset=utf-8",
			traceID:     "t-1",
			chunks:      []string{`{"z":9007199254740993,"a":1.00000000000000001,"html":"<a>&b</a>"}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{"z":9007199254740993,"a":1.00000000000000001,"html":"<a>&b</a>"},"traceId":"t-1"}`,
		},
		{
			name:        "multi_chunk_pretty_json",
			status:      http.StatusCreated,
			contentType: "application/json",
			traceID:     "t-2",
			chunks:      []string{"  {\n  \"candidates\": ", "[]\n}  \n"},
			wantStatus:  http.StatusCreated,
			wantBody:    "{\"response\":{\n  \"candidates\": []\n},\"traceId\":\"t-2\"}",
		},
		{
			name:        "empty_object_wrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-empty",
			chunks:      []string{`{}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{},"traceId":"t-empty"}`,
		},
		{
			name:        "implicit_200_on_first_write",
			implicit200: true,
			contentType: "application/json",
			traceID:     "t-imp",
			chunks:      []string{`{"candidates":[]}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{"candidates":[]},"traceId":"t-imp"}`,
		},
		{
			name:        "top_level_error_without_candidates_unwrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-err",
			chunks:      []string{`{"error":{"code":400,"message":"bad"}}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"error":{"code":400,"message":"bad"}}`,
		},
		{
			name:        "escaped_error_key_without_candidates_unwrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-esc-err",
			chunks:      []string{`{"\u0065rror":{"code":500}}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"\u0065rror":{"code":500}}`,
		},
		{
			name:        "error_with_candidates_wrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-both",
			chunks:      []string{`{"error":{"code":0},"candidates":[{"index":0}]}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{"error":{"code":0},"candidates":[{"index":0}]},"traceId":"t-both"}`,
		},
		{
			name:        "nested_error_key_wrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-nest",
			chunks:      []string{`{"meta":{"error":"not top-level"},"list":[{"error":1}],"s":"\"error\":1"}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{"meta":{"error":"not top-level"},"list":[{"error":1}],"s":"\"error\":1"},"traceId":"t-nest"}`,
		},
		{
			name:        "json_array_unwrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-arr",
			chunks:      []string{`[{"candidates":[]}]`},
			wantStatus:  http.StatusOK,
			wantBody:    `[{"candidates":[]}]`,
		},
		{
			name:        "json_primitive_unwrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-prim",
			chunks:      []string{`"hello"`},
			wantStatus:  http.StatusOK,
			wantBody:    `"hello"`,
		},
		{
			name:        "invalid_json_unwrapped",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     "t-inv",
			chunks:      []string{`{"candidates":[`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"candidates":[`,
		},
		{
			name:        "write_header_without_body",
			status:      http.StatusNoContent,
			contentType: "application/json",
			traceID:     "t-204",
			chunks:      nil,
			wantStatus:  http.StatusNoContent,
			wantBody:    "",
		},
		{
			name:        "trace_id_escaped_cleanly",
			status:      http.StatusOK,
			contentType: "application/json",
			traceID:     `a"b\c<d>`,
			chunks:      []string{`{"ok":true}`},
			wantStatus:  http.StatusOK,
			wantBody:    `{"response":{"ok":true},"traceId":"a\"b\\c<d>"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &commitSpyWriter{hdr: make(http.Header)}
			cw := newCodeAssistWriter(rec, tc.traceID)

			if tc.contentType != "" {
				cw.Header().Set("Content-Type", tc.contentType)
			}
			cw.Header().Set("Content-Length", "1234")
			if !tc.implicit200 {
				cw.WriteHeader(tc.status)
			}
			for _, ch := range tc.chunks {
				n, err := cw.Write([]byte(ch))
				if err != nil {
					t.Fatalf("Write error = %v", err)
				}
				if n != len(ch) {
					t.Fatalf("Write n = %d, want %d", n, len(ch))
				}
			}

			// Flush before Close must not commit a buffered JSON response.
			cw.Flush()
			if err := http.NewResponseController(cw).Flush(); err != nil {
				t.Fatalf("ResponseController.Flush error = %v", err)
			}
			if rec.wroteHeader || rec.writeCalls > 0 || rec.flushCalls > 0 {
				t.Fatalf("buffered JSON committed before Close: wroteHeader=%v writeCalls=%d flushCalls=%d",
					rec.wroteHeader, rec.writeCalls, rec.flushCalls)
			}

			if err := cw.Close(); err != nil {
				t.Fatalf("Close error = %v", err)
			}
			if !rec.wroteHeader {
				t.Fatalf("Close did not commit status/headers")
			}
			if rec.status != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.status, tc.wantStatus)
			}
			if got := rec.hdr.Get("Content-Length"); got != "" {
				t.Fatalf("Content-Length = %q, want removed on 2xx", got)
			}
			if got := rec.body.String(); got != tc.wantBody {
				t.Fatalf("body:\n got: %q\nwant: %q", got, tc.wantBody)
			}
		})
	}
}

func TestCodeAssistWriterSSETable(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		implicit200 bool
		chunks      []string
		want        string
	}{
		{
			name:        "single_lf_event",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"candidates\":[{\"text\":\"hi\"}]}\n\n"},
			want:        "data: {\"response\":{\"candidates\":[{\"text\":\"hi\"}]},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "single_crlf_event",
			contentType: "text/event-stream; charset=utf-8",
			chunks:      []string{"data: {\"candidates\":[]}\r\n\r\n"},
			want:        "data: {\"response\":{\"candidates\":[]},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "single_cr_event",
			contentType: "TEXT/EVENT-STREAM",
			chunks:      []string{"data: {\"candidates\":[]}\r\r"},
			want:        "data: {\"response\":{\"candidates\":[]},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "implicit_200_sse",
			contentType: "text/event-stream",
			implicit200: true,
			chunks:      []string{"data: {\"ok\":1}\n\n"},
			want:        "data: {\"response\":{\"ok\":1},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "multiple_events_in_one_write",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"n\":1}\n\ndata: {\"n\":2}\n\n"},
			want:        "data: {\"response\":{\"n\":1},\"traceId\":\"tr1\"}\n\ndata: {\"response\":{\"n\":2},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "preserves_precision_and_key_order",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"z\":9007199254740993,\"a\":0.10000000000000000555}\n\n"},
			want:        "data: {\"response\":{\"z\":9007199254740993,\"a\":0.10000000000000000555},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "multiline_data_joined_into_single_valid_event",
			contentType: "text/event-stream",
			chunks: []string{
				"data: {\n" +
					"data:\n" +
					"data:   \"z\": 1.00000000000000001,\n" +
					"data:   \"a\": \"line1\\nline2\"\n" +
					"data: }\n\n",
			},
			want: "data: {\"response\":{  \"z\": 1.00000000000000001,  \"a\": \"line1\\nline2\"}\x00", // validated specially below
		},
		{
			name:        "data_without_space_after_colon",
			contentType: "text/event-stream",
			chunks:      []string{"data:{\"a\":1}\n\n"},
			want:        "data: {\"response\":{\"a\":1},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "error_event_unwrapped",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"error\":{\"code\":500,\"message\":\"fail\"}}\n\n"},
			want:        "data: {\"error\":{\"code\":500,\"message\":\"fail\"}}\n\n",
		},
		{
			name:        "error_with_candidates_wrapped",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"error\":{\"code\":0},\"candidates\":[]}\n\n"},
			want:        "data: {\"response\":{\"error\":{\"code\":0},\"candidates\":[]},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "comments_and_non_json_done",
			contentType: "text/event-stream",
			chunks: []string{
				": keepalive\n\n" +
					"data: {\"a\":1}\n\n" +
					": mid\n\n" +
					"data: [DONE]\n\n",
			},
			want: ": keepalive\n\n" +
				"data: {\"response\":{\"a\":1},\"traceId\":\"tr1\"}\n\n" +
				": mid\n\n" +
				"data: [DONE]\n\n",
		},
		{
			name:        "preserves_event_and_id_on_wrapped_and_unwrapped",
			contentType: "text/event-stream",
			chunks: []string{
				"event: message\nid: 1\ndata: {\"a\":1}\n\n" +
					"event: done\nid: 2\ndata: [DONE]\n\n" +
					"id: 3\nretry: 5000\n\n",
			},
			want: "event: message\nid: 1\ndata: {\"response\":{\"a\":1},\"traceId\":\"tr1\"}\n\n" +
				"event: done\nid: 2\ndata: [DONE]\n\n" +
				"id: 3\nretry: 5000\n\n",
		},
		{
			name:        "unterminated_trailing_complete_json_wrapped_on_close",
			contentType: "text/event-stream",
			chunks:      []string{"event: final\ndata: {\"candidates\":[]}"},
			want:        "event: final\ndata: {\"response\":{\"candidates\":[]},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "unterminated_trailing_single_lf_complete_json_wrapped_on_close",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"candidates\":[]}\n"},
			want:        "data: {\"response\":{\"candidates\":[]},\"traceId\":\"tr1\"}\n\n",
		},
		{
			name:        "unterminated_trailing_truncated_json_raw_on_close",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"candidates\":["},
			want:        "data: {\"candidates\":[",
		},
		{
			name:        "unterminated_trailing_error_raw_on_close",
			contentType: "text/event-stream",
			chunks:      []string{"data: {\"error\":{\"code\":503}}"},
			want:        "data: {\"error\":{\"code\":503}}",
		},
		{
			name:        "write_header_without_body",
			contentType: "text/event-stream",
			chunks:      nil,
			want:        "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			cw := newCodeAssistWriter(rec, "tr1")
			cw.Header().Set("Content-Type", tc.contentType)
			cw.Header().Set("Content-Length", "555")
			if !tc.implicit200 {
				cw.WriteHeader(http.StatusOK)
			}
			for _, ch := range tc.chunks {
				n, err := cw.Write([]byte(ch))
				if err != nil {
					t.Fatalf("Write error = %v", err)
				}
				if n != len(ch) {
					t.Fatalf("Write n = %d, want %d", n, len(ch))
				}
			}
			if err := cw.Close(); err != nil {
				t.Fatalf("Close error = %v", err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Content-Length"); got != "" {
				t.Fatalf("Content-Length = %q, want removed on 2xx SSE", got)
			}
			got := rec.Body.String()
			if tc.name == "multiline_data_joined_into_single_valid_event" {
				// Must be one valid SSE event ending with "\n\n" and containing no
				// embedded blank line, with valid JSON preserving precision and order.
				if !strings.HasSuffix(got, "\n\n") || strings.Count(got, "\n\n") != 1 {
					t.Fatalf("multiline output is not a single SSE event: %q", got)
				}
				if !strings.HasPrefix(got, "data: ") {
					t.Fatalf("multiline output missing data prefix: %q", got)
				}
				payload := strings.TrimSuffix(strings.TrimPrefix(got, "data: "), "\n\n")
				if strings.ContainsAny(payload, "\r\n") {
					t.Fatalf("wrapped SSE data line contains bare newline: %q", got)
				}
				if !json.Valid([]byte(payload)) {
					t.Fatalf("wrapped payload is not valid JSON: %q", payload)
				}
				if !strings.Contains(payload, `"z": 1.00000000000000001`) ||
					strings.Index(payload, `"z"`) > strings.Index(payload, `"a"`) {
					t.Fatalf("precision or key order lost: %q", payload)
				}
				if !strings.Contains(payload, `"line1\nline2"`) {
					t.Fatalf("escaped newline inside JSON string altered: %q", payload)
				}
				if !strings.Contains(payload, `"traceId":"tr1"`) {
					t.Fatalf("traceId missing: %q", payload)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("body:\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestCodeAssistWriterSSEImmediateDeliveryAndComments(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := newCodeAssistWriter(rec, "trace-imm")
	cw.Header().Set("Content-Type", "text/event-stream")
	cw.WriteHeader(http.StatusOK)

	// Comment before any event passes through immediately.
	if _, err := cw.Write([]byte(": keepalive\n\n")); err != nil {
		t.Fatalf("Write comment error = %v", err)
	}
	if got := rec.Body.String(); got != ": keepalive\n\n" {
		t.Fatalf("leading comment not forwarded immediately: %q", got)
	}

	// Partial event must not be emitted yet.
	if _, err := cw.Write([]byte("data: {\"candidates\":[{\"text\":\"hel")); err != nil {
		t.Fatalf("Write partial error = %v", err)
	}
	if got := rec.Body.String(); got != ": keepalive\n\n" {
		t.Fatalf("partial event emitted early: %q", got)
	}

	// Completing the event forwards it in the same Write call.
	if _, err := cw.Write([]byte("lo\"}]}\n\n")); err != nil {
		t.Fatalf("Write complete error = %v", err)
	}
	wantAfterEv1 := ": keepalive\n\ndata: {\"response\":{\"candidates\":[{\"text\":\"hello\"}]},\"traceId\":\"trace-imm\"}\n\n"
	if got := rec.Body.String(); got != wantAfterEv1 {
		t.Fatalf("event 1 not forwarded in completing Write:\n got: %q\nwant: %q", got, wantAfterEv1)
	}

	// Comment between events passes through immediately without waiting for event 2.
	if _, err := cw.Write([]byte(": between\n\n")); err != nil {
		t.Fatalf("Write between comment error = %v", err)
	}
	if got := rec.Body.String(); got != wantAfterEv1+": between\n\n" {
		t.Fatalf("between-event comment held back: %q", got)
	}

	if err := cw.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}
}

func TestCodeAssistWriterSSEChunkSplitInvariance(t *testing.T) {
	streams := []struct {
		name string
		data string
	}{
		{
			name: "terminated_mixed_endings_utf8_comments_errors",
			data: ": start\n\n" +
				"data: {\"z\":9007199254740993,\"text\":\"héllo 🚀 世界\"}\n\n" +
				": keepalive\r\n\r\n" +
				"event: msg\r\nid: 42\r\ndata: {\"candidates\":[{\"i\":1}]}\r\n\r\n" +
				"data: {\r\ndata: \"multi\": true\r\ndata: }\r\n\r\n" +
				"data: {\"error\":{\"code\":429,\"msg\":\"slow\"}}\r\n\r\n" +
				"data: {\"crOnly\":true}\r\r" +
				"event: end\ndata: [DONE]\n\n",
		},
		{
			name: "unterminated_trailing_complete_json",
			data: "data: {\"a\":1}\r\n\r\n: ping\r\n\r\ndata: {\"b\":\"日本語\"}",
		},
		{
			name: "unterminated_trailing_partial_json",
			data: "data: {\"a\":1}\n\ndata: {\"partial\":",
		},
	}

	run := func(chunks [][]byte) string {
		rec := httptest.NewRecorder()
		cw := newCodeAssistWriter(rec, "split-trace")
		cw.Header().Set("Content-Type", "text/event-stream")
		cw.WriteHeader(http.StatusOK)
		for _, ch := range chunks {
			n, err := cw.Write(ch)
			if err != nil {
				t.Fatalf("Write error = %v", err)
			}
			if n != len(ch) {
				t.Fatalf("Write n = %d, want %d", n, len(ch))
			}
		}
		if err := cw.Close(); err != nil {
			t.Fatalf("Close error = %v", err)
		}
		return rec.Body.String()
	}

	for _, s := range streams {
		t.Run(s.name, func(t *testing.T) {
			raw := []byte(s.data)
			want := run([][]byte{raw})

			// Split at every possible single byte offset.
			for i := 1; i < len(raw); i++ {
				got := run([][]byte{raw[:i], raw[i:]})
				if got != want {
					t.Fatalf("split at offset %d produced different output:\n got: %q\nwant: %q", i, got, want)
				}
			}

			// One byte at a time.
			oneByte := make([][]byte, len(raw))
			for i := range raw {
				oneByte[i] = raw[i : i+1]
			}
			if got := run(oneByte); got != want {
				t.Fatalf("one-byte-at-a-time produced different output:\n got: %q\nwant: %q", got, want)
			}

			// Three bytes at a time (splits CRLFs and multi-byte UTF-8 runes).
			var threeByte [][]byte
			for i := 0; i < len(raw); i += 3 {
				end := i + 3
				if end > len(raw) {
					end = len(raw)
				}
				threeByte = append(threeByte, raw[i:end])
			}
			if got := run(threeByte); got != want {
				t.Fatalf("three-byte chunks produced different output:\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestCodeAssistWriterCloseIdempotentAndNoop(t *testing.T) {
	t.Run("noop_when_nothing_written", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "t1")
		if err := cw.Close(); err != nil {
			t.Fatalf("Close error = %v", err)
		}
		if err := cw.Close(); err != nil {
			t.Fatalf("second Close error = %v", err)
		}
		if spy.wroteHeader || spy.writeCalls > 0 {
			t.Fatalf("Close touched downstream when nothing was written: wroteHeader=%v writeCalls=%d",
				spy.wroteHeader, spy.writeCalls)
		}
	})

	t.Run("json_close_idempotent", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "t1")
		cw.Header().Set("Content-Type", "application/json")
		_, _ = cw.Write([]byte(`{"ok":true}`))
		if err := cw.Close(); err != nil {
			t.Fatalf("first Close error = %v", err)
		}
		if err := cw.Close(); err != nil {
			t.Fatalf("second Close error = %v", err)
		}
		if spy.writeCalls != 1 {
			t.Fatalf("writeCalls = %d, want 1", spy.writeCalls)
		}
		want := `{"response":{"ok":true},"traceId":"t1"}`
		if spy.body.String() != want {
			t.Fatalf("body = %q, want %q", spy.body.String(), want)
		}
	})

	t.Run("sse_close_idempotent", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "t1")
		cw.Header().Set("Content-Type", "text/event-stream")
		_, _ = cw.Write([]byte(`data: {"ok":true}`))
		if err := cw.Close(); err != nil {
			t.Fatalf("first Close error = %v", err)
		}
		if err := cw.Close(); err != nil {
			t.Fatalf("second Close error = %v", err)
		}
		if spy.writeCalls != 1 {
			t.Fatalf("writeCalls = %d, want 1", spy.writeCalls)
		}
	})
}

func TestCodeAssistWriter1xxInformationalStatus(t *testing.T) {
	t.Run("1xx_before_json_200", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "t-1xx")
		cw.Header().Set("Link", "</a.css>; rel=preload")
		cw.WriteHeader(http.StatusEarlyHints)

		if len(spy.statuses) != 1 || spy.statuses[0] != http.StatusEarlyHints {
			t.Fatalf("1xx statuses = %v, want [103]", spy.statuses)
		}

		cw.Header().Set("Content-Type", "application/json")
		cw.WriteHeader(http.StatusOK)
		cw.WriteHeader(http.StatusInternalServerError) // duplicate must be ignored
		_, _ = cw.Write([]byte(`{"ok":1}`))

		// Final 200 still buffered until Close.
		if len(spy.statuses) != 1 {
			t.Fatalf("JSON 200 committed before Close: statuses=%v", spy.statuses)
		}
		if err := cw.Close(); err != nil {
			t.Fatalf("Close error = %v", err)
		}
		if len(spy.statuses) != 2 || spy.statuses[1] != http.StatusOK {
			t.Fatalf("statuses = %v, want [103 200]", spy.statuses)
		}
		if got := spy.body.String(); got != `{"response":{"ok":1},"traceId":"t-1xx"}` {
			t.Fatalf("body = %q", got)
		}
	})

	t.Run("1xx_without_final_status_noop_on_close", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "t-1xx-only")
		cw.WriteHeader(http.StatusEarlyHints)
		if err := cw.Close(); err != nil {
			t.Fatalf("Close error = %v", err)
		}
		if len(spy.statuses) != 1 || spy.statuses[0] != http.StatusEarlyHints {
			t.Fatalf("statuses = %v, want [103]", spy.statuses)
		}
	})

	t.Run("101_commits_and_ignores_later_write_header", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "t-101")
		cw.WriteHeader(http.StatusSwitchingProtocols)
		cw.WriteHeader(http.StatusOK)
		if err := cw.Close(); err != nil {
			t.Fatalf("Close error = %v", err)
		}
		if len(spy.statuses) != 1 || spy.statuses[0] != http.StatusSwitchingProtocols {
			t.Fatalf("statuses = %v, want [101]", spy.statuses)
		}
	})
}

func TestCodeAssistWriterDownstreamErrorsSticky(t *testing.T) {
	sentinel := errors.New("broken pipe")

	t.Run("sse_write_error_remembered", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header), writeErr: sentinel}
		cw := newCodeAssistWriter(spy, "t-err")
		cw.Header().Set("Content-Type", "text/event-stream")
		cw.WriteHeader(http.StatusOK)

		_, err := cw.Write([]byte("data: {\"a\":1}\n\n"))
		if !errors.Is(err, sentinel) {
			t.Fatalf("Write error = %v, want %v", err, sentinel)
		}
		callsAfterFirst := spy.writeCalls
		if _, err := cw.Write([]byte("data: {\"b\":2}\n\n")); !errors.Is(err, sentinel) {
			t.Fatalf("second Write error = %v, want %v", err, sentinel)
		}
		if spy.writeCalls != callsAfterFirst {
			t.Fatalf("downstream Write called after error: %d vs %d", spy.writeCalls, callsAfterFirst)
		}
		if err := http.NewResponseController(cw).Flush(); !errors.Is(err, sentinel) {
			t.Fatalf("Flush error = %v, want %v", err, sentinel)
		}
		if err := cw.Close(); !errors.Is(err, sentinel) {
			t.Fatalf("Close error = %v, want %v", err, sentinel)
		}
	})

	t.Run("sse_flush_error_remembered", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header), flushErr: sentinel}
		cw := newCodeAssistWriter(spy, "t-ferr")
		cw.Header().Set("Content-Type", "text/event-stream")
		cw.WriteHeader(http.StatusOK)

		if err := http.NewResponseController(cw).Flush(); !errors.Is(err, sentinel) {
			t.Fatalf("Flush error = %v, want %v", err, sentinel)
		}
		if _, err := cw.Write([]byte("data: {\"a\":1}\n\n")); !errors.Is(err, sentinel) {
			t.Fatalf("Write after flush error = %v, want %v", err, sentinel)
		}
	})

	t.Run("json_close_error_remembered_on_second_close", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header), writeErr: sentinel}
		cw := newCodeAssistWriter(spy, "t-jerr")
		cw.Header().Set("Content-Type", "application/json")
		cw.WriteHeader(http.StatusOK)
		if n, err := cw.Write([]byte(`{"a":1}`)); err != nil || n != 7 {
			t.Fatalf("Write = (%d, %v), want (7, nil)", n, err)
		}
		if err := cw.Close(); !errors.Is(err, sentinel) {
			t.Fatalf("first Close error = %v, want %v", err, sentinel)
		}
		if err := cw.Close(); !errors.Is(err, sentinel) {
			t.Fatalf("second Close error = %v, want %v", err, sentinel)
		}
		if spy.writeCalls != 1 {
			t.Fatalf("writeCalls = %d, want 1", spy.writeCalls)
		}
	})
}

func TestCodeAssistWriterResponseControllerAndNoteAttemptRouterError(t *testing.T) {
	spy := &commitSpyWriter{hdr: make(http.Header)}
	cw := newCodeAssistWriter(spy, "t-rc")
	rc := http.NewResponseController(cw)

	readDL := time.Now().Add(2 * time.Second).Truncate(time.Millisecond)
	if err := rc.SetReadDeadline(readDL); err != nil {
		t.Fatalf("SetReadDeadline error = %v", err)
	}
	if !spy.readDeadline.Equal(readDL) {
		t.Fatalf("readDeadline = %v, want %v", spy.readDeadline, readDL)
	}

	writeDL := time.Now().Add(3 * time.Second).Truncate(time.Millisecond)
	if err := rc.SetWriteDeadline(writeDL); err != nil {
		t.Fatalf("SetWriteDeadline error = %v", err)
	}
	if !spy.writeDeadline.Equal(writeDL) {
		t.Fatalf("writeDeadline = %v, want %v", spy.writeDeadline, writeDL)
	}

	// Flush before WriteHeader must not flush downstream.
	if err := rc.Flush(); err != nil {
		t.Fatalf("Flush before commit error = %v", err)
	}
	if spy.flushCalls != 0 {
		t.Fatalf("flushCalls = %d before commit, want 0", spy.flushCalls)
	}

	// SSE Flush must route through FlushError to downstream.
	cw.Header().Set("Content-Type", "text/event-stream")
	cw.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		t.Fatalf("SSE Flush error = %v", err)
	}
	if spy.flushCalls != 1 {
		t.Fatalf("flushCalls = %d, want 1", spy.flushCalls)
	}

	// noteAttemptRouterError must work both with typical handleGemini stacking
	// (attemptResponseWriter / responseCapture above codeAssistWriter) and when
	// walking through codeAssistWriter.Unwrap().
	probe1 := &telemetry.RequestProbe{}
	aw := newAttemptResponseWriter(cw, nil)
	aw.probe = probe1
	vl := newVisionLossResponseWriter(aw)
	noteAttemptRouterError(vl, "strict_loss")
	if aw.lastRouterErrCode != "strict_loss" || probe1.RouterErrorCode() != "strict_loss" {
		t.Fatalf("noteAttemptRouterError above cw failed: code=%q probe=%q",
			aw.lastRouterErrCode, probe1.RouterErrorCode())
	}

	probe2 := &telemetry.RequestProbe{}
	capW := &responseCapture{ResponseWriter: spy, probe: probe2}
	cwWrapped := newCodeAssistWriter(capW, "t-unwrap")
	noteAttemptRouterError(cwWrapped, "upstream_bad")
	if probe2.RouterErrorCode() != "upstream_bad" {
		t.Fatalf("noteAttemptRouterError through cw.Unwrap() failed: probe=%q", probe2.RouterErrorCode())
	}
}

func TestCodeAssistWriterSSEEventSizeBound(t *testing.T) {
	t.Run("oversized_event_streams_raw_and_next_event_wraps", func(t *testing.T) {
		for _, eol := range []string{"\n", "\r\n", "\r"} {
			t.Run("eol_"+strings.ReplaceAll(strings.ReplaceAll(eol, "\r", "CR"), "\n", "LF"), func(t *testing.T) {
				big := `data: {"candidates":[{"text":"` + strings.Repeat("x", 80) + `"}]}` + eol + eol
				small := `data: {"ok":1}` + eol + eol

				rec := httptest.NewRecorder()
				cw := newCodeAssistWriter(rec, "t-bound")
				cw.maxEventBytes = 40
				cw.Header().Set("Content-Type", "text/event-stream")
				cw.WriteHeader(http.StatusOK)

				// Feed big event in small chunks; verify bytes stream downstream
				// BEFORE the terminating blank line arrives.
				bigNoTerm := big[:len(big)-len(eol)]
				for i := 0; i < len(bigNoTerm); i += 7 {
					end := i + 7
					if end > len(bigNoTerm) {
						end = len(bigNoTerm)
					}
					if _, err := cw.Write([]byte(bigNoTerm[i:end])); err != nil {
						t.Fatalf("Write error = %v", err)
					}
				}
				if rec.Body.Len() == 0 {
					t.Fatalf("oversized event was not streamed raw before termination")
				}

				// Now send the terminating blank line and the following small event.
				if _, err := cw.Write([]byte(big[len(bigNoTerm):] + small)); err != nil {
					t.Fatalf("Write tail error = %v", err)
				}
				if err := cw.Close(); err != nil {
					t.Fatalf("Close error = %v", err)
				}

				want := big + "data: {\"response\":{\"ok\":1},\"traceId\":\"t-bound\"}\n\n"
				if got := rec.Body.String(); got != want {
					t.Fatalf("output mismatch:\n got: %q\nwant: %q", got, want)
				}
			})
		}
	})

	t.Run("crlf_overflow_at_exact_boundary", func(t *testing.T) {
		// Line 1 is 14 bytes including '\r'; the '\n' of CRLF pushes it past 14.
		raw := []byte("data: {\"a\":1}\r\n\r\ndata: {\"b\":2}\r\n\r\n")
		run := func(chunks [][]byte) string {
			rec := httptest.NewRecorder()
			cw := newCodeAssistWriter(rec, "t-crlf-bound")
			cw.maxEventBytes = 14
			cw.Header().Set("Content-Type", "text/event-stream")
			cw.WriteHeader(http.StatusOK)
			for _, ch := range chunks {
				if _, err := cw.Write(ch); err != nil {
					t.Fatalf("Write error = %v", err)
				}
			}
			if err := cw.Close(); err != nil {
				t.Fatalf("Close error = %v", err)
			}
			return rec.Body.String()
		}
		want := run([][]byte{raw})
		// First event overflows (15 > 14), streams raw; second event (15 > 14) also streams raw.
		// Verify split at every offset matches one-shot output.
		for i := 1; i < len(raw); i++ {
			if got := run([][]byte{raw[:i], raw[i:]}); got != want {
				t.Fatalf("split at %d:\n got: %q\nwant: %q", i, got, want)
			}
		}
	})

	t.Run("linear_many_small_writes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		cw := newCodeAssistWriter(rec, "t-lin")
		cw.Header().Set("Content-Type", "text/event-stream")
		cw.WriteHeader(http.StatusOK)

		if _, err := cw.Write([]byte(`data: {"s":"`)); err != nil {
			t.Fatal(err)
		}
		chunk := []byte(strings.Repeat("a", 16))
		for i := 0; i < 4000; i++ {
			if _, err := cw.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := cw.Write([]byte("\"}\n\n")); err != nil {
			t.Fatal(err)
		}
		if err := cw.Close(); err != nil {
			t.Fatal(err)
		}
		got := rec.Body.String()
		if !strings.HasPrefix(got, `data: {"response":{"s":"`) || !strings.HasSuffix(got, `"},"traceId":"t-lin"}`+"\n\n") {
			t.Fatalf("unexpected wrapped output len=%d", len(got))
		}
	})
}

func TestCodeAssistWriterHTTPServerStreamingFlushRoundTrip(t *testing.T) {
	ev1Received := make(chan struct{})
	commentReceived := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := newCodeAssistWriter(w, "trace-http")
		defer cw.Close()
		rc := http.NewResponseController(cw)

		cw.Header().Set("Content-Type", "text/event-stream")
		cw.WriteHeader(http.StatusOK)

		_, _ = cw.Write([]byte("data: {\"candidates\":[{\"text\":\"first\"}]}\n\n"))
		_ = rc.Flush()

		// Block until client proves it received event 1 before event 2 is written.
		select {
		case <-ev1Received:
		case <-time.After(3 * time.Second):
			return
		}

		_, _ = cw.Write([]byte(": keepalive\n\n"))
		_ = rc.Flush()

		select {
		case <-commentReceived:
		case <-time.After(3 * time.Second):
			return
		}

		_, _ = cw.Write([]byte("data: {\"candidates\":[{\"text\":\"second\"}]}\n\n"))
		_ = rc.Flush()
	}))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("GET error = %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	br := bufio.NewReader(resp.Body)
	readEvent := func() string {
		t.Helper()
		var b strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("ReadString error = %v (so far %q)", err, b.String())
			}
			b.WriteString(line)
			if line == "\n" {
				return b.String()
			}
		}
	}

	got1 := readEvent()
	want1 := "data: {\"response\":{\"candidates\":[{\"text\":\"first\"}]},\"traceId\":\"trace-http\"}\n\n"
	if got1 != want1 {
		t.Fatalf("event 1 = %q, want %q", got1, want1)
	}
	close(ev1Received)

	gotComment := readEvent()
	if gotComment != ": keepalive\n\n" {
		t.Fatalf("comment = %q, want %q", gotComment, ": keepalive\n\n")
	}
	close(commentReceived)

	got2 := readEvent()
	want2 := "data: {\"response\":{\"candidates\":[{\"text\":\"second\"}]},\"traceId\":\"trace-http\"}\n\n"
	if got2 != want2 {
		t.Fatalf("event 2 = %q, want %q", got2, want2)
	}
}

func TestCodeAssistWriterStackedUnderSSEKeepaliveWriter(t *testing.T) {
	t.Run("sse_stream_with_keepalives_and_mid_event_pause", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cw := newCodeAssistWriter(w, "trace-ka")
			defer cw.Close()
			ka := newSSEKeepaliveWriter(cw, 15*time.Millisecond, time.Second)
			defer ka.Close()

			ka.Header().Set("Content-Type", "text/event-stream")
			ka.WriteHeader(http.StatusOK)

			// Write event 1 and pause so keepalives fire between events.
			_, _ = ka.Write([]byte("data: {\"candidates\":[{\"text\":\"one\"}]}\n\n"))
			ka.Flush()
			time.Sleep(65 * time.Millisecond)

			// Write partial event 2 and pause; keepalive must not corrupt mid-event.
			_, _ = ka.Write([]byte("data: {\"candidates\":[{\"text\":\"t"))
			time.Sleep(45 * time.Millisecond)
			_, _ = ka.Write([]byte("wo\"}]}\n\n"))
			ka.Flush()
		}))
		defer srv.Close()

		resp, err := srv.Client().Get(srv.URL)
		if err != nil {
			t.Fatalf("GET error = %v", err)
		}
		defer resp.Body.Close()

		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll error = %v", err)
		}
		body := string(raw)

		wantEv1 := "data: {\"response\":{\"candidates\":[{\"text\":\"one\"}]},\"traceId\":\"trace-ka\"}\n\n"
		wantEv2 := "data: {\"response\":{\"candidates\":[{\"text\":\"two\"}]},\"traceId\":\"trace-ka\"}\n\n"
		if !strings.HasPrefix(body, wantEv1) {
			t.Fatalf("body does not start with wrapped event 1:\n%q", body)
		}
		if !strings.HasSuffix(body, wantEv2) {
			t.Fatalf("body does not end with wrapped event 2:\n%q", body)
		}
		middle := strings.TrimSuffix(strings.TrimPrefix(body, wantEv1), wantEv2)
		if middle == "" || strings.ReplaceAll(middle, ": keepalive\n\n", "") != "" {
			t.Fatalf("expected only keepalive comments between events, got %q", middle)
		}
	})

	t.Run("json_response_under_keepalive_never_commits_early", func(t *testing.T) {
		spy := &commitSpyWriter{hdr: make(http.Header)}
		cw := newCodeAssistWriter(spy, "trace-ka-json")
		ka := newSSEKeepaliveWriter(cw, 10*time.Millisecond, time.Second)

		ka.Header().Set("Content-Type", "application/json")
		ka.WriteHeader(http.StatusOK)
		_, _ = ka.Write([]byte(`{"candidates":[]}`))
		ka.Flush()
		time.Sleep(35 * time.Millisecond)

		if spy.wroteHeader || spy.writeCalls > 0 || spy.flushCalls > 0 {
			t.Fatalf("JSON under keepalive committed early: wroteHeader=%v writeCalls=%d flushCalls=%d",
				spy.wroteHeader, spy.writeCalls, spy.flushCalls)
		}

		ka.Close()
		if err := cw.Close(); err != nil {
			t.Fatalf("Close error = %v", err)
		}
		want := `{"response":{"candidates":[]},"traceId":"trace-ka-json"}`
		if got := spy.body.String(); got != want {
			t.Fatalf("body = %q, want %q", got, want)
		}
	})
}

type commitSpyWriter struct {
	hdr           http.Header
	statuses      []int
	status        int
	wroteHeader   bool
	body          bytes.Buffer
	writeCalls    int
	flushCalls    int
	writeErr      error
	flushErr      error
	readDeadline  time.Time
	writeDeadline time.Time
}

func (s *commitSpyWriter) Header() http.Header { return s.hdr }

func (s *commitSpyWriter) WriteHeader(code int) {
	s.statuses = append(s.statuses, code)
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		return
	}
	if s.wroteHeader {
		return
	}
	s.wroteHeader = true
	s.status = code
}

func (s *commitSpyWriter) Write(p []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	s.writeCalls++
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return s.body.Write(p)
}

func (s *commitSpyWriter) FlushError() error {
	s.flushCalls++
	return s.flushErr
}

func (s *commitSpyWriter) SetReadDeadline(t time.Time) error {
	s.readDeadline = t
	return nil
}

func (s *commitSpyWriter) SetWriteDeadline(t time.Time) error {
	s.writeDeadline = t
	return nil
}
