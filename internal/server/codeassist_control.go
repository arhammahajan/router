package server

import "net/http"

// serveCodeAssistControl answers the Code Assist startup calls locally. The
// caller has authenticated the request. It returns false, writing nothing,
// when method is not a startup call. See RTR-8 in docs/features.md.
func (s *Server) serveCodeAssistControl(w http.ResponseWriter, r *http.Request, method string) bool {
	return false
}
