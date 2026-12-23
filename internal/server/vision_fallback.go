// Opt-in lossy vision fallback preprocessing (image-to-text via a configured
// descriptor model) across all four generation ingress dialects.
//
// Invariants:
//   - Disabled by default ("off" / absent): zero overhead and 100%
//     byte-identical passthrough.
//   - Lossy-only: only runs on compatibility = "lossy" providers (validated
//     at startup and enforced at request time as defense in depth).
//   - Per-target: runs immediately before target dispatch so cross-provider
//     fallbacks can send raw images to a vision primary and described text
//     to a text-only lossy fallback.
//   - Never fetches remote URLs from the router (SSRF invariant): image URLs
//     and data URIs are passed verbatim to the configured descriptor model.
//   - Dispatches internally on the same pinned Snapshot without re-acquiring
//     generation slots or making loopback HTTP calls, with a context-based
//     recursion guard.
//   - Fails closed with a sanitized RouterError (502 vision_fallback_failed /
//     504 vision_fallback_timeout) before touching the target upstream.
//   - Emits/merges X-Model-Router-Loss whenever one or more images are
//     replaced with text descriptions.
//   - Never logs image bytes, base64 payloads, or prompt text.
package server

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
	"github.com/arhammahajan/router/internal/transport"
)

const (
	visionFallbackMaxConcurrency = 4
	maxDescriptorResponseBytes   = 4 * 1024 * 1024
)

var visionFallbackLoss = protocol.Loss{
	Field:  "vision_fallback",
	Reason: "images replaced with text descriptions",
	Action: "approximated",
}

// --- recursion guard ---

type visionDescriptorCtxKey struct{}

func withVisionDescriptorCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, visionDescriptorCtxKey{}, true)
}

func isVisionDescriptorCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(visionDescriptorCtxKey{}).(bool)
	return v
}

// --- bounded thread-safe LRU cache ---

type visionCacheEntry struct {
	key         string
	description string
}

type visionDescriptionCache struct {
	mu       sync.Mutex
	capacity int
	ll       *list.List
	items    map[string]*list.Element
}

func newVisionDescriptionCache(capacity int) *visionDescriptionCache {
	if capacity <= 0 {
		return nil
	}
	return &visionDescriptionCache{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[string]*list.Element, capacity),
	}
}

func visionCacheKey(descriptorModel, prompt, imageIdentity string) string {
	h := sha256.New()
	h.Write([]byte(prompt))
	h.Write([]byte{0})
	h.Write([]byte(imageIdentity))
	return descriptorModel + "\x00" + hex.EncodeToString(h.Sum(nil))
}

func (c *visionDescriptionCache) Get(key string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		return elem.Value.(*visionCacheEntry).description, true
	}
	return "", false
}

func (c *visionDescriptionCache) Set(key, description string) {
	if c == nil || description == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		elem.Value.(*visionCacheEntry).description = description
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(&visionCacheEntry{key: key, description: description})
	c.items[key] = elem
	for c.ll.Len() > c.capacity {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.ll.Remove(oldest)
		delete(c.items, oldest.Value.(*visionCacheEntry).key)
	}
}

// --- X-Model-Router-Loss merging writer ---

// visionLossResponseWriter wraps an http.ResponseWriter when vision fallback
// replaced one or more images in the request, ensuring X-Model-Router-Loss
// records visionFallbackLoss on 2xx responses while preserving any other
// losses set by native requestparams or translated bridges.
type visionLossResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func newVisionLossResponseWriter(w http.ResponseWriter) *visionLossResponseWriter {
	return &visionLossResponseWriter{ResponseWriter: w}
}

func (v *visionLossResponseWriter) WriteHeader(code int) {
	if v.wroteHeader {
		return
	}
	if isInterimStatus(code) {
		v.ResponseWriter.WriteHeader(code)
		return
	}
	v.wroteHeader = true
	if code >= 200 && code < 300 {
		mergeVisionFallbackLossHeader(v.Header())
	}
	v.ResponseWriter.WriteHeader(code)
}

func (v *visionLossResponseWriter) Write(p []byte) (int, error) {
	if !v.wroteHeader {
		v.WriteHeader(http.StatusOK)
	}
	return v.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController (Flush, SetWriteDeadline) and
// noteAttemptRouterError reach the underlying ResponseWriter.
func (v *visionLossResponseWriter) Unwrap() http.ResponseWriter {
	return v.ResponseWriter
}

func mergeVisionFallbackLossHeader(h http.Header) {
	existing := strings.TrimSpace(h.Get("X-Model-Router-Loss"))
	if existing == "" {
		h.Set("X-Model-Router-Loss", protocol.EncodeLosses([]protocol.Loss{visionFallbackLoss}))
		return
	}
	var losses []protocol.Loss
	if err := json.Unmarshal([]byte(existing), &losses); err != nil {
		// Defensive fallback if an upstream sent non-JSON loss header.
		h.Set("X-Model-Router-Loss", protocol.EncodeLosses([]protocol.Loss{visionFallbackLoss}))
		return
	}
	for _, l := range losses {
		if l.Field == visionFallbackLoss.Field && l.Reason == visionFallbackLoss.Reason {
			return
		}
	}
	losses = append(losses, visionFallbackLoss)
	h.Set("X-Model-Router-Loss", protocol.EncodeLosses(losses))
}

// --- in-process response recorder for internal descriptor dispatch ---

type internalResponseRecorder struct {
	hdr         http.Header
	status      int
	body        bytes.Buffer
	maxBytes    int64
	wroteHeader bool
}

func newInternalResponseRecorder(maxBytes int64) *internalResponseRecorder {
	if maxBytes <= 0 || maxBytes > maxDescriptorResponseBytes {
		maxBytes = maxDescriptorResponseBytes
	}
	return &internalResponseRecorder{
		hdr:      make(http.Header),
		maxBytes: maxBytes,
	}
}

func (r *internalResponseRecorder) Header() http.Header { return r.hdr }

func (r *internalResponseRecorder) WriteHeader(code int) {
	if r.wroteHeader || isInterimStatus(code) {
		return
	}
	r.wroteHeader = true
	r.status = code
}

func (r *internalResponseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	rem := r.maxBytes - int64(r.body.Len())
	if rem > 0 {
		if int64(len(p)) <= rem {
			_, _ = r.body.Write(p)
		} else {
			_, _ = r.body.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (r *internalResponseRecorder) Flush()                           {}
func (r *internalResponseRecorder) FlushError() error                { return nil }
func (r *internalResponseRecorder) SetWriteDeadline(time.Time) error { return nil }

// --- main preprocessing entry point ---

// applyVisionFallback optionally replaces image blocks in body with text
// descriptions produced by the configured descriptor model. When disabled,
// not triggered, or no images are present, it returns the original body slice
// untouched with applied=false.
func (s *Server) applyVisionFallback(
	ctx context.Context,
	ingress string,
	snap *router.Snapshot,
	model *config.Model,
	prov *config.Provider,
	body []byte,
) ([]byte, bool, *protocol.RouterError) {
	// Zero-overhead fast paths.
	if isVisionDescriptorCall(ctx) || model == nil || !model.HasVisionFallback() {
		return body, false, nil
	}
	vf := s.cfg.VisionFallback
	if vf == nil || strings.TrimSpace(vf.DescriptorModel) == "" {
		return body, false, nil
	}
	// Defense in depth: vision fallback is strictly lossy-only.
	if prov == nil || !prov.IsLossy() {
		return body, false, nil
	}
	if model.EffectiveVisionFallback() == config.VisionFallbackAuto {
		contract := snap.RequestCapability(model, prov)
		imgCap, ok := contract.Get("modalities.input.image")
		if !ok || !imgCap.IsFalse() {
			return body, false, nil
		}
	}

	plan, rerr := planVisionExtraction(ingress, body)
	if rerr != nil {
		return nil, false, rerr
	}
	if plan == nil || len(plan.images) == 0 {
		return body, false, nil
	}
	maxImages := vf.EffectiveMaxImages()
	if len(plan.images) > maxImages {
		return nil, false, &protocol.RouterError{
			Status: http.StatusBadRequest,
			Code:   protocol.CodeInvalidRequest,
			Msg:    fmt.Sprintf("Request contains %d images, exceeding vision_fallback.max_images (%d)", len(plan.images), maxImages),
		}
	}

	descriptions, rerr := s.describeImages(ctx, snap, vf, plan.images)
	if rerr != nil {
		return nil, false, rerr
	}
	rewritten, rerr := plan.apply(descriptions)
	if rerr != nil {
		return nil, false, rerr
	}
	return rewritten, true, nil
}

// --- image description execution (bounded concurrency + LRU cache) ---

func (s *Server) describeImages(
	parentCtx context.Context,
	snap *router.Snapshot,
	vf *config.VisionFallbackConfig,
	images []string,
) ([]string, *protocol.RouterError) {
	timeout := time.Duration(vf.EffectiveTimeout() * float64(time.Second))
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	descriptorModel := vf.DescriptorModel
	prompt := vf.EffectivePrompt()
	results := make([]string, len(images))

	if len(images) == 1 {
		desc, rerr := s.describeOneImage(ctx, snap, descriptorModel, prompt, images[0])
		if rerr != nil {
			return nil, rerr
		}
		results[0] = desc
		return results, nil
	}

	groupCtx, groupCancel := context.WithCancel(ctx)
	defer groupCancel()

	sem := make(chan struct{}, visionFallbackMaxConcurrency)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr *protocol.RouterError

	setErr := func(rerr *protocol.RouterError) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = rerr
			groupCancel()
		}
		errMu.Unlock()
	}

	for i, img := range images {
		wg.Add(1)
		go func(idx int, imageIdentity string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-groupCtx.Done():
				return
			}
			if groupCtx.Err() != nil {
				return
			}
			desc, rerr := s.describeOneImage(groupCtx, snap, descriptorModel, prompt, imageIdentity)
			if rerr != nil {
				setErr(rerr)
				return
			}
			results[idx] = desc
		}(i, img)
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, &protocol.RouterError{
			Status: http.StatusGatewayTimeout,
			Code:   protocol.CodeVisionFallbackTimeout,
			Msg:    "Vision fallback descriptor timed out before completing image description",
		}
	}
	if ctx.Err() != nil {
		return nil, &protocol.RouterError{
			Status: http.StatusBadGateway,
			Code:   protocol.CodeVisionFallbackFailed,
			Msg:    "Vision fallback descriptor canceled before completing image description",
		}
	}
	return results, nil
}

func (s *Server) describeOneImage(
	ctx context.Context,
	snap *router.Snapshot,
	descriptorModel string,
	prompt string,
	imageIdentity string,
) (string, *protocol.RouterError) {
	cacheKey := visionCacheKey(descriptorModel, prompt, imageIdentity)
	if cached, ok := s.visionCache.Get(cacheKey); ok {
		return cached, nil
	}

	reqBody, err := buildDescriptorChatRequest(descriptorModel, prompt, imageIdentity)
	if err != nil {
		return "", &protocol.RouterError{
			Status: http.StatusBadGateway,
			Code:   protocol.CodeVisionFallbackFailed,
			Msg:    "Vision fallback failed to encode descriptor request",
		}
	}

	status, respBody, resolveErr := s.dispatchInternalChat(ctx, snap, descriptorModel, reqBody)
	if resolveErr != nil {
		return "", &protocol.RouterError{
			Status: http.StatusBadGateway,
			Code:   protocol.CodeVisionFallbackFailed,
			Msg:    "Vision fallback descriptor model could not be resolved",
		}
	}
	if ctx.Err() == context.DeadlineExceeded || status == http.StatusGatewayTimeout {
		return "", &protocol.RouterError{
			Status: http.StatusGatewayTimeout,
			Code:   protocol.CodeVisionFallbackTimeout,
			Msg:    "Vision fallback descriptor timed out before completing image description",
		}
	}
	if status < 200 || status >= 300 {
		return "", &protocol.RouterError{
			Status: http.StatusBadGateway,
			Code:   protocol.CodeVisionFallbackFailed,
			Msg:    "Vision fallback descriptor failed to describe image",
		}
	}

	desc, ok := extractDescriptorText(respBody)
	if !ok {
		return "", &protocol.RouterError{
			Status: http.StatusBadGateway,
			Code:   protocol.CodeVisionFallbackFailed,
			Msg:    "Vision fallback descriptor returned an empty or invalid image description",
		}
	}

	s.visionCache.Set(cacheKey, desc)
	return desc, nil
}

// dispatchInternalChat executes a non-streaming Chat Completions request
// against descriptorModel on the same pinned Snapshot via an in-process
// recorder, isolated from the parent request's transport AttemptObserver and
// telemetry RequestProbe, and guarded against recursion.
func (s *Server) dispatchInternalChat(
	ctx context.Context,
	snap *router.Snapshot,
	descriptorModel string,
	chatBody []byte,
) (int, []byte, *protocol.RouterError) {
	descModel, descProv, resolveErr := resolveSnapshotModel(snap, config.DialectOpenAIChat, descriptorModel)
	if resolveErr != nil {
		return resolveErr.Status, nil, resolveErr
	}

	// Isolate transport attempt observation and telemetry probe from the parent
	// request while preserving cancellation and the clamped deadline.
	descCtx := withVisionDescriptorCall(ctx)
	descCtx = transport.WithAttemptObserver(descCtx, &transport.AttemptObserver{})
	descCtx = telemetry.WithProbe(descCtx, &telemetry.RequestProbe{})
	descCtx = context.WithValue(descCtx, telemetryOverrideCtxKey{}, (*telemetryOverride)(nil))

	req, err := http.NewRequestWithContext(descCtx, http.MethodPost, "/v1/chat/completions", nil)
	if err != nil {
		return http.StatusInternalServerError, nil, nil
	}
	req.Header.Set("Content-Type", "application/json")

	rec := newInternalResponseRecorder(s.cfg.Server.MaxBodyBytes)
	var w http.ResponseWriter = rec
	dest := descProv.ResolveDialect(config.DialectOpenAIChat, descModel.Dialect)
	start := time.Now()
	status := 0
	if s.tel != nil {
		var finishTelemetry func(int)
		w, req, finishTelemetry = s.beginTelemetry(w, req, config.DialectOpenAIChat, dest, telemetryModelID(descModel), descriptorModel, descProv, false, "", "", start)
		defer func() { finishTelemetry(status) }()
	}

	cleanHdr := req.Header
	if !descModel.HasFallbackConfig() {
		status = s.dispatchChatTarget(w, req, descModel, descProv, chatBody, cleanHdr, "", snap)
	} else {
		stickySess := router.StickySession(descProv, cleanHdr, chatBody, router.NoCompatFallback())
		status = s.runWithFallback(w, req, config.DialectOpenAIChat, snap, descModel, descProv, stickySess,
			func(aw http.ResponseWriter, r2 *http.Request, m *config.Model, p *config.Provider) int {
				return s.dispatchChatTarget(aw, r2, m, p, chatBody, cleanHdr, "", snap)
			})
	}
	if rec.status != 0 {
		status = rec.status
	}
	return status, rec.body.Bytes(), nil
}

func buildDescriptorChatRequest(model, prompt, imageURL string) ([]byte, error) {
	payload := map[string]any{
		"model":  model,
		"stream": false,
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": imageURL,
						},
					},
					map[string]any{
						"type": "text",
						"text": prompt,
					},
				},
			},
		},
	}
	return marshalNoEscapeHTML(payload)
}

func extractDescriptorText(respBody []byte) (string, bool) {
	var parsed struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", false
	}
	raw := bytes.TrimSpace(parsed.Choices[0].Message.Content)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		s = strings.TrimSpace(s)
		return s, s != ""
	}
	if raw[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &parts); err != nil {
			return "", false
		}
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(strings.TrimSpace(p.Text))
			}
		}
		s := strings.TrimSpace(b.String())
		return s, s != ""
	}
	return "", false
}

// --- dialect-specific RawMessage extraction & in-place replacement ---

type visionExtractionPlan struct {
	images []string
	apply  func(descriptions []string) ([]byte, *protocol.RouterError)
}

func planVisionExtraction(ingress string, body []byte) (*visionExtractionPlan, *protocol.RouterError) {
	switch ingress {
	case config.DialectOpenAIChat:
		return planChatVisionExtraction(body)
	case config.DialectOpenAIResponses:
		return planResponsesVisionExtraction(body)
	case config.DialectAnthropic:
		return planAnthropicVisionExtraction(body)
	case config.DialectGemini:
		return planGeminiVisionExtraction(body)
	default:
		return nil, nil
	}
}

func formatImageDescription(desc string) string {
	return "[Image Description: " + desc + "]"
}

func marshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func isJSONArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

// 1. OpenAI Chat: messages[].content[] blocks with type == "image_url"

func planChatVisionExtraction(body []byte) (*visionExtractionPlan, *protocol.RouterError) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil
	}
	rawMsgs, ok := root["messages"]
	if !ok || !isJSONArray(rawMsgs) {
		return nil, nil
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil {
		return nil, nil
	}

	type chatSlot struct {
		msgIdx   int
		blockIdx int
	}
	type parsedMsg struct {
		obj    map[string]json.RawMessage
		blocks []json.RawMessage
	}

	var images []string
	var slots []chatSlot
	parsedMsgs := map[int]*parsedMsg{}

	for mi, rawMsg := range msgs {
		var mObj map[string]json.RawMessage
		if err := json.Unmarshal(rawMsg, &mObj); err != nil {
			continue
		}
		rawContent, ok := mObj["content"]
		if !ok || !isJSONArray(rawContent) {
			continue
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal(rawContent, &blocks); err != nil {
			continue
		}
		for bi, rawBlock := range blocks {
			var probe struct {
				Type     string `json:"type"`
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			}
			if err := json.Unmarshal(rawBlock, &probe); err != nil || probe.Type != "image_url" {
				continue
			}
			if probe.ImageURL == nil || strings.TrimSpace(probe.ImageURL.URL) == "" {
				return nil, &protocol.RouterError{
					Status: http.StatusBadRequest,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "image_url content block is missing a non-empty url",
				}
			}
			if _, exists := parsedMsgs[mi]; !exists {
				parsedMsgs[mi] = &parsedMsg{obj: mObj, blocks: blocks}
			}
			images = append(images, strings.TrimSpace(probe.ImageURL.URL))
			slots = append(slots, chatSlot{msgIdx: mi, blockIdx: bi})
		}
	}
	if len(images) == 0 {
		return nil, nil
	}
	return &visionExtractionPlan{
		images: images,
		apply: func(descriptions []string) ([]byte, *protocol.RouterError) {
			for i, slot := range slots {
				replacement, err := marshalNoEscapeHTML(map[string]string{
					"type": "text",
					"text": formatImageDescription(descriptions[i]),
				})
				if err != nil {
					return nil, encodeErr()
				}
				parsedMsgs[slot.msgIdx].blocks[slot.blockIdx] = replacement
			}
			for mi, pm := range parsedMsgs {
				rawBlocks, err := marshalNoEscapeHTML(pm.blocks)
				if err != nil {
					return nil, encodeErr()
				}
				pm.obj["content"] = rawBlocks
				rawMsg, err := marshalNoEscapeHTML(pm.obj)
				if err != nil {
					return nil, encodeErr()
				}
				msgs[mi] = rawMsg
			}
			rawMsgsOut, err := marshalNoEscapeHTML(msgs)
			if err != nil {
				return nil, encodeErr()
			}
			root["messages"] = rawMsgsOut
			out, err := marshalNoEscapeHTML(root)
			if err != nil {
				return nil, encodeErr()
			}
			return out, nil
		},
	}, nil
}

// 2. OpenAI Responses: input[].content[] (and function_call_output input[].output[])
// blocks with type == "input_image"

func planResponsesVisionExtraction(body []byte) (*visionExtractionPlan, *protocol.RouterError) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil
	}
	rawInput, ok := root["input"]
	if !ok || !isJSONArray(rawInput) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawInput, &items); err != nil {
		return nil, nil
	}

	type respSlot struct {
		itemIdx  int
		field    string // "content" or "output"
		blockIdx int
	}
	type parsedItem struct {
		obj    map[string]json.RawMessage
		arrays map[string][]json.RawMessage
	}

	var images []string
	var slots []respSlot
	parsedItems := map[int]*parsedItem{}

	inspectField := func(ii int, itemObj map[string]json.RawMessage, field string) *protocol.RouterError {
		rawArr, ok := itemObj[field]
		if !ok || !isJSONArray(rawArr) {
			return nil
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal(rawArr, &blocks); err != nil {
			return nil
		}
		for bi, rawBlock := range blocks {
			var probe struct {
				Type     string `json:"type"`
				ImageURL string `json:"image_url"`
				FileID   string `json:"file_id"`
			}
			if err := json.Unmarshal(rawBlock, &probe); err != nil || probe.Type != "input_image" {
				continue
			}
			url := strings.TrimSpace(probe.ImageURL)
			if url == "" {
				if strings.TrimSpace(probe.FileID) != "" {
					return &protocol.RouterError{
						Status: http.StatusBadRequest,
						Code:   protocol.CodeInvalidRequest,
						Msg:    "vision_fallback cannot describe Responses input_image referencing file_id without image_url",
					}
				}
				return &protocol.RouterError{
					Status: http.StatusBadRequest,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "Responses input_image block is missing a non-empty image_url",
				}
			}
			pi, exists := parsedItems[ii]
			if !exists {
				pi = &parsedItem{obj: itemObj, arrays: map[string][]json.RawMessage{}}
				parsedItems[ii] = pi
			}
			if _, hasField := pi.arrays[field]; !hasField {
				pi.arrays[field] = blocks
			}
			images = append(images, url)
			slots = append(slots, respSlot{itemIdx: ii, field: field, blockIdx: bi})
		}
		return nil
	}

	for ii, rawItem := range items {
		var itemObj map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &itemObj); err != nil {
			continue
		}
		if rerr := inspectField(ii, itemObj, "content"); rerr != nil {
			return nil, rerr
		}
		if rerr := inspectField(ii, itemObj, "output"); rerr != nil {
			return nil, rerr
		}
	}
	if len(images) == 0 {
		return nil, nil
	}
	return &visionExtractionPlan{
		images: images,
		apply: func(descriptions []string) ([]byte, *protocol.RouterError) {
			for i, slot := range slots {
				replacement, err := marshalNoEscapeHTML(map[string]string{
					"type": "input_text",
					"text": formatImageDescription(descriptions[i]),
				})
				if err != nil {
					return nil, encodeErr()
				}
				parsedItems[slot.itemIdx].arrays[slot.field][slot.blockIdx] = replacement
			}
			for ii, pi := range parsedItems {
				for field, blocks := range pi.arrays {
					rawBlocks, err := marshalNoEscapeHTML(blocks)
					if err != nil {
						return nil, encodeErr()
					}
					pi.obj[field] = rawBlocks
				}
				rawItem, err := marshalNoEscapeHTML(pi.obj)
				if err != nil {
					return nil, encodeErr()
				}
				items[ii] = rawItem
			}
			rawItemsOut, err := marshalNoEscapeHTML(items)
			if err != nil {
				return nil, encodeErr()
			}
			root["input"] = rawItemsOut
			out, err := marshalNoEscapeHTML(root)
			if err != nil {
				return nil, encodeErr()
			}
			return out, nil
		},
	}, nil
}

// 3. Anthropic Messages: messages[].content[] (and nested tool_result.content[])
// blocks with type == "image" and source.type == "base64" | "url"

func extractAnthropicImageURL(rawBlock json.RawMessage) (string, bool, *protocol.RouterError) {
	var probe struct {
		Type   string `json:"type"`
		Source *struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if err := json.Unmarshal(rawBlock, &probe); err != nil || probe.Type != "image" {
		return "", false, nil
	}
	if probe.Source == nil {
		return "", true, &protocol.RouterError{
			Status: http.StatusBadRequest,
			Code:   protocol.CodeInvalidRequest,
			Msg:    "Anthropic image block is missing source",
		}
	}
	switch probe.Source.Type {
	case "base64":
		mt := strings.TrimSpace(probe.Source.MediaType)
		data := strings.TrimSpace(probe.Source.Data)
		if mt == "" || data == "" {
			return "", true, &protocol.RouterError{
				Status: http.StatusBadRequest,
				Code:   protocol.CodeInvalidRequest,
				Msg:    "Anthropic base64 image block requires non-empty media_type and data",
			}
		}
		return "data:" + mt + ";base64," + data, true, nil
	case "url":
		u := strings.TrimSpace(probe.Source.URL)
		if u == "" {
			return "", true, &protocol.RouterError{
				Status: http.StatusBadRequest,
				Code:   protocol.CodeInvalidRequest,
				Msg:    "Anthropic url image block requires a non-empty url",
			}
		}
		return u, true, nil
	default:
		return "", true, &protocol.RouterError{
			Status: http.StatusBadRequest,
			Code:   protocol.CodeInvalidRequest,
			Msg:    "vision_fallback only supports Anthropic image blocks with source.type \"base64\" or \"url\"",
		}
	}
}

func planAnthropicVisionExtraction(body []byte) (*visionExtractionPlan, *protocol.RouterError) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil
	}
	rawMsgs, ok := root["messages"]
	if !ok || !isJSONArray(rawMsgs) {
		return nil, nil
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil {
		return nil, nil
	}

	type anthSlot struct {
		msgIdx    int
		blockIdx  int
		nestedIdx int // -1 for direct block, >=0 for tool_result.content[nestedIdx]
	}
	type parsedToolResult struct {
		obj    map[string]json.RawMessage
		blocks []json.RawMessage
	}
	type parsedMsg struct {
		obj         map[string]json.RawMessage
		blocks      []json.RawMessage
		toolResults map[int]*parsedToolResult
	}

	var images []string
	var slots []anthSlot
	parsedMsgs := map[int]*parsedMsg{}

	ensureMsg := func(mi int, mObj map[string]json.RawMessage, blocks []json.RawMessage) *parsedMsg {
		pm, ok := parsedMsgs[mi]
		if !ok {
			pm = &parsedMsg{obj: mObj, blocks: blocks, toolResults: map[int]*parsedToolResult{}}
			parsedMsgs[mi] = pm
		}
		return pm
	}

	for mi, rawMsg := range msgs {
		var mObj map[string]json.RawMessage
		if err := json.Unmarshal(rawMsg, &mObj); err != nil {
			continue
		}
		rawContent, ok := mObj["content"]
		if !ok || !isJSONArray(rawContent) {
			continue
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal(rawContent, &blocks); err != nil {
			continue
		}
		for bi, rawBlock := range blocks {
			url, isImg, rerr := extractAnthropicImageURL(rawBlock)
			if rerr != nil {
				return nil, rerr
			}
			if isImg {
				ensureMsg(mi, mObj, blocks)
				images = append(images, url)
				slots = append(slots, anthSlot{msgIdx: mi, blockIdx: bi, nestedIdx: -1})
				continue
			}
			// Also inspect nested tool_result.content[] blocks.
			var trProbe struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(rawBlock, &trProbe); err != nil || trProbe.Type != "tool_result" {
				continue
			}
			var trObj map[string]json.RawMessage
			if err := json.Unmarshal(rawBlock, &trObj); err != nil {
				continue
			}
			rawTRContent, ok := trObj["content"]
			if !ok || !isJSONArray(rawTRContent) {
				continue
			}
			var trBlocks []json.RawMessage
			if err := json.Unmarshal(rawTRContent, &trBlocks); err != nil {
				continue
			}
			for ni, rawNested := range trBlocks {
				nurl, nIsImg, nrerr := extractAnthropicImageURL(rawNested)
				if nrerr != nil {
					return nil, nrerr
				}
				if !nIsImg {
					continue
				}
				pm := ensureMsg(mi, mObj, blocks)
				if _, exists := pm.toolResults[bi]; !exists {
					pm.toolResults[bi] = &parsedToolResult{obj: trObj, blocks: trBlocks}
				}
				images = append(images, nurl)
				slots = append(slots, anthSlot{msgIdx: mi, blockIdx: bi, nestedIdx: ni})
			}
		}
	}
	if len(images) == 0 {
		return nil, nil
	}
	return &visionExtractionPlan{
		images: images,
		apply: func(descriptions []string) ([]byte, *protocol.RouterError) {
			for i, slot := range slots {
				replacement, err := marshalNoEscapeHTML(map[string]string{
					"type": "text",
					"text": formatImageDescription(descriptions[i]),
				})
				if err != nil {
					return nil, encodeErr()
				}
				pm := parsedMsgs[slot.msgIdx]
				if slot.nestedIdx < 0 {
					pm.blocks[slot.blockIdx] = replacement
				} else {
					pm.toolResults[slot.blockIdx].blocks[slot.nestedIdx] = replacement
				}
			}
			for mi, pm := range parsedMsgs {
				for bi, tr := range pm.toolResults {
					rawTRBlocks, err := marshalNoEscapeHTML(tr.blocks)
					if err != nil {
						return nil, encodeErr()
					}
					tr.obj["content"] = rawTRBlocks
					rawTR, err := marshalNoEscapeHTML(tr.obj)
					if err != nil {
						return nil, encodeErr()
					}
					pm.blocks[bi] = rawTR
				}
				rawBlocks, err := marshalNoEscapeHTML(pm.blocks)
				if err != nil {
					return nil, encodeErr()
				}
				pm.obj["content"] = rawBlocks
				rawMsg, err := marshalNoEscapeHTML(pm.obj)
				if err != nil {
					return nil, encodeErr()
				}
				msgs[mi] = rawMsg
			}
			rawMsgsOut, err := marshalNoEscapeHTML(msgs)
			if err != nil {
				return nil, encodeErr()
			}
			root["messages"] = rawMsgsOut
			out, err := marshalNoEscapeHTML(root)
			if err != nil {
				return nil, encodeErr()
			}
			return out, nil
		},
	}, nil
}

// 4. Gemini: contents[].parts[] blocks with inlineData whose mimeType starts with "image/"

func planGeminiVisionExtraction(body []byte) (*visionExtractionPlan, *protocol.RouterError) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil
	}
	rawContents, ok := root["contents"]
	if !ok || !isJSONArray(rawContents) {
		return nil, nil
	}
	var contents []json.RawMessage
	if err := json.Unmarshal(rawContents, &contents); err != nil {
		return nil, nil
	}

	type geminiSlot struct {
		contentIdx int
		partIdx    int
	}
	type parsedContent struct {
		obj   map[string]json.RawMessage
		parts []json.RawMessage
	}

	var images []string
	var slots []geminiSlot
	parsedContents := map[int]*parsedContent{}

	for ci, rawContent := range contents {
		var cObj map[string]json.RawMessage
		if err := json.Unmarshal(rawContent, &cObj); err != nil {
			continue
		}
		rawParts, ok := cObj["parts"]
		if !ok || !isJSONArray(rawParts) {
			continue
		}
		var parts []json.RawMessage
		if err := json.Unmarshal(rawParts, &parts); err != nil {
			continue
		}
		for pi, rawPart := range parts {
			var probe struct {
				InlineData *struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			}
			if err := json.Unmarshal(rawPart, &probe); err != nil || probe.InlineData == nil {
				continue
			}
			mime := strings.TrimSpace(probe.InlineData.MimeType)
			if !strings.HasPrefix(strings.ToLower(mime), "image/") {
				continue
			}
			data := strings.TrimSpace(probe.InlineData.Data)
			if data == "" {
				return nil, &protocol.RouterError{
					Status: http.StatusBadRequest,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "Gemini inlineData image part is missing base64 data",
				}
			}
			if _, exists := parsedContents[ci]; !exists {
				parsedContents[ci] = &parsedContent{obj: cObj, parts: parts}
			}
			images = append(images, "data:"+mime+";base64,"+data)
			slots = append(slots, geminiSlot{contentIdx: ci, partIdx: pi})
		}
	}
	if len(images) == 0 {
		return nil, nil
	}
	return &visionExtractionPlan{
		images: images,
		apply: func(descriptions []string) ([]byte, *protocol.RouterError) {
			for i, slot := range slots {
				replacement, err := marshalNoEscapeHTML(map[string]string{
					"text": formatImageDescription(descriptions[i]),
				})
				if err != nil {
					return nil, encodeErr()
				}
				parsedContents[slot.contentIdx].parts[slot.partIdx] = replacement
			}
			for ci, pc := range parsedContents {
				rawParts, err := marshalNoEscapeHTML(pc.parts)
				if err != nil {
					return nil, encodeErr()
				}
				pc.obj["parts"] = rawParts
				rawContent, err := marshalNoEscapeHTML(pc.obj)
				if err != nil {
					return nil, encodeErr()
				}
				contents[ci] = rawContent
			}
			rawContentsOut, err := marshalNoEscapeHTML(contents)
			if err != nil {
				return nil, encodeErr()
			}
			root["contents"] = rawContentsOut
			out, err := marshalNoEscapeHTML(root)
			if err != nil {
				return nil, encodeErr()
			}
			return out, nil
		},
	}, nil
}

func encodeErr() *protocol.RouterError {
	return &protocol.RouterError{
		Status: http.StatusInternalServerError,
		Code:   "encoding_error",
		Msg:    "failed to encode vision fallback request",
	}
}
