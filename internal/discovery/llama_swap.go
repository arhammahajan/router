package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/catalog"
	"github.com/arhammahajan/router/internal/router"
)

// llamaSwapEnrichment holds cached /upstream/<model>/props (and optional
// /slots n_ctx) enrichment captured once when a llama-swap model transitions
// into the loaded ("ready") state. Caching while continuously loaded prevents
// periodic discovery refreshes from hitting /upstream/* and resetting
// llama-swap's per-process lastUse TTL idle timer.
type llamaSwapEnrichment struct {
	props         map[string]any
	propsEndpoint string
	slotNCtx      *int64
}

// probeLlamaSwapServer runs load-aware discovery for a [providers.llama_swap]
// server after /health and /v1/models have succeeded.
//
// Invariants:
//   - Never hits global /props (llama-swap requires ?model=<id> on /props).
//   - Consults optional GET /running for process state ("ready", "starting",
//     "stopping"), falling back to the /v1/models row's status.value only when
//     /running is unavailable. Neither /running nor /v1/models touches
//     ProcessCommand.ServeHTTP or resets llama-swap's lastUse TTL timer.
//   - Never hits /upstream/<model>/props or /upstream/<model>/slots for
//     unloaded, starting, stopping, or non-local (peer/selector/profile/alias)
//     models, because llama-swap's /upstream handler triggers a model swap/load
//     for unloaded models.
//   - When srv.probeLoadedProps is true, probes /upstream/<model>/props (and
//     /upstream/<model>/slots when /props omits n_ctx) at most ONCE per
//     observed load (when a local model transitions into ready/loaded), caches
//     that enrichment while the model remains continuously loaded, and drops
//     the cache entry once the model leaves ready/loaded so a subsequent reload
//     is re-probed once.
func (w *LlamaWorker) probeLlamaSwapServer(ctx context.Context, srv llamaServer, base string, headers map[string]string, rows []any) ([]router.LlamaEntry, string, capability.LocalRuntime, error) {
	running, hasRunning := w.fetchLlamaSwapRunning(ctx, base, headers)

	w.swapMu.Lock()
	prevCache := w.swapCache[srv.name]
	w.swapMu.Unlock()
	nextCache := map[string]llamaSwapEnrichment{}

	// Pass 1: identify canonical model IDs and collect alias-row mappings when
	// llama-swap has includeAliasesInList: true.
	canonicalIDs := make(map[string]bool, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		rawID, ok := m["id"].(string)
		if !ok {
			continue
		}
		id := catalog.StripModelID(rawID)
		if id == "" {
			continue
		}
		if llamaSwapRowType(m) == "alias" {
			continue
		}
		canonicalIDs[id] = true
	}

	aliasRowsByTarget := map[string][]string{}
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		if llamaSwapRowType(m) != "alias" {
			continue
		}
		rawID, ok := m["id"].(string)
		if !ok {
			continue
		}
		aliasID := catalog.StripModelID(rawID)
		targetID := llamaSwapAliasTarget(m)
		if aliasID == "" || targetID == "" || !canonicalIDs[targetID] {
			continue
		}
		aliasRowsByTarget[targetID] = append(aliasRowsByTarget[targetID], aliasID)
	}

	// Pass 2: build canonical entries in fetch order, enriching loaded local
	// models only.
	out := make([]router.LlamaEntry, 0, len(rows))
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		rawID, ok := m["id"].(string)
		if !ok {
			continue
		}
		id := catalog.StripModelID(rawID)
		if id == "" {
			continue
		}
		lsType := llamaSwapRowType(m)
		if lsType == "alias" {
			if targetID := llamaSwapAliasTarget(m); targetID != "" && canonicalIDs[targetID] {
				continue // attached to its canonical model below
			}
		}

		public := id
		if id == "local" {
			public = "local-llama"
		}
		public = srv.prefix + public

		var aliases []string
		if srv.exposeAliases {
			seenAlias := map[string]bool{id: true}
			addAlias := func(a string) {
				if a == "" || seenAlias[a] {
					return
				}
				seenAlias[a] = true
				aliases = append(aliases, srv.prefix+a)
			}
			for _, a := range llamaRowAliases(m) {
				addAlias(a)
			}
			for _, a := range aliasRowsByTarget[id] {
				addAlias(a)
			}
		}

		isLocal := lsType == "" || lsType == "model"
		loaded := false
		if isLocal {
			if hasRunning {
				loaded = running[id] == "ready"
			} else {
				loaded = llamaSwapRowStatus(m) == "loaded"
			}
		}

		var modelProps map[string]any
		var propsEndpoint string
		var slotNCtx *int64
		if srv.probeLoadedProps && isLocal && loaded {
			if cached, alreadyProbed := prevCache[id]; alreadyProbed {
				// Model remained continuously loaded since our previous
				// observation: reuse cached enrichment without hitting
				// /upstream/* so llama-swap's TTL idle timer can expire.
				modelProps = cached.props
				propsEndpoint = cached.propsEndpoint
				slotNCtx = cached.slotNCtx
				nextCache[id] = cached
			} else if ctx.Err() == nil {
				// Newly observed load (or first refresh after router start):
				// probe once and cache even if /props was absent so we never
				// re-poll /upstream/* on subsequent refreshes.
				modelProps, propsEndpoint = w.fetchLlamaSwapModelProps(ctx, base, id, headers)
				if !llamaPropsHasNCtx(modelProps) && ctx.Err() == nil {
					slotNCtx = w.fetchLlamaSwapModelSlotsNCtx(ctx, base, id, headers)
				}
				nextCache[id] = llamaSwapEnrichment{
					props:         modelProps,
					propsEndpoint: propsEndpoint,
					slotNCtx:      slotNCtx,
				}
			}
		}

		entry := router.LlamaEntry{
			Name:     public,
			Upstream: id,
			Aliases:  aliases,
			Obs:      capability.ExtractLlamaSwapObs(m, modelProps, propsEndpoint, slotNCtx),
		}
		if meta, ok := m["metadata"].(map[string]any); ok {
			if raw, err := json.Marshal(meta); err == nil {
				entry.Metadata = raw
			}
		}
		out = append(out, entry)
	}
	w.swapMu.Lock()
	w.swapCache[srv.name] = nextCache
	w.swapMu.Unlock()
	return out, "llama-swap", capability.RuntimeLlamaCpp, nil
}

// fetchLlamaSwapRunning queries GET {base}/running and returns model->state
// (e.g. "ready", "starting", "stopping") plus true when /running succeeded.
// Non-2xx, network errors, or unexpected JSON shapes return (nil, false).
func (w *LlamaWorker) fetchLlamaSwapRunning(ctx context.Context, base string, headers map[string]string) (map[string]string, bool) {
	resp, err := llamaGet(ctx, w.client, base+"/running", headers)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, false
	}
	raw, err := readBoundedBody(resp)
	if err != nil {
		return nil, false
	}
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
		id := catalog.StripModelID(item.Model)
		if id == "" {
			continue
		}
		out[id] = strings.ToLower(strings.TrimSpace(item.State))
	}
	return out, true
}

// fetchLlamaSwapModelProps queries GET {base}/upstream/<model>/props for a
// confirmed loaded model. Any failure returns (nil, "") without failing the
// server probe.
func (w *LlamaWorker) fetchLlamaSwapModelProps(ctx context.Context, base, modelID string, headers map[string]string) (map[string]any, string) {
	fullURL, endpointPath, ok := llamaSwapUpstreamURL(base, modelID, "/props")
	if !ok {
		return nil, ""
	}
	resp, err := llamaGet(ctx, w.client, fullURL, headers)
	if err != nil {
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, ""
	}
	raw, err := readBoundedBody(resp)
	if err != nil {
		return nil, ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var payload any
	if err := dec.Decode(&payload); err != nil {
		return nil, ""
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, ""
	}
	m, ok := payload.(map[string]any)
	if !ok || len(m) == 0 {
		return nil, ""
	}
	return m, endpointPath
}

// fetchLlamaSwapModelSlotsNCtx queries GET {base}/upstream/<model>/slots for a
// confirmed loaded model and returns the maximum positive slot n_ctx, or nil.
func (w *LlamaWorker) fetchLlamaSwapModelSlotsNCtx(ctx context.Context, base, modelID string, headers map[string]string) *int64 {
	fullURL, _, ok := llamaSwapUpstreamURL(base, modelID, "/slots")
	if !ok {
		return nil
	}
	resp, err := llamaGet(ctx, w.client, fullURL, headers)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil
	}
	raw, err := readBoundedBody(resp)
	if err != nil {
		return nil
	}
	type slotRow struct {
		NCtx int64 `json:"n_ctx"`
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var slots []slotRow
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &slots); err != nil {
			return nil
		}
	case '{':
		var wrapped struct {
			Slots *[]slotRow `json:"slots"`
		}
		if err := json.Unmarshal(trimmed, &wrapped); err != nil || wrapped.Slots == nil {
			return nil
		}
		slots = *wrapped.Slots
	default:
		return nil
	}
	var maxCtx int64
	for _, sl := range slots {
		if sl.NCtx > maxCtx {
			maxCtx = sl.NCtx
		}
	}
	if maxCtx <= 0 {
		return nil
	}
	return &maxCtx
}

// llamaSwapUpstreamURL constructs {base}/upstream/<escaped-model><suffix> while
// rejecting empty or traversal-bearing segments.
func llamaSwapUpstreamURL(base, modelID, suffix string) (string, string, bool) {
	if modelID == "" || strings.HasPrefix(modelID, "/") || strings.HasSuffix(modelID, "/") {
		return "", "", false
	}
	parts := strings.Split(modelID, "/")
	escaped := make([]string, len(parts))
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", false
		}
		escaped[i] = url.PathEscape(seg)
	}
	ep := "/upstream/" + strings.Join(escaped, "/") + suffix
	return strings.TrimRight(base, "/") + ep, ep, true
}

func llamaSwapRowType(row map[string]any) string {
	meta, ok := row["meta"].(map[string]any)
	if !ok {
		return ""
	}
	ls, ok := meta["llamaswap"].(map[string]any)
	if !ok {
		return ""
	}
	t, _ := ls["type"].(string)
	return strings.ToLower(strings.TrimSpace(t))
}

func llamaSwapAliasTarget(row map[string]any) string {
	meta, ok := row["meta"].(map[string]any)
	if !ok {
		return ""
	}
	ls, ok := meta["llamaswap"].(map[string]any)
	if !ok {
		return ""
	}
	target, _ := ls["modelID"].(string)
	return catalog.StripModelID(target)
}

func llamaSwapRowStatus(row map[string]any) string {
	st, ok := row["status"].(map[string]any)
	if !ok {
		return ""
	}
	v, _ := st["value"].(string)
	return strings.ToLower(strings.TrimSpace(v))
}

func llamaPropsHasNCtx(props map[string]any) bool {
	if len(props) == 0 {
		return false
	}
	hasPos := func(v any) bool {
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil && i > 0 {
				return true
			}
		case float64:
			if n > 0 {
				return true
			}
		case int64:
			if n > 0 {
				return true
			}
		}
		return false
	}
	if hasPos(props["n_ctx"]) {
		return true
	}
	if d, ok := props["default_generation_settings"].(map[string]any); ok {
		if hasPos(d["n_ctx"]) {
			return true
		}
	}
	return false
}
