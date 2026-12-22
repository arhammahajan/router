package server

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/telemetry"
)

// maxRejectedModelLen bounds the requested model stored for a rejected
// request: it was never resolved to a route, so it is unvalidated client input.
const maxRejectedModelLen = 128

// recordGenerationReject records an acquireGenerationAndReadBody overload.
// Body-read failures and 504s (deadline or client disconnect while queued) are
// not overload and are left to the route journal line. When model is empty it
// is taken from the body, which is only available if the request had queued.
func (s *Server) recordGenerationReject(r *http.Request, ingress, model string, adm admissionResult, start time.Time) {
	if !adm.rejected || adm.err == nil || adm.err.Code != protocol.CodeOverloaded {
		return
	}
	if model == "" && len(adm.body) > 0 {
		var probe struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(adm.body, &probe) == nil {
			model = probe.Model
		}
	}
	s.recordAdmissionReject(r, ingress, "max_generations", model, start)
}

func sanitizeRejectedModel(model string) string {
	model = strings.Map(func(c rune) rune {
		if c < 0x20 || c > 0x7e {
			return -1
		}
		return c
	}, model)
	if len(model) > maxRejectedModelLen {
		model = model[:maxRejectedModelLen]
	}
	return model
}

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
		RequestedModel: sanitizeRejectedModel(model),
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
