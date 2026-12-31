package server

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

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
	TieredModelIDs        *codeAssistModelTiers      `json:"tieredModelIds,omitempty"`
}

// codeAssistModelTiers names the models for the client's own background work.
// Without it the desktop app sends chat titles to the last listed model.
type codeAssistModelTiers struct {
	FlashLite []string `json:"flashLite"`
	Flash     []string `json:"flash"`
	Pro       []string `json:"pro"`
}

type codeAssistEffort struct {
	level string
	label string
}

// codeAssistEfforts holds the efforts offered as model variants, lowest first.
var codeAssistEfforts = []codeAssistEffort{
	{level: "none", label: "None"},
	{level: "minimal", label: "Minimal"},
	{level: "low", label: "Low"},
	{level: "medium", label: "Medium"},
	{level: "high", label: "High"},
	{level: "xhigh", label: "XHigh"},
	{level: "max", label: "Max"},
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
	snap := s.reg.Current() // only to skip variants that name a real route

	eligible := make([]listingRow, 0, len(rows))
	for _, row := range rows {
		if isTextGenerationModel(row.contract) && !notForChat(row.name) {
			eligible = append(eligible, row)
		}
	}

	// The client selects models by label, so a shared display name would make
	// one of them unreachable.
	labels := make(map[string]int, len(eligible))
	for _, row := range eligible {
		labels[row.display]++
	}

	models := make(map[string]codeAssistModel)
	modelIDs := make([]string, 0, len(eligible))
	emittedModels := 0
	defaultID := ""

	for _, row := range eligible {
		caps := capability.ReasoningFor(row.contract)
		var variants []codeAssistEffort
		for _, e := range codeAssistEffortVariants(caps) {
			if codeAssistExactRoute(snap, row.name+"-"+e.level) {
				continue
			}
			variants = append(variants, e)
		}
		if len(modelIDs)+max(1, len(variants)) > codeAssistMaxEntries {
			break
		}

		label := row.display
		if labels[label] > 1 {
			label = row.name
		}
		base := codeAssistModelFor(row, caps)
		base.DisplayName = label
		// The client folds variants into one row with an effort selector. A
		// plain entry beside them would show the model twice.
		if len(variants) == 0 {
			models[row.name] = base
			modelIDs = append(modelIDs, row.name)
		}
		for _, e := range variants {
			id := row.name + "-" + e.level
			v := base
			v.DisplayName = label + " (" + e.label + ")"
			models[id] = v
			modelIDs = append(modelIDs, id)
		}
		if emittedModels == 0 {
			defaultID = codeAssistDefaultID(row.name, variants, caps)
		}
		emittedModels++
	}

	assignCodeAssistSlots(models)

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
		resp.DefaultAgentModelID = defaultID
		resp.AgentModelSorts = []codeAssistModelSort{{
			DisplayName: "Recommended",
			Groups:      []codeAssistModelSortGroup{{ModelIDs: modelIDs}},
		}}
		single := []string{defaultID}
		resp.CommandModelIDs = single
		resp.TabModelIDs = single
		resp.MqueryModelIDs = single
		resp.WebSearchModelIDs = single
		resp.CommitMessageModelIDs = single

		// Unset or not currently listed: the default model at its lowest effort.
		light := s.cfg.Server.CodeAssistLightModel
		if _, listed := models[light]; !listed {
			light = modelIDs[0]
		}
		resp.TieredModelIDs = &codeAssistModelTiers{FlashLite: []string{light}, Flash: single, Pro: single}
	}
	body, _ := json.Marshal(resp)
	return body
}

// assignCodeAssistSlots gives each entry its placeholder enum. The client saves
// the user's selection as that enum, and catalog order changes between
// restarts, so the number comes from the model ID instead of its position.
func assignCodeAssistSlots(models map[string]codeAssistModel) {
	taken := make(map[uint32]bool, len(models))
	for _, id := range slices.Sorted(maps.Keys(models)) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(id))
		slot := h.Sum32() % codeAssistMaxEntries
		for taken[slot] {
			slot = (slot + 1) % codeAssistMaxEntries
		}
		taken[slot] = true
		m := models[id]
		m.Model = fmt.Sprintf("MODEL_PLACEHOLDER_M%d", slot)
		models[id] = m
	}
}

// notForChat names models that cannot hold a chat but whose upstream reports
// nothing that says so. Requests naming them still work.
func notForChat(name string) bool {
	return strings.HasPrefix(name, "gpt-image-") || name == "codex-auto-review"
}

// codeAssistDefaultID picks the listed entry that stands for a model when the
// user has not chosen an effort.
func codeAssistDefaultID(name string, variants []codeAssistEffort, caps capability.ReasoningCapabilities) string {
	if len(variants) == 0 {
		return name
	}
	return name + "-" + defaultEffort(variants, caps)
}

// defaultEffort picks the published default when it is listed, else medium,
// else high, else the lowest level. variants must not be empty.
func defaultEffort(variants []codeAssistEffort, caps capability.ReasoningCapabilities) string {
	preferred := []string{"medium", "high"}
	if caps.EffortDefault != nil {
		preferred = append([]string{*caps.EffortDefault}, preferred...)
	}
	for _, level := range preferred {
		for _, e := range variants {
			if e.level == level {
				return level
			}
		}
	}
	return variants[0].level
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

// logCodeAssistOmitted logs only when the count changes: clients refetch the
// list often.
func (s *Server) logCodeAssistOmitted(omitted int) {
	if s.codeAssistOmitted.Swap(int64(omitted)) == int64(omitted) || omitted == 0 {
		return
	}
	log.Printf("codeassist fetchAvailableModels: omitted %d models beyond %d entry cap", omitted, codeAssistMaxEntries)
}
