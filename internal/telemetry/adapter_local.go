package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

const (
	localFleetAdapterName     = "local_fleet"
	defaultLocalClientTimeout = 3 * time.Second
	defaultLocalProbeTimeout  = 2 * time.Second
	maxLocalProbeTimeout      = 2500 * time.Millisecond
	maxLocalProbeBodyBytes    = 1 << 20 // 1 MiB
	maxLocalProbeConcurrency  = 8
)

// localAuthScrubbed mirrors discovery/llama.go: static server/fleet headers
// can never leave a duplicate credential beside the configured server API key.
var localAuthScrubbed = map[string]bool{
	"authorization":  true,
	"x-api-key":      true,
	"api-key":        true,
	"x-goog-api-key": true,
}

// LocalFleetQuotaAdapter implements QuotaAdapter for local llama.cpp, Strata,
// Basalt, and llama-swap servers configured under [providers.llama_cpp],
// [providers.strata], [providers.basalt], and [providers.llama_swap].
type LocalFleetQuotaAdapter struct {
	cfg    *config.LlamaConfig
	client *http.Client
}

var _ QuotaAdapter = (*LocalFleetQuotaAdapter)(nil)

// NewLocalFleetQuotaAdapter constructs a LocalFleetQuotaAdapter.
// If client is nil, a clean http.Client with a 3s timeout and disabled redirects
// is created so credentials never leak across redirects.
func NewLocalFleetQuotaAdapter(cfg *config.LlamaConfig, client *http.Client) *LocalFleetQuotaAdapter {
	if client == nil {
		client = &http.Client{
			Timeout: defaultLocalClientTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &LocalFleetQuotaAdapter{
		cfg:    cfg,
		client: client,
	}
}

// Name returns the stable adapter identifier.
func (a *LocalFleetQuotaAdapter) Name() string {
	return localFleetAdapterName
}

// Collect probes all configured local servers concurrently and emits one
// normalized TargetSnapshot per server, sorted deterministically by TargetID.
func (a *LocalFleetQuotaAdapter) Collect(ctx context.Context, now time.Time) ([]TargetSnapshot, error) {
	if a == nil || a.cfg == nil || len(a.cfg.Servers) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tsMS := now.UTC().UnixMilli()

	servers := a.cfg.Servers
	n := len(servers)
	perServer := make([][]TargetSnapshot, n)

	workers := maxLocalProbeConcurrency
	if n < workers {
		workers = n
	}
	jobs := make(chan int, n)
	for i := range servers {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for k := 0; k < workers; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				srv := servers[idx]
				if strings.TrimSpace(srv.Kind) == provider.KindLlamaSwap {
					perServer[idx] = a.probeLlamaSwapServer(ctx, srv, tsMS)
				} else {
					perServer[idx] = []TargetSnapshot{a.probeServer(ctx, srv, tsMS)}
				}
			}
		}()
	}
	wg.Wait()

	var out []TargetSnapshot
	for _, batch := range perServer {
		out = append(out, batch...)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].TargetID < out[j].TargetID
	})
	return out, nil
}

func (a *LocalFleetQuotaAdapter) serverTimeout(s config.LlamaServer) time.Duration {
	pt := s.ProbeTimeout
	if pt <= 0 && a.cfg != nil {
		pt = a.cfg.ProbeTimeout
	}
	timeout := defaultLocalProbeTimeout
	if pt > 0 {
		timeout = time.Duration(pt * float64(time.Second))
	}
	if timeout <= 0 {
		timeout = defaultLocalProbeTimeout
	}
	if timeout > maxLocalProbeTimeout {
		timeout = maxLocalProbeTimeout
	}
	return timeout
}

func (a *LocalFleetQuotaAdapter) probeServer(parent context.Context, s config.LlamaServer, tsMS int64) TargetSnapshot {
	kind := strings.TrimSpace(s.Kind)
	if kind == "" {
		kind = provider.KindLlamaCpp
	}
	snap := TargetSnapshot{
		TS:           tsMS,
		TargetID:     s.Name,
		Provider:     s.Name,
		ProviderKind: kind,
		Label:        s.Name,
		Tier:         localRuntimeTier(kind),
	}

	rawURL := strings.TrimSpace(s.URL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(s.BaseURL)
	}
	baseRoot := strings.TrimRight(provider.StripV1Suffix(rawURL), "/")
	if baseRoot == "" {
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
		return snap
	}

	ctx, cancel := context.WithTimeout(parent, a.serverTimeout(s))
	defer cancel()

	headers := localProbeHeaders(a.cfg, s)

	// 1. Primary: GET <baseRoot>/slots
	status, body, err := a.doGet(ctx, baseRoot+"/slots", headers)
	if err != nil {
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
		return snap
	}
	if status >= 200 && status <= 299 {
		if slots, parseErr := parseLocalSlots(body); parseErr == nil {
			applySlotsSnapshot(&snap, slots)
			return snap
		}
		// If /slots returned 2xx with a non-slot payload, fall through to /props.
		status = http.StatusNotImplemented
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		snap.Status = "auth_required"
		snap.StatusDetail = "Authentication failed"
		return snap
	}
	if !isFallbackStatus(status) {
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
		return snap
	}

	// 2. Fallback: GET <baseRoot>/props
	status, body, err = a.doGet(ctx, baseRoot+"/props", headers)
	if err != nil {
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
		return snap
	}
	if status >= 200 && status <= 299 {
		if props, parseErr := parseLocalProps(body); parseErr == nil {
			applyPropsSnapshot(&snap, props)
			return snap
		}
		status = http.StatusNotImplemented
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		snap.Status = "auth_required"
		snap.StatusDetail = "Authentication failed"
		return snap
	}
	if !isFallbackStatus(status) {
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
		return snap
	}

	// 3. Final fallback: GET <baseRoot>/health
	status, _, err = a.doGet(ctx, baseRoot+"/health", headers)
	if err != nil {
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
		return snap
	}
	switch status {
	case http.StatusOK:
		snap.Status = "healthy"
		snap.StatusDetail = "READY"
		snap.MetaJSON = `{"source":"health"}`
	case http.StatusServiceUnavailable:
		snap.Status = "warning"
		snap.StatusDetail = "LOADING MODEL"
		snap.MetaJSON = `{"source":"health","loading":true}`
	case http.StatusUnauthorized, http.StatusForbidden:
		snap.Status = "auth_required"
		snap.StatusDetail = "Authentication failed"
	default:
		snap.Status = "unavailable"
		snap.StatusDetail = "Local server unreachable"
	}
	return snap
}

func (a *LocalFleetQuotaAdapter) doGet(ctx context.Context, targetURL string, headers map[string]string) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLocalProbeBodyBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func isFallbackStatus(code int) bool {
	return code == http.StatusNotFound ||
		code == http.StatusMethodNotAllowed ||
		code == http.StatusNotImplemented
}

func localRuntimeTier(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", provider.KindLlamaCpp:
		return "LLAMA.CPP"
	case provider.KindStrata:
		return "STRATA"
	case provider.KindBasalt:
		return "BASALT"
	case provider.KindLlamaSwap:
		return "LLAMA-SWAP"
	default:
		return strings.ToUpper(strings.TrimSpace(kind))
	}
}

// localProbeHeaders mirrors discovery/llama.go: merges fleet/server static
// headers, scrubs duplicate auth header names, and attaches the configured
// API key using server.AuthHeader (defaulting to Bearer Authorization).
func localProbeHeaders(cfg *config.LlamaConfig, s config.LlamaServer) map[string]string {
	merged := http.Header{}
	if s.Kind == "" && cfg != nil {
		for k, v := range cfg.Headers {
			merged.Set(k, v)
		}
	}
	for k, v := range s.Headers {
		merged.Set(k, v)
	}

	out := make(map[string]string, len(merged)+1)
	for k := range merged {
		if localAuthScrubbed[strings.ToLower(k)] {
			continue
		}
		out[k] = merged.Get(k)
	}
	if key := strings.TrimSpace(s.APIKey); key != "" {
		ah := strings.TrimSpace(s.AuthHeader)
		switch strings.ToLower(ah) {
		case "", "bearer", "authorization":
			delete(out, "Authorization")
			out["Authorization"] = "Bearer " + key
		case "x-api-key", "api-key", "x-goog-api-key":
			h := strings.ToLower(ah)
			delete(out, h)
			out[h] = key
		default:
			for k := range out {
				if strings.EqualFold(k, ah) {
					delete(out, k)
				}
			}
			out[ah] = key
		}
	}
	return out
}

type localSlot struct {
	ID           int  `json:"id"`
	IsProcessing bool `json:"is_processing"`
	State        int  `json:"state"`
	NCtx         int  `json:"n_ctx"`
}

func parseLocalSlots(raw []byte) ([]localSlot, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty slots response")
	}
	switch trimmed[0] {
	case '[':
		var slots []localSlot
		if err := json.Unmarshal(trimmed, &slots); err != nil {
			return nil, err
		}
		return slots, nil
	case '{':
		var wrapped struct {
			Slots *[]localSlot `json:"slots"`
		}
		if err := json.Unmarshal(trimmed, &wrapped); err != nil {
			return nil, err
		}
		if wrapped.Slots == nil {
			return nil, errors.New("missing slots field")
		}
		return *wrapped.Slots, nil
	default:
		return nil, errors.New("unexpected slots json shape")
	}
}

func applySlotsSnapshot(snap *TargetSnapshot, slots []localSlot) {
	totalSlots := len(slots)
	busySlots := 0
	maxCtx := 0
	for _, sl := range slots {
		if sl.IsProcessing || sl.State != 0 {
			busySlots++
		}
		if sl.NCtx > maxCtx {
			maxCtx = sl.NCtx
		}
	}
	idleSlots := totalSlots - busySlots

	snap.WindowKind = "slots"
	snap.UsedValue = float64(busySlots)
	snap.LimitValue = float64(totalSlots)

	if totalSlots > 0 {
		rem := float64(idleSlots) / float64(totalSlots) * 100.0
		snap.RemainingPct = &rem
		if idleSlots > 0 {
			snap.Status = "healthy"
			snap.StatusDetail = fmt.Sprintf("%d/%d slots free", idleSlots, totalSlots)
		} else {
			snap.Status = "warning"
			snap.StatusDetail = fmt.Sprintf("%d/%d slots busy", busySlots, totalSlots)
		}
		if maxCtx > 0 {
			snap.StatusDetail += fmt.Sprintf(" · ctx %d", maxCtx)
		}
	} else {
		snap.Status = "healthy"
		snap.StatusDetail = "0 slots"
	}

	meta := map[string]any{
		"source":      "slots",
		"total_slots": totalSlots,
		"busy_slots":  busySlots,
		"idle_slots":  idleSlots,
	}
	if maxCtx > 0 {
		meta["max_ctx"] = maxCtx
	}
	if raw, err := json.Marshal(meta); err == nil {
		snap.MetaJSON = string(raw)
	}
}

type localProps struct {
	TotalSlots                int    `json:"total_slots"`
	ModelAlias                string `json:"model_alias"`
	ModelPath                 string `json:"model_path"`
	DefaultGenerationSettings struct {
		NCtx int `json:"n_ctx"`
	} `json:"default_generation_settings"`
}

func parseLocalProps(raw []byte) (localProps, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return localProps{}, errors.New("unexpected props json shape")
	}
	var p localProps
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return localProps{}, err
	}
	return p, nil
}

func applyPropsSnapshot(snap *TargetSnapshot, props localProps) {
	nCtx := props.DefaultGenerationSettings.NCtx
	snap.Status = "healthy"
	if props.TotalSlots > 0 {
		snap.WindowKind = "slots"
		snap.RemainingPct = nil
		snap.LimitValue = float64(props.TotalSlots)
		snap.StatusDetail = fmt.Sprintf("%d slots · /slots disabled", props.TotalSlots)
		if nCtx > 0 {
			snap.StatusDetail += fmt.Sprintf(" · ctx %d", nCtx)
		}
	} else {
		snap.StatusDetail = "READY"
		if nCtx > 0 {
			snap.StatusDetail += fmt.Sprintf(" · ctx %d", nCtx)
		}
	}

	meta := map[string]any{
		"source": "props",
	}
	if props.TotalSlots > 0 {
		meta["total_slots"] = props.TotalSlots
	}
	if nCtx > 0 {
		meta["n_ctx"] = nCtx
	}
	if modelName := sanitizeModelDisplay(props.ModelAlias, props.ModelPath); modelName != "" {
		meta["model"] = modelName
	}
	if raw, err := json.Marshal(meta); err == nil {
		snap.MetaJSON = string(raw)
	}
}

func sanitizeModelDisplay(alias, modelPath string) string {
	name := strings.TrimSpace(alias)
	if name == "" && strings.TrimSpace(modelPath) != "" {
		normalized := strings.ReplaceAll(strings.TrimSpace(modelPath), "\\", "/")
		base := path.Base(normalized)
		if base != "." && base != "/" {
			name = base
		}
	}
	if name == "" {
		return ""
	}
	if len(name) > 96 {
		name = name[:96]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, name)
}
