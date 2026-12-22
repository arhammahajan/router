package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime"
	"sync"
	"time"
	"weak"

	"github.com/arhammahajan/router/internal/capability"
)

const (
	// codeAssistMaxEntries bounds the catalog to the highest
	// MODEL_PLACEHOLDER_M<n> range verified with the Antigravity client.
	codeAssistMaxEntries = 1500
	// codeAssistControlDrainBytes caps how much of an ignored startup body is
	// drained so keep-alive connections stay reusable without unbounded reads.
	codeAssistControlDrainBytes = 64 << 10
)

type codeAssistTier struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	Description            string `json:"description"`
	IsDefault              bool   `json:"isDefault"`
	HasAcceptedTos         bool   `json:"hasAcceptedTos"`
	HasOnboardedPreviously bool   `json:"hasOnboardedPreviously"`
}

type loadCodeAssistResponse struct {
	CurrentTier             codeAssistTier   `json:"currentTier"`
	AllowedTiers            []codeAssistTier `json:"allowedTiers"`
	CloudAICompanionProject string           `json:"cloudaicompanionProject"`
}

type onboardUserProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type onboardUserOperationResult struct {
	CloudAICompanionProject onboardUserProject `json:"cloudaicompanionProject"`
}

type onboardUserResponse struct {
	Name     string                     `json:"name"`
	Done     bool                       `json:"done"`
	Response onboardUserOperationResult `json:"response"`
}

type codeAssistQuotaInfo struct {
	RemainingFraction int `json:"remainingFraction"`
}

type codeAssistModel struct {
	DisplayName      string              `json:"displayName"`
	Model            string              `json:"model"`
	SupportsImages   bool                `json:"supportsImages,omitempty"`
	SupportsThinking bool                `json:"supportsThinking,omitempty"`
	Recommended      bool                `json:"recommended"`
	MaxTokens        int64               `json:"maxTokens,omitempty"`
	MaxOutputTokens  int64               `json:"maxOutputTokens,omitempty"`
	QuotaInfo        codeAssistQuotaInfo `json:"quotaInfo"`
}

type codeAssistModelSortGroup struct {
	ModelIDs []string `json:"modelIds"`
}

type codeAssistModelSort struct {
	DisplayName string                     `json:"displayName"`
	Groups      []codeAssistModelSortGroup `json:"groups"`
}

type fetchAvailableModelsResponse struct {
	Models                map[string]codeAssistModel `json:"models"`
	DefaultAgentModelID   string                     `json:"defaultAgentModelId,omitempty"`
	AgentModelSorts       []codeAssistModelSort      `json:"agentModelSorts"`
	CommandModelIDs       []string                   `json:"commandModelIds"`
	TabModelIDs           []string                   `json:"tabModelIds"`
	MqueryModelIDs        []string                   `json:"mqueryModelIds"`
	WebSearchModelIDs     []string                   `json:"webSearchModelIds"`
	CommitMessageModelIDs []string                   `json:"commitMessageModelIds"`
}

type codeAssistEffort struct {
	level string
	label string
}

var codeAssistEfforts = []codeAssistEffort{
	{level: "minimal", label: "Minimal"},
	{level: "low", label: "Low"},
	{level: "medium", label: "Medium"},
	{level: "high", label: "High"},
}

var codeAssistStandardTier = codeAssistTier{
	ID:                     "standard-tier",
	Name:                   "Router",
	Description:            "Local router",
	IsDefault:              true,
	HasAcceptedTos:         true,
	HasOnboardedPreviously: true,
}

var (
	codeAssistLoadResponse = mustMarshalJSON(loadCodeAssistResponse{
		CurrentTier:             codeAssistStandardTier,
		AllowedTiers:            []codeAssistTier{codeAssistStandardTier},
		CloudAICompanionProject: "router-local",
	})
	codeAssistOnboardResponse = mustMarshalJSON(onboardUserResponse{
		Name: "operations/router-local",
		Done: true,
		Response: onboardUserOperationResult{
			CloudAICompanionProject: onboardUserProject{
				ID:   "router-local",
				Name: "router-local",
			},
		},
	})
	codeAssistEmptyResponse = []byte("{}")
)

// codeAssistOmitLast deduplicates cap-omission log lines per Server without
// holding strong references to reclaimed test servers.
var (
	codeAssistOmitMu   sync.Mutex
	codeAssistOmitLast = map[weak.Pointer[Server]]int{}
)

func mustMarshalJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// serveCodeAssistControl answers the Code Assist startup calls locally. The
// caller has authenticated the request. It returns false, writing nothing,
// when method is not a startup call. See RTR-8 in docs/features.md.
func (s *Server) serveCodeAssistControl(w http.ResponseWriter, r *http.Request, method string) bool {
	switch method {
	case "loadCodeAssist":
		s.drainControlBody(w, r)
		s.writeJSON(w, http.StatusOK, codeAssistLoadResponse)
		return true
	case "fetchAvailableModels":
		s.drainControlBody(w, r)
		s.writeJSON(w, http.StatusOK, s.codeAssistAvailableModels())
		return true
	case "onboardUser":
		s.drainControlBody(w, r)
		s.writeJSON(w, http.StatusOK, codeAssistOnboardResponse)
		return true
	case "fetchUserInfo",
		"fetchAdminControls",
		"listExperiments",
		"retrieveUserQuotaSummary",
		"writeTrajectoryAcls",
		"recordCodeAssistMetrics":
		s.drainControlBody(w, r)
		s.writeJSON(w, http.StatusOK, codeAssistEmptyResponse)
		return true
	default:
		return false
	}
}

func (s *Server) drainControlBody(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.Body == nil {
		return
	}
	timeout := time.Duration(s.cfg.Server.BodyReadTimeout * float64(time.Second))
	if timeout > 0 {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, codeAssistControlDrainBytes))
}

func (s *Server) codeAssistAvailableModels() []byte {
	rows, _ := s.buildListing()
	listedNames := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		listedNames[row.name] = struct{}{}
	}

	eligible := make([]listingRow, 0, len(rows))
	for _, row := range rows {
		if isTextGenerationModel(row.contract) {
			eligible = append(eligible, row)
		}
	}

	models := make(map[string]codeAssistModel)
	modelIDs := make([]string, 0, len(eligible))
	emittedModels := 0

	for _, row := range eligible {
		caps := capability.ReasoningFor(row.contract)
		var variants []codeAssistEffort
		for _, e := range codeAssistEffortVariants(caps) {
			if _, collides := listedNames[row.name+"#"+e.level]; collides {
				continue
			}
			variants = append(variants, e)
		}
		if len(modelIDs)+1+len(variants) > codeAssistMaxEntries {
			break
		}

		base := codeAssistModelFor(row, caps)
		base.DisplayName = row.display
		base.Model = fmt.Sprintf("MODEL_PLACEHOLDER_M%d", len(modelIDs))
		models[row.name] = base
		modelIDs = append(modelIDs, row.name)

		for _, e := range variants {
			id := row.name + "#" + e.level
			v := base
			v.DisplayName = row.display + " (" + e.label + ")"
			v.Model = fmt.Sprintf("MODEL_PLACEHOLDER_M%d", len(modelIDs))
			models[id] = v
			modelIDs = append(modelIDs, id)
		}
		emittedModels++
	}

	s.logCodeAssistOmitted(len(eligible) - emittedModels)

	resp := fetchAvailableModelsResponse{
		Models:                models,
		AgentModelSorts:       []codeAssistModelSort{},
		CommandModelIDs:       []string{},
		TabModelIDs:           []string{},
		MqueryModelIDs:        []string{},
		WebSearchModelIDs:     []string{},
		CommitMessageModelIDs: []string{},
	}
	if len(modelIDs) > 0 {
		first := modelIDs[0]
		resp.DefaultAgentModelID = first
		resp.AgentModelSorts = []codeAssistModelSort{{
			DisplayName: "Recommended",
			Groups:      []codeAssistModelSortGroup{{ModelIDs: modelIDs}},
		}}
		single := []string{first}
		resp.CommandModelIDs = single
		resp.TabModelIDs = single
		resp.MqueryModelIDs = single
		resp.WebSearchModelIDs = single
		resp.CommitMessageModelIDs = single
	}
	body, _ := json.Marshal(resp)
	return body
}

// isTextGenerationModel excludes routes whose trusted capability contract
// explicitly reports that text input or text output is unsupported (such as
// embedding-, image-, or audio-only models). Unknown modalities stay included.
func isTextGenerationModel(c capability.Contract) bool {
	if v, ok := c.Get("modalities.output.text"); ok && v.IsFalse() {
		return false
	}
	if v, ok := c.Get("modalities.input.text"); ok && v.IsFalse() {
		return false
	}
	return true
}

func codeAssistEffortVariants(caps capability.ReasoningCapabilities) []codeAssistEffort {
	if !caps.EffortValues.Set || len(caps.EffortValues.List) == 0 {
		return nil
	}
	have := make(map[string]struct{}, len(caps.EffortValues.List))
	for _, v := range caps.EffortValues.List {
		have[v] = struct{}{}
	}
	var out []codeAssistEffort
	for _, e := range codeAssistEfforts {
		if _, ok := have[e.level]; ok {
			out = append(out, e)
		}
	}
	return out
}

func codeAssistModelFor(row listingRow, caps capability.ReasoningCapabilities) codeAssistModel {
	m := codeAssistModel{
		Recommended: true,
		QuotaInfo:   codeAssistQuotaInfo{RemainingFraction: 1},
	}
	if v, ok := row.contract.Get("modalities.input.image"); ok {
		if b, ok := v.Bool(); ok && b {
			m.SupportsImages = true
		}
	}
	if caps.Supported != nil && *caps.Supported {
		m.SupportsThinking = true
	}
	if v, ok := row.contract.Get("limits.context_window"); ok {
		if n, ok := v.Int(); ok && n > 0 {
			m.MaxTokens = n
		}
	}
	if v, ok := row.contract.Get("limits.max_output_tokens"); ok {
		if n, ok := v.Int(); ok && n > 0 {
			m.MaxOutputTokens = n
		}
	}
	return m
}

func (s *Server) logCodeAssistOmitted(omitted int) {
	wp := weak.Make(s)
	codeAssistOmitMu.Lock()
	if omitted == 0 {
		delete(codeAssistOmitLast, wp)
		codeAssistOmitMu.Unlock()
		return
	}
	prev, had := codeAssistOmitLast[wp]
	if had && prev == omitted {
		codeAssistOmitMu.Unlock()
		return
	}
	codeAssistOmitLast[wp] = omitted
	if !had {
		runtime.AddCleanup(s, func(k weak.Pointer[Server]) {
			codeAssistOmitMu.Lock()
			delete(codeAssistOmitLast, k)
			codeAssistOmitMu.Unlock()
		}, wp)
	}
	codeAssistOmitMu.Unlock()
	log.Printf("codeassist fetchAvailableModels: omitted %d models beyond %d entry cap", omitted, codeAssistMaxEntries)
}
