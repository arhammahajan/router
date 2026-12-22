package server

import (
	"log"
	"net/http"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
)

// recordAdmissionReject logs one router-local overload rejection and, when
// telemetry is enabled, asynchronously records a metadata-only 503 row with
// empty provider/model/upstream/account attribution.
func (s *Server) recordAdmissionReject(r *http.Request, ingress, limit, model string, start time.Time) {
	if start.IsZero() {
		start = time.Now()
	}
	reqID := telemetry.NewRequestID(start)

	route := ingress
	knownRoute := true
	switch ingress {
	case config.DialectOpenAIChat:
		route = "chat"
	case config.DialectAnthropic:
		route = "anthropic"
	case config.DialectOpenAIResponses:
		route = "responses"
	case config.DialectGemini:
		route = "gemini"
	default:
		knownRoute = false
	}

	errDetail := "Router overloaded"
	knownLimit := true
	switch limit {
	case "max_generations":
		errDetail = "Router overloaded (max_generations)"
	case "max_connections":
		errDetail = "Router overloaded (max_connections)"
	default:
		knownLimit = false
	}

	if knownRoute && knownLimit {
		log.Printf("route=%s overloaded limit=%s request_id=%s", route, limit, reqID)
	} else {
		log.Printf("route=%q overloaded limit=%q request_id=%s", route, limit, reqID)
	}

	if s == nil || s.tel == nil {
		return
	}

	durMS := time.Since(start).Milliseconds()
	if durMS < 0 {
		durMS = 0
	}

	rawKey := firstClientKey(r)
	keyID := config.KeyFingerprint(rawKey)
	keyLabel := config.MaskKeyHint(rawKey)
	if s.cfg != nil && s.cfg.Telemetry != nil {
		if lbl, ok := s.cfg.Telemetry.KeyLabels[keyID]; ok && lbl != "" {
			keyLabel = lbl
		}
	}

	var clientName, endpointPath string
	if r != nil {
		clientName = telemetry.SanitizeClientName(r.Header.Get("User-Agent"))
		if r.URL != nil {
			endpointPath = r.URL.Path
		}
	}

	s.tel.Record(telemetry.RequestRecord{
		ID:             reqID,
		TS:             time.Now().UTC().UnixMilli(),
		Model:          "",
		RequestedModel: model,
		Provider:       "",
		ProviderKind:   "",
		AccountID:      "",
		Ingress:        ingress,
		Upstream:       "",
		Endpoint:       endpointPath,
		Transport:      "http",
		Stream:         false,
		Status:         http.StatusServiceUnavailable,
		ErrorClass:     telemetry.ErrClassOverloaded,
		ErrorDetail:    errDetail,
		APIKeyID:       keyID,
		APIKeyLabel:    keyLabel,
		ClientName:     clientName,
		RoutingMS:      durMS,
		DurationMS:     durMS,
	})
}
