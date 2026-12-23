package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/searxng"
	"github.com/arhammahajan/router/internal/telemetry"
	"github.com/arhammahajan/router/internal/transport"
)

// maybeServeResponsesSearch runs the opt-in search substitution vertical when
// the request carries the exact web_search_preview tool on a bound lossy
// Chat route. It returns handled=false when the request is not a search
// request, letting the caller fall through to the ordinary bridge.
func (s *Server) maybeServeResponsesSearch(w http.ResponseWriter, r *http.Request, p *config.Provider, model *config.Model, body []byte, sess router.Session, snap *router.Snapshot) (bool, int) {
	if !protocol.ContainsWebSearchPreview(body) {
		return false, 0
	}
	lim := protocol.DefaultLimits()
	// Wrong-route and unbound routes refuse before I/O with no backend or
	// upstream calls. Bindings name only enabled canonical lossy Chat
	// routes; aliases resolve through the canonical model.
	binding, backend, ok := s.cfg.SearchBindingFor(model.Name)
	if s.cfg.Search == nil || !ok || binding == nil || backend == nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, protocol.RouterError{Status: 400,
			Code: protocol.CodeInvalidGeneration,
			Msg:  "web_search_preview requires an opt-in binding for this route"})
		return true, 400
	}
	plan, gen, losses, rerr := protocol.DecodeSearchAdmission(body, lim)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	dest := p.ResolveDialect(config.DialectOpenAIResponses, model.Dialect)
	if rerr := refuseUnobservedReasoning(gen, p, dest); rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	planned, kept, report, rerr := planGeneration(gen, losses, p, model, dest, snap)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	observeRequestParams(r.Context(), report)
	loss := newLossReport(kept)
	// The client sees the web_search_preview tool it sent, not the function
	// that stands in for it upstream.
	client := &responsesClient{model: model.Name,
		tools: json.RawMessage(`[{"type":"web_search_preview"}]`), choice: json.RawMessage(`"auto"`)}
	defer loss.trailer(w)
	url, rerr := transport.GenerationEndpoint(p, dest)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	headers := transport.OutboundHeaders(r.Header, p, config.DialectOpenAIResponses, dest, sess.ID, sess.Has)

	applyOpenAIPromptCacheKey(r.Context(), gen, p, model, sess, snap)
	first := *gen
	first.Stream = false
	upstreamBody1, rerr := protocol.EncodeChatRequest(&first, planned, model.Upstream)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	res1, rerr := s.up.Do(r.Context(), p, s.cfg.Retry, url, headers, upstreamBody1, false, s.cfg.Server.MaxBodyBytes)
	if rerr != nil {
		if res1 != nil && res1.Failed {
			forwardRetryHints(w, res1.Header)
			rerr = upstreamErrorDetail(res1)
		}
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	if res1.Stream != nil {
		res1.Stream.Close()
		res1.Stream = nil
	}
	if p.IsLossy() {
		loss.relax(dest, res1, lim)
	}
	resp1, rerr := protocol.DecodeChatResponseWithPolicy(res1.Body, lim, p.IsLossy())
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	query, call, qerr := protocol.ExtractSearchQuery(resp1, plan.FuncName, lim)
	if qerr != nil {
		// Ordinary model text returns without a search: one model round,
		// source echo, public model, loss header, no web_search_call.
		if isSearchNoCall(resp1) {
			if rerr := protocol.CheckSearchOutputBudget(resp1.Usage, gen.MaxTokens); rerr != nil {
				s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
				return true, rerr.Status
			}
			if gen.Stream {
				// Streaming no-call renders the already-decoded complete
				// typed first answer via typed events through the
				// existing lifecycle/Responses encoder. No fabricated
				// upstream SSE and no second model call.
				return true, s.streamSearchNoCall(w, r, resp1, client, loss, res1.Header)
			}
			translated, rerr := protocol.EncodeResponsesResponse(resp1, model.Name)
			if rerr != nil {
				s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
				return true, rerr.Status
			}
			return true, s.writeTranslated(w, client, translated, loss, res1.Header)
		}
		s.writeIngressError(w, config.DialectOpenAIResponses, *qerr)
		return true, qerr.Status
	}

	// Budget: subtract authoritative first-round output usage.
	var contMax *int
	if gen.MaxTokens != nil {
		if resp1.Usage.Completion == nil {
			s.writeIngressError(w, config.DialectOpenAIResponses, protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream returned invalid usage accounting"})
			return true, 502
		}
		remaining, rerr := protocol.SubtractBudget(*gen.MaxTokens, *resp1.Usage.Completion)
		if rerr != nil {
			s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
			return true, rerr.Status
		}
		contMax = &remaining
	}

	// One bound backend call under the same request context. The original
	// call ID is preserved. No query/snippets travel to logs.
	sc, err := searxng.NewClient(backend.Endpoint, backend.Headers)
	if err != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode downstream request"})
		return true, 500
	}
	defer sc.CloseIdleConnections()
	sraw, serr := sc.Search(r.Context(), searxng.Request{Query: query, Count: backend.Count})
	if serr != nil {
		if ctxErr := r.Context().Err(); ctxErr == context.DeadlineExceeded {
			s.writeIngressError(w, config.DialectOpenAIResponses, protocol.RouterError{Status: 504,
				Code: "request_deadline_exceeded",
				Msg:  "Overall upstream request deadline exceeded; generation may have been accepted and billed."})
			return true, 504
		}
		s.writeIngressError(w, config.DialectOpenAIResponses, protocol.RouterError{Status: 502,
			Code: protocol.CodeUpstreamBad, Msg: "Search backend failed"})
		return true, 502
	}
	views := make([]protocol.SearchResultView, 0, len(sraw))
	for i, sr := range sraw {
		views = append(views, protocol.SearchResultView{
			Label:   searchLabel(i),
			Title:   sr.Title,
			URL:     sr.URL,
			Snippet: sr.Snippet,
		})
	}
	toolContent, views := protocol.BuildSearchToolContent(views, lim)

	trace := protocol.ResponsesSearchTrace{Query: query, Results: views, IncludeSources: plan.IncludeSources}
	// Continuation: original assistant call plus its bounded tool result.
	// Same provider credential/session/endpoint; further calls disabled.
	gen2 := &protocol.Generation{
		Model:             gen.Model,
		Stream:            gen.Stream,
		Messages:          appendSearchContinuationMessages(gen.Messages, call, toolContent),
		Tools:             []protocol.ToolDef{protocol.SearchContinuationTool()},
		HasTools:          true,
		Choice:            &protocol.ToolChoice{Mode: "none"},
		MaxTokens:         contMax,
		Temperature:       gen.Temperature,
		TopP:              gen.TopP,
		ParallelToolCalls: gen.ParallelToolCalls,
		Reasoning:         gen.Reasoning,
		PromptCacheKey:    gen.PromptCacheKey,
	}
	upstreamBody2, rerr := protocol.EncodeChatRequest(gen2, planned, model.Upstream)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	// The result bytes are retained in upstreamBody2 for transport retries,
	// which cannot rerun the search.
	if gen.Stream {
		// Streaming continuation: one generation slot and the same request
		// context cover search and both model rounds; same credential,
		// session, endpoint and upstream model. Retries resend retained
		// continuation bytes only.
		res2, rerr := s.up.Do(r.Context(), p, s.cfg.Retry, url, headers, upstreamBody2, true, s.cfg.Server.MaxBodyBytes)
		if rerr != nil {
			if res2 != nil && res2.Failed {
				forwardRetryHints(w, res2.Header)
				rerr = upstreamErrorDetail(res2)
			}
			s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
			return true, rerr.Status
		}
		if p.IsLossy() {
			loss.relax(dest, res2, lim)
		}
		enc := protocol.NewResponsesEventEncoder(model.Name, lim)
		enc.SetSearchPrelude(trace, resp1.Usage, gen.MaxTokens)
		return true, s.copyTranslatedStream(w, r, res2.Stream, res2.Header, client, loss,
			func(c *streamCopy) *protocol.RouterError {
				frames := protocol.NewSSEFrameReader(c.src, lim)
				dec := protocol.NewChatStreamDecoderWithPolicy(lim, p.IsLossy())
				dec.SetStripLlamaSwapLoadingState(p.Kind == provider.KindLlamaSwap)
				return protocol.TranslateStream(frames, dec, enc, c.dst, c.flush, lim, protocol.DialectChat)
			})
	}
	res2, rerr := s.up.Do(r.Context(), p, s.cfg.Retry, url, headers, upstreamBody2, false, s.cfg.Server.MaxBodyBytes)
	if rerr != nil {
		if res2 != nil && res2.Failed {
			forwardRetryHints(w, res2.Header)
			rerr = upstreamErrorDetail(res2)
		}
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	if res2.Stream != nil {
		res2.Stream.Close()
		res2.Stream = nil
	}
	if p.IsLossy() {
		loss.relax(dest, res2, lim)
	}
	resp2, rerr := protocol.DecodeChatResponseWithPolicy(res2.Body, lim, p.IsLossy())
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	if resp2.MalformedTools > 0 || hasSearchFinalCalls(resp2) || resp2.Finish.Kind == protocol.FinishToolCalls {
		s.writeIngressError(w, config.DialectOpenAIResponses, protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream returned an invalid response"})
		return true, 502
	}
	agg, rerr := protocol.AddSearchUsage(resp1.Usage, resp2.Usage)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	if rerr := protocol.CheckSearchOutputBudget(agg, gen.MaxTokens); rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	respFinal := resp2
	respFinal.Usage = agg
	translated, rerr := protocol.EncodeResponsesSearchResponse(respFinal, model.Name, trace)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return true, rerr.Status
	}
	return true, s.writeTranslated(w, client, translated, loss, res2.Header)
}

// streamSearchNoCall streams the already decoded first answer through the
// ordinary encoder and stream copy, without a second model call.
func (s *Server) streamSearchNoCall(w http.ResponseWriter, r *http.Request, resp protocol.Response, client *responsesClient, loss *lossReport, upstream http.Header) int {
	return s.copyTranslatedStream(w, r, http.NoBody, upstream, client, loss, func(c *streamCopy) *protocol.RouterError {
		events := []protocol.ResponseEvent{protocol.ResponseStart{
			ID: resp.ID, Model: resp.Model, Source: protocol.DialectChat,
			IDOrigin: resp.IDOrigin, ModelOrigin: resp.ModelOrigin,
		}}
		text := func(id protocol.ItemID, kind protocol.BlockKind, text string) {
			events = append(events, protocol.BlockOpen{Item: id, Kind: kind},
				protocol.TextFragment{Item: id, Text: text}, protocol.BlockClose{Item: id})
		}
		for _, it := range resp.Items {
			switch v := it.(type) {
			case protocol.TextItem:
				text(protocol.ItemID(v.ID), protocol.BlockText, v.Text)
			case protocol.RefusalItem:
				text(protocol.ItemID(v.ID), protocol.BlockRefusal, v.Text)
			default:
				return &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream returned an invalid response"}
			}
		}
		events = append(events, protocol.UsageEvent{Usage: resp.Usage}, protocol.CompletionEvent{Finish: resp.Finish})

		lim := protocol.DefaultLimits()
		enc := protocol.NewResponsesEventEncoder(client.model, lim)
		lifecycle := protocol.NewResponseLifecycle(lim, protocol.DialectChat)
		abort := func(rerr *protocol.RouterError) *protocol.RouterError {
			if enc.Committed() {
				enc.Abort(c.dst, c.flush)
			}
			return rerr
		}
		for _, ev := range events {
			if rerr := lifecycle.Observe(ev); rerr != nil {
				return abort(rerr)
			}
			if lifecycle.Failed() {
				return abort(lifecycle.Failure())
			}
			if eerr := enc.Encode(c.dst, c.flush, ev); eerr != nil {
				if eerr.WriteFailed {
					return eerr.Err
				}
				return abort(eerr.Err)
			}
		}
		observeStreamUsageProbe(telemetry.ProbeFromContext(r.Context()), resp.Usage)
		return nil
	})
}

func isSearchNoCall(resp protocol.Response) bool {
	if resp.MalformedTools > 0 {
		return false
	}
	for _, it := range resp.Items {
		switch it.(type) {
		case protocol.ToolCallItem, protocol.CustomCallItem:
			return false
		}
	}
	switch resp.Finish.Kind {
	case protocol.FinishStop, protocol.FinishLength, protocol.FinishContentFilter:
		return true
	default:
		return false
	}
}

func hasSearchFinalCalls(resp protocol.Response) bool {
	for _, it := range resp.Items {
		switch it.(type) {
		case protocol.ToolCallItem, protocol.CustomCallItem:
			return true
		}
	}
	return false
}

func searchLabel(i int) string {
	return "[S" + strconv.Itoa(i+1) + "]"
}

func appendSearchContinuationMessages(base []protocol.Message, call protocol.ToolCallItem, toolContent string) []protocol.Message {
	out := append([]protocol.Message(nil), base...)
	out = append(out, protocol.Message{
		Role: protocol.RoleAssistant,
		ToolCalls: []protocol.ToolCall{{
			ID:        string(call.CallID),
			Name:      call.Name,
			Arguments: call.Arguments,
		}},
	})
	out = append(out, protocol.Message{
		Role:    protocol.RoleTool,
		Results: []protocol.ToolResult{{CallID: string(call.CallID), Content: toolContent}},
	})
	return out
}
