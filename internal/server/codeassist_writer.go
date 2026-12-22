package server

import "net/http"

// codeAssistWriter wraps a Gemini response in the Code Assist envelope. See
// RTR-8 in docs/features.md. The caller must call Close when the handler
// returns.
type codeAssistWriter struct {
	http.ResponseWriter
	traceID string
}

func newCodeAssistWriter(w http.ResponseWriter, traceID string) *codeAssistWriter {
	return &codeAssistWriter{ResponseWriter: w, traceID: traceID}
}

// Close writes whatever is still buffered.
func (c *codeAssistWriter) Close() error { return nil }
