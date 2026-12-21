package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

type llamaSwapTelemetryModel struct {
	id          string
	statusValue string
}

// probeLlamaSwapServer collects per-model loaded/unloaded/starting/stopping
// status from GET /v1/models and GET /running without touching llama-swap's
// ProcessCommand.ServeHTTP or resetting its per-process lastUse TTL timer.
//
// Only when s.TelemetrySlots is explicitly enabled (opt-in) does it also query
// GET /upstream/<model>/slots for confirmed loaded models; unloaded, starting,
// and stopping models are never probed under any setting.
func (a *LocalFleetQuotaAdapter) probeLlamaSwapServer(parent context.Context, s config.LlamaServer, tsMS int64) []TargetSnapshot {
	baseSnap := TargetSnapshot{
		TS:           tsMS,
		TargetID:     s.Name,
		Provider:     s.Name,
		ProviderKind: provider.KindLlamaSwap,
		Label:        s.Name,
		Tier:         localRuntimeTier(provider.KindLlamaSwap),
	}

	rawURL := strings.TrimSpace(s.URL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(s.BaseURL)
	}
	baseRoot := strings.TrimRight(provider.StripV1Suffix(rawURL), "/")
	if baseRoot == "" {
		baseSnap.Status = "unavailable"
		baseSnap.StatusDetail = "Local server unreachable"
		return []TargetSnapshot{baseSnap}
	}

	ctx, cancel := context.WithTimeout(parent, a.serverTimeout(s))
	defer cancel()

	headers := localProbeHeaders(a.cfg, s)

	// 1. Fetch GET <baseRoot>/v1/models.
	status, body, err := a.doGet(ctx, baseRoot+"/v1/models", headers)
	if err != nil {
		baseSnap.Status = "unavailable"
		baseSnap.StatusDetail = "Local server unreachable"
		return []TargetSnapshot{baseSnap}
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		baseSnap.Status = "auth_required"
		baseSnap.StatusDetail = "Authentication failed"
		return []TargetSnapshot{baseSnap}
	}
	if status < 200 || status > 299 {
		baseSnap.Status = "unavailable"
		baseSnap.StatusDetail = "Local server unreachable"
		return []TargetSnapshot{baseSnap}
	}
	models, parseErr := parseLlamaSwapTelemetryModels(body)
	if parseErr != nil {
		baseSnap.Status = "unavailable"
		baseSnap.StatusDetail = "Local server unreachable"
		return []TargetSnapshot{baseSnap}
	}

	// 2. Fetch optional GET <baseRoot>/running.
	runningStates := map[string]string{}
	hasRunning := false
	rStatus, rBody, rErr := a.doGet(ctx, baseRoot+"/running", headers)
	if rErr == nil && rStatus >= 200 && rStatus <= 299 {
		if parsed, ok := parseLlamaSwapRunning(rBody); ok {
			runningStates = parsed
			hasRunning = true
		}
	}

	// Merge any unlisted running local models into the model map so loaded
	// unlisted models still appear in telemetry.
	byID := make(map[string]llamaSwapTelemetryModel, len(models)+len(runningStates))
	for _, m := range models {
		byID[m.id] = m
	}
	for id := range runningStates {
		if _, exists := byID[id]; !exists {
			byID[id] = llamaSwapTelemetryModel{id: id}
		}
	}

	if len(byID) == 0 {
		baseSnap.Status = "healthy"
		baseSnap.StatusDetail = "0 models"
		baseSnap.MetaJSON = `{"source":"llama_swap","loaded_models":0,"unloaded_models":0}`
		return []TargetSnapshot{baseSnap}
	}

	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	snaps := make([]TargetSnapshot, 0, len(ids))
	for _, id := range ids {
		m := byID[id]
		displayModel := sanitizeModelDisplay(id, "")
		label := s.Name
		if displayModel != "" {
			label = s.Name + " · " + displayModel
		}
		snap := TargetSnapshot{
			TS:           tsMS,
			TargetID:     s.Name + "/" + id,
			Provider:     s.Name,
			ProviderKind: provider.KindLlamaSwap,
			Label:        label,
			Tier:         localRuntimeTier(provider.KindLlamaSwap),
		}

		state := "unloaded"
		loaded := false
		if hasRunning {
			switch runningStates[id] {
			case "ready":
				state = "loaded"
				loaded = true
			case "starting":
				state = "starting"
			case "stopping":
				state = "stopping"
			default:
				state = "unloaded"
			}
		} else if m.statusValue == "loaded" {
			state = "loaded"
			loaded = true
		}

		if !loaded {
			switch state {
			case "starting":
				snap.Status = "warning"
				snap.StatusDetail = "LOADING"
			case "stopping":
				snap.Status = "idle"
				snap.StatusDetail = "STOPPING"
			default:
				snap.Status = "idle"
				snap.StatusDetail = "UNLOADED"
			}
			snap.MetaJSON = marshalLlamaSwapMeta(displayModel, state, false, nil)
			snaps = append(snaps, snap)
			continue
		}

		// By default, do NOT query /upstream/<model>/slots: every proxied
		// /upstream/* request bumps llama-swap's lastUse and would keep models
		// resident past their TTL. Only poll /slots when telemetry_slots = true.
		slotsProbed := false
		if s.TelemetrySlots {
			if slotURL, ok := llamaSwapTelemetryUpstreamURL(baseRoot, id, "/slots"); ok && ctx.Err() == nil {
				sStatus, sBody, sErr := a.doGet(ctx, slotURL, headers)
				if sErr == nil && sStatus >= 200 && sStatus <= 299 {
					if slots, pErr := parseLocalSlots(sBody); pErr == nil {
						applySlotsSnapshot(&snap, slots)
						snap.StatusDetail = "loaded · " + snap.StatusDetail
						var slotMeta map[string]any
						_ = json.Unmarshal([]byte(snap.MetaJSON), &slotMeta)
						snap.MetaJSON = marshalLlamaSwapMeta(displayModel, "loaded", true, slotMeta)
						slotsProbed = true
					}
				}
			}
		}
		if !slotsProbed {
			snap.Status = "healthy"
			snap.StatusDetail = "LOADED"
			snap.MetaJSON = marshalLlamaSwapMeta(displayModel, "loaded", true, nil)
		}
		snaps = append(snaps, snap)
	}
	return snaps
}

func parseLlamaSwapTelemetryModels(raw []byte) ([]llamaSwapTelemetryModel, error) {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	rows := payload
	if m, ok := payload.(map[string]any); ok {
		rows = m["data"]
		if _, ok := rows.([]any); !ok {
			rows = m["models"]
		}
	}
	list, ok := rows.([]any)
	if !ok {
		return nil, http.ErrNotSupported
	}
	out := make([]llamaSwapTelemetryModel, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rawID, ok := row["id"].(string)
		if !ok {
			continue
		}
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		// Skip alias/peer/selector/profile rows so telemetry reports each
		// managed local model once without triggering peer/alias ambiguity.
		if meta, ok := row["meta"].(map[string]any); ok {
			if ls, ok := meta["llamaswap"].(map[string]any); ok {
				if t, ok := ls["type"].(string); ok {
					switch strings.ToLower(strings.TrimSpace(t)) {
					case "alias", "peer", "selector", "profile":
						continue
					}
				}
			}
		}
		seen[id] = true
		statusVal := ""
		if st, ok := row["status"].(map[string]any); ok {
			if v, ok := st["value"].(string); ok {
				statusVal = strings.ToLower(strings.TrimSpace(v))
			}
		}
		out = append(out, llamaSwapTelemetryModel{id: id, statusValue: statusVal})
	}
	return out, nil
}

func parseLlamaSwapRunning(raw []byte) (map[string]string, bool) {
	var payload struct {
		Running *[]struct {
			Model string `json:"model"`
			State string `json:"state"`
		} `json:"running"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Running == nil {
		return nil, false
	}
	out := make(map[string]string, len(*payload.Running))
	for _, item := range *payload.Running {
		id := strings.TrimSpace(item.Model)
		if id == "" {
			continue
		}
		out[id] = strings.ToLower(strings.TrimSpace(item.State))
	}
	return out, true
}

func llamaSwapTelemetryUpstreamURL(baseRoot, modelID, suffix string) (string, bool) {
	if modelID == "" || strings.HasPrefix(modelID, "/") || strings.HasSuffix(modelID, "/") {
		return "", false
	}
	parts := strings.Split(modelID, "/")
	escaped := make([]string, len(parts))
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
		escaped[i] = url.PathEscape(seg)
	}
	return strings.TrimRight(baseRoot, "/") + "/upstream/" + strings.Join(escaped, "/") + suffix, true
}

func marshalLlamaSwapMeta(model, state string, loaded bool, extra map[string]any) string {
	meta := make(map[string]any, len(extra)+4)
	for k, v := range extra {
		meta[k] = v
	}
	meta["source"] = "llama_swap"
	if model != "" {
		meta["model"] = model
	}
	meta["state"] = state
	meta["loaded"] = loaded
	raw, err := json.Marshal(meta)
	if err != nil {
		return ""
	}
	return string(raw)
}
