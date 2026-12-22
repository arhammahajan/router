package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
)

var updateAgentgatewayExpectations = flag.Bool("update", false, "regenerate internal/protocol/testdata/agentgateway/expectations.json")

const (
	agCorpusDir          = "testdata/agentgateway"
	agExpectationsPath   = "testdata/agentgateway/expectations.json"
	agTestUpstreamModel  = "test-upstream-model"
	agTestPublicModel    = "test-public-model"
	agUpstreamCommitHash = "a0979709c08b4ff96189133945c02fb0b03e8c35"
)

// agExpectationsFile is the checked-in source of truth for how router handles
// every vendored agentgateway request, buffered response, and streaming fixture.
type agExpectationsFile struct {
	UpstreamCommit string                          `json:"upstream_commit"`
	Requests       map[string]agRequestExpectation `json:"requests"`
	Responses      map[string]agOutcomeExpectation `json:"responses"`
	Streams        map[string]agOutcomeExpectation `json:"streams"`
}

type agRequestExpectation struct {
	Strict    string   `json:"strict"`
	Lossy     string   `json:"lossy"`
	Losses    []string `json:"losses,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	AGCompare string   `json:"ag_compare,omitempty"`
	AGDiffs   []string `json:"ag_diffs,omitempty"`
}

type agOutcomeExpectation struct {
	Strict    string   `json:"strict"`
	Lossy     string   `json:"lossy"`
	Reason    string   `json:"reason,omitempty"`
	AGCompare string   `json:"ag_compare,omitempty"`
	AGDiffs   []string `json:"ag_diffs,omitempty"`
}

// TestAgentgatewayCorpus exercises every vendored agentgateway fixture across
// router's request decoders/encoders, buffered response translators, and
// streaming translators under both strict and lossy compatibility policies.
func TestAgentgatewayCorpus(t *testing.T) {
	got := agExpectationsFile{
		UpstreamCommit: agUpstreamCommitHash,
		Requests:       make(map[string]agRequestExpectation),
		Responses:      make(map[string]agOutcomeExpectation),
		Streams:        make(map[string]agOutcomeExpectation),
	}

	var existing agExpectationsFile
	if raw, err := os.ReadFile(agExpectationsPath); err == nil {
		if err := json.Unmarshal(raw, &existing); err != nil && !*updateAgentgatewayExpectations {
			t.Fatalf("unmarshal %s: %v", agExpectationsPath, err)
		}
	} else if !*updateAgentgatewayExpectations {
		t.Fatalf("read %s: %v (run with -update to generate)", agExpectationsPath, err)
	}

	t.Run("Requests", func(t *testing.T) {
		agRunRequestCorpus(t, got.Requests)
	})
	t.Run("Responses", func(t *testing.T) {
		agRunResponseCorpus(t, got.Responses)
	})
	t.Run("Streams", func(t *testing.T) {
		agRunStreamCorpus(t, got.Streams)
	})
	t.Run("CountTokensResponse", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(agCorpusDir, "response/anthropic/count_tokens.json"))
		if err != nil {
			t.Fatalf("read count_tokens.json: %v", err)
		}
		var obj struct {
			InputTokens int64 `json:"input_tokens"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("parse count_tokens.json: %v", err)
		}
		if obj.InputTokens != 42 {
			t.Fatalf("expected input_tokens=42, got %d", obj.InputTokens)
		}
	})

	if *updateAgentgatewayExpectations {
		out, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatalf("marshal expectations: %v", err)
		}
		out = append(out, '\n')
		if err := os.WriteFile(agExpectationsPath, out, 0o644); err != nil {
			t.Fatalf("write %s: %v", agExpectationsPath, err)
		}
		t.Logf("updated %s (%d request pairs, %d response pairs, %d stream pairs)",
			agExpectationsPath, len(got.Requests), len(got.Responses), len(got.Streams))
		return
	}

	agAssertRequestMapMatch(t, existing.Requests, got.Requests)
	agAssertOutcomeMapMatch(t, "responses", existing.Responses, got.Responses)
	agAssertOutcomeMapMatch(t, "streams", existing.Streams, got.Streams)
}

func agAssertRequestMapMatch(t *testing.T, want, got map[string]agRequestExpectation) {
	t.Helper()
	allKeys := agUnionKeys(want, got)
	for _, k := range allKeys {
		w, okW := want[k]
		g, okG := got[k]
		if !okW {
			t.Errorf("requests[%s]: unexpected new entry (run -update): %+v", k, g)
			continue
		}
		if !okG {
			t.Errorf("requests[%s]: missing entry (fixture removed?)", k)
			continue
		}
		if !reflect.DeepEqual(w, g) {
			t.Errorf("requests[%s] mismatch:\n  want: %+v\n  got:  %+v", k, w, g)
		}
	}
}

func agAssertOutcomeMapMatch(t *testing.T, section string, want, got map[string]agOutcomeExpectation) {
	t.Helper()
	allKeys := agUnionKeys(want, got)
	for _, k := range allKeys {
		w, okW := want[k]
		g, okG := got[k]
		if !okW {
			t.Errorf("%s[%s]: unexpected new entry (run -update): %+v", section, k, g)
			continue
		}
		if !okG {
			t.Errorf("%s[%s]: missing entry (fixture removed?)", section, k)
			continue
		}
		if !reflect.DeepEqual(w, g) {
			t.Errorf("%s[%s] mismatch:\n  want: %+v\n  got:  %+v", section, k, w, g)
		}
	}
}

func agUnionKeys[V any](a, b map[string]V) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --- Request corpus runner ---

type agRequestRoute struct {
	dir         string
	srcDialect  string
	destDialect string
	snapSuffix  []string // checked in order
	decode      func(raw []byte, lim Limits) (*Generation, []Loss, *RouterError)
	encode      func(gen *Generation, lossy bool) ([]byte, []Loss, *RouterError)
}

func agRunRequestCorpus(t *testing.T, out map[string]agRequestExpectation) {
	lim := DefaultLimits()
	zeroCaps := capability.ReasoningCapabilities{}

	encodeChat := func(gen *Generation, _ bool) ([]byte, []Loss, *RouterError) {
		planned, pLosses := PlanEffort(gen.Reasoning, zeroCaps, OrdinaryRoute())
		wire, rerr := EncodeChatRequest(gen, planned, agTestUpstreamModel)
		return wire, pLosses, rerr
	}
	encodeAnthropic := func(gen *Generation, lossy bool) ([]byte, []Loss, *RouterError) {
		planned, pLosses := PlanEffort(gen.Reasoning, zeroCaps, OrdinaryAnthropicRoute(gen.MaxTokens, lossy))
		wire, rerr := EncodeAnthropicRequestWithPlan(gen, planned, agTestUpstreamModel)
		return wire, pLosses, rerr
	}
	encodeResponses := func(gen *Generation, _ bool) ([]byte, []Loss, *RouterError) {
		planned, pLosses := PlanEffort(gen.Reasoning, zeroCaps, OrdinaryResponsesRoute())
		wire, rerr := EncodeResponsesRequest(gen, planned, agTestUpstreamModel)
		return wire, pLosses, rerr
	}
	encodeGemini := func(gen *Generation, _ bool) ([]byte, []Loss, *RouterError) {
		planned, pLosses := PlanEffort(gen.Reasoning, zeroCaps, OrdinaryGeminiRoute())
		wire, rerr := EncodeGeminiRequestWithPlan(gen, planned)
		return wire, pLosses, rerr
	}
	encodeCountResponses := func(gen *Generation, _ bool) ([]byte, []Loss, *RouterError) {
		planned, pLosses := PlanEffort(gen.Reasoning, zeroCaps, OrdinaryResponsesRoute())
		wire, rerr := EncodeResponsesCountTokensRequest(gen, planned, agTestUpstreamModel)
		return wire, pLosses, rerr
	}
	encodeCountGemini := func(gen *Generation, _ bool) ([]byte, []Loss, *RouterError) {
		planned, pLosses := PlanEffort(gen.Reasoning, zeroCaps, OrdinaryGeminiRoute())
		wire, rerr := EncodeGeminiCountTokensRequest(gen, planned, agTestUpstreamModel)
		return wire, pLosses, rerr
	}

	routes := []agRequestRoute{
		{
			dir: "requests/completions", srcDialect: "chat", destDialect: "anthropic",
			snapSuffix: []string{"anthropic"},
			decode:     DecodeChatRequest, encode: encodeAnthropic,
		},
		{
			dir: "requests/completions", srcDialect: "chat", destDialect: "responses",
			snapSuffix: []string{"responses"},
			decode:     DecodeChatForResponses, encode: encodeResponses,
		},
		{
			dir: "requests/completions", srcDialect: "chat", destDialect: "gemini",
			snapSuffix: []string{"vertex-gemini"},
			decode:     DecodeChatForGemini, encode: encodeGemini,
		},
		{
			dir: "requests/messages", srcDialect: "anthropic", destDialect: "chat",
			snapSuffix: []string{"completions"},
			decode:     DecodeAnthropicRequest, encode: encodeChat,
		},
		{
			dir: "requests/messages", srcDialect: "anthropic", destDialect: "responses",
			snapSuffix: []string{"responses"},
			decode:     DecodeAnthropicForResponses, encode: encodeResponses,
		},
		{
			dir: "requests/messages", srcDialect: "anthropic", destDialect: "gemini",
			snapSuffix: []string{"vertex-gemini"},
			decode:     DecodeAnthropicForGemini, encode: encodeGemini,
		},
		{
			dir: "requests/responses", srcDialect: "responses", destDialect: "chat",
			snapSuffix: []string{"completions", "gemini"},
			decode:     DecodeResponsesRequest, encode: encodeChat,
		},
		{
			dir: "requests/responses", srcDialect: "responses", destDialect: "anthropic",
			snapSuffix: []string{"anthropic"},
			decode:     DecodeResponsesForAnthropic, encode: encodeAnthropic,
		},
		{
			dir: "requests/responses", srcDialect: "responses", destDialect: "gemini",
			snapSuffix: []string{"vertex-gemini"},
			decode:     DecodeResponsesForGemini, encode: encodeGemini,
		},
		{
			dir: "requests/gemini", srcDialect: "gemini", destDialect: "chat",
			decode: func(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
				return DecodeGeminiRequest(raw, agTestPublicModel, false, lim)
			},
			encode: encodeChat,
		},
		{
			dir: "requests/gemini", srcDialect: "gemini", destDialect: "anthropic",
			decode: func(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
				return DecodeGeminiForAnthropic(raw, agTestPublicModel, false, lim)
			},
			encode: encodeAnthropic,
		},
		{
			dir: "requests/gemini", srcDialect: "gemini", destDialect: "responses",
			decode: func(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
				return DecodeGeminiForResponses(raw, agTestPublicModel, false, lim)
			},
			encode: encodeResponses,
		},
		{
			dir: "requests/count-tokens", srcDialect: "count_tokens", destDialect: "responses",
			decode: DecodeAnthropicCountTokensForResponses, encode: encodeCountResponses,
		},
		{
			dir: "requests/count-tokens", srcDialect: "count_tokens", destDialect: "gemini",
			decode: DecodeAnthropicCountTokensForGemini, encode: encodeCountGemini,
		},
	}

	for _, r := range routes {
		files := agListJSONFixtures(t, filepath.Join(agCorpusDir, r.dir), false)
		for _, path := range files {
			stem := strings.TrimSuffix(filepath.Base(path), ".json")
			key := fmt.Sprintf("%s/%s->%s", r.dir, stem, r.destDialect)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}

			var exp agRequestExpectation
			var lossyWire []byte

			// Decode and run strict + lossy. Assert no panics and typed RouterError on refusal.
			gen, decLosses, rerr := agSafeCall3(t, key, func() (*Generation, []Loss, *RouterError) {
				return r.decode(raw, lim)
			})
			if rerr != nil {
				agAssertValidRouterError(t, key, rerr, 400, 499)
				refused := fmt.Sprintf("refused:%d:%s", rerr.Status, rerr.Code)
				exp.Strict = refused
				exp.Lossy = refused
				exp.Reason = agStableReason(rerr.Msg)
			} else {
				// Strict planning & encode
				strictWire, strictPLosses, strictErr := agSafeCall3(t, key+"(strict)", func() ([]byte, []Loss, *RouterError) {
					return r.encode(gen, false)
				})
				strictAllLosses := append(append([]Loss(nil), decLosses...), strictPLosses...)
				if strictErr != nil {
					agAssertValidRouterError(t, key+"(strict)", strictErr, 400, 599)
					exp.Strict = fmt.Sprintf("refused:%d:%s", strictErr.Status, strictErr.Code)
					exp.Reason = agStableReason(strictErr.Msg)
				} else if len(strictAllLosses) > 0 {
					exp.Strict = fmt.Sprintf("refused:400:%s", CodeTranslationLoss)
				} else {
					if !json.Valid(strictWire) {
						t.Errorf("%s(strict): encoded wire is invalid JSON", key)
					}
					exp.Strict = "ok"
				}

				// Lossy planning & encode
				wire, lossyPLosses, lossyErr := agSafeCall3(t, key+"(lossy)", func() ([]byte, []Loss, *RouterError) {
					return r.encode(gen, true)
				})
				lossyAllLosses := append(append([]Loss(nil), decLosses...), lossyPLosses...)
				if lossyErr != nil {
					agAssertValidRouterError(t, key+"(lossy)", lossyErr, 400, 599)
					exp.Lossy = fmt.Sprintf("refused:%d:%s", lossyErr.Status, lossyErr.Code)
					if exp.Reason == "" {
						exp.Reason = agStableReason(lossyErr.Msg)
					}
				} else {
					if !json.Valid(wire) {
						t.Errorf("%s(lossy): encoded wire is invalid JSON", key)
					}
					exp.Lossy = "ok"
					lossyWire = wire
				}

				// Record losses (prefer strict losses so strict refusal reasons are always visible).
				lossSet := strictAllLosses
				if len(lossSet) == 0 {
					lossSet = lossyAllLosses
				}
				exp.Losses = agFormatLosses(lossSet)
			}

			// Semantic comparison against agentgateway snapshot if one exists for this pair.
			if snapPath := agFindSnap(filepath.Join(agCorpusDir, r.dir), stem, r.snapSuffix); snapPath != "" {
				agReq, agErrStr := agParseJSONSnap(t, snapPath, "request")
				switch {
				case agErrStr != "" && lossyWire == nil:
					exp.AGCompare = "both_refused"
				case agErrStr != "":
					exp.AGCompare = "ag_error"
				case lossyWire == nil:
					exp.AGCompare = "router_refused"
				default:
					diffs := agCompareRequestsSemantically(r.destDialect, lossyWire, agReq)
					if len(diffs) == 0 {
						exp.AGCompare = "match"
					} else {
						exp.AGCompare = "known_difference"
						exp.AGDiffs = diffs
					}
				}
			}

			out[key] = exp
		}
	}
}

// --- Buffered response corpus runner ---

func agRunResponseCorpus(t *testing.T, out map[string]agOutcomeExpectation) {
	lim := DefaultLimits()

	type srcSpec struct {
		dir     string
		dialect string
		decode  func(raw []byte, lossy bool) (Response, *RouterError)
		targets []struct {
			dialect    string
			snapSuffix string
		}
	}

	sources := []srcSpec{
		{
			dir: "response/anthropic", dialect: "anthropic",
			decode: func(raw []byte, lossy bool) (Response, *RouterError) {
				if !lossy {
					return DecodeAnthropicResponse(raw, lim)
				}
				return DecodeAnthropicResponseWithOptions(raw, lim, AnthropicResponsePolicy{
					AllowGatewayBillingDrop:   true,
					AllowPrivateReasoningDrop: true,
				})
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"chat", "messages-completions"},
				{"responses", "messages-responses"},
				{"gemini", ""},
			},
		},
		{
			dir: "response/completions", dialect: "chat",
			decode: func(raw []byte, lossy bool) (Response, *RouterError) {
				return DecodeChatResponseWithPolicy(raw, lim, lossy)
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"anthropic", "completions-messages"},
				{"responses", "completions-responses"},
				{"gemini", ""},
			},
		},
		{
			dir: "response/responses", dialect: "responses",
			decode: func(raw []byte, lossy bool) (Response, *RouterError) {
				return DecodeResponsesResponseWithPolicy(raw, lim, lossy)
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"chat", "responses-completions"},
				{"anthropic", "responses-messages"},
				{"gemini", ""},
			},
		},
		{
			dir: "response/vertex-gemini", dialect: "gemini",
			decode: func(raw []byte, lossy bool) (Response, *RouterError) {
				return DecodeGeminiResponseWithPolicy(raw, lim, lossy)
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"chat", "vertex-gemini-completions"},
				{"anthropic", "vertex-gemini-messages"},
				{"responses", "vertex-gemini-responses"},
			},
		},
	}

	encodeResp := func(dest string, resp Response, lossy bool) ([]byte, *RouterError) {
		switch dest {
		case "chat":
			return EncodeChatResponse(resp, agTestPublicModel)
		case "anthropic":
			return EncodeAnthropicResponseWithPolicy(resp, agTestPublicModel, lossy)
		case "responses":
			return EncodeResponsesResponse(resp, agTestPublicModel)
		case "gemini":
			return EncodeGeminiResponse(resp, agTestPublicModel)
		default:
			panic("unknown dest dialect: " + dest)
		}
	}

	for _, src := range sources {
		files := agListJSONFixtures(t, filepath.Join(agCorpusDir, src.dir), false)
		for _, path := range files {
			base := filepath.Base(path)
			if src.dir == "response/anthropic" && base == "count_tokens.json" {
				continue
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if agIsSSEFixture(raw) {
				continue
			}
			stem := strings.TrimSuffix(base, ".json")

			for _, tgt := range src.targets {
				key := fmt.Sprintf("%s/%s->%s", src.dir, stem, tgt.dialect)
				var exp agOutcomeExpectation

				// Strict run
				_, strictErr := agSafeCall2(t, key+"(strict)", func() ([]byte, *RouterError) {
					resp, rerr := src.decode(raw, false)
					if rerr != nil {
						return nil, rerr
					}
					return encodeResp(tgt.dialect, resp, false)
				})
				if strictErr != nil {
					agAssertValidRouterError(t, key+"(strict)", strictErr, 400, 599)
					exp.Strict = fmt.Sprintf("refused:%d:%s", strictErr.Status, strictErr.Code)
					exp.Reason = agStableReason(strictErr.Msg)
				} else {
					exp.Strict = "ok"
				}

				// Lossy run
				lossyWire, lossyErr := agSafeCall2(t, key+"(lossy)", func() ([]byte, *RouterError) {
					resp, rerr := src.decode(NewResponseRelaxer(agDialects[src.dialect], lim).JSON(raw), true)
					if rerr != nil {
						return nil, rerr
					}
					return encodeResp(tgt.dialect, resp, true)
				})
				if lossyErr != nil {
					agAssertValidRouterError(t, key+"(lossy)", lossyErr, 400, 599)
					exp.Lossy = fmt.Sprintf("refused:%d:%s", lossyErr.Status, lossyErr.Code)
					if exp.Reason == "" {
						exp.Reason = agStableReason(lossyErr.Msg)
					}
				} else {
					if !json.Valid(lossyWire) {
						t.Errorf("%s(lossy): encoded response is invalid JSON", key)
					}
					exp.Lossy = "ok"
				}

				// Semantic comparison against agentgateway snap if available.
				if tgt.snapSuffix != "" {
					if snapPath := agFindSnap(filepath.Join(agCorpusDir, src.dir), stem, []string{tgt.snapSuffix}); snapPath != "" {
						agResp, agErrStr := agParseJSONSnap(t, snapPath, "response")
						switch {
						case agErrStr != "" && lossyWire == nil:
							exp.AGCompare = "both_refused"
						case agErrStr != "":
							exp.AGCompare = "ag_error"
						case lossyWire == nil:
							exp.AGCompare = "router_refused"
						default:
							diffs := agCompareResponsesSemantically(tgt.dialect, lossyWire, agResp)
							if len(diffs) == 0 {
								exp.AGCompare = "match"
							} else {
								exp.AGCompare = "known_difference"
								exp.AGDiffs = diffs
							}
						}
					}
				}

				out[key] = exp
			}
		}
	}
}

// agDialects maps the corpus names of source dialects.
var agDialects = map[string]Dialect{
	"anthropic": DialectAnthropic, "chat": DialectChat,
	"responses": DialectResponses, "gemini": DialectGemini,
}

// --- Streaming response corpus runner ---

func agRunStreamCorpus(t *testing.T, out map[string]agOutcomeExpectation) {
	lim := DefaultLimits()

	type srcSpec struct {
		dir        string
		srcDialect Dialect
		newDec     func(lossy bool) StreamDecoder
		targets    []struct {
			dialect    string
			snapSuffix string
		}
	}

	sources := []srcSpec{
		{
			dir: "response/anthropic", srcDialect: DialectAnthropic,
			newDec: func(lossy bool) StreamDecoder {
				return NewAnthropicStreamDecoderWithOptions(lim, AnthropicResponsePolicy{
					AllowGatewayBillingDrop:   lossy,
					AllowPrivateReasoningDrop: lossy,
				})
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"chat", "messages-completions-streaming"},
				{"responses", "messages-responses-streaming"},
				{"gemini", ""},
			},
		},
		{
			dir: "response/completions", srcDialect: DialectChat,
			newDec: func(lossy bool) StreamDecoder {
				return NewChatStreamDecoderWithPolicy(lim, lossy)
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"anthropic", "completions-messages-streaming"},
				{"responses", "completions-responses-streaming"},
				{"gemini", ""},
			},
		},
		{
			dir: "response/responses", srcDialect: DialectResponses,
			newDec: func(lossy bool) StreamDecoder {
				return NewResponsesStreamDecoderWithPolicy(lim, lossy)
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"chat", "responses-completions-streaming"},
				{"anthropic", "responses-messages-streaming"},
				{"gemini", ""},
			},
		},
		{
			dir: "response/vertex-gemini", srcDialect: DialectGemini,
			newDec: func(lossy bool) StreamDecoder {
				return NewGeminiStreamDecoderWithPolicy(lim, true, lossy)
			},
			targets: []struct{ dialect, snapSuffix string }{
				{"chat", "vertex-gemini-completions-streaming"},
				{"anthropic", "vertex-gemini-messages-streaming"},
				{"responses", "vertex-gemini-responses-streaming"},
			},
		},
	}

	newEnc := func(dest string, lossy bool) EventEncoder {
		switch dest {
		case "chat":
			return NewChatEventEncoder(agTestPublicModel, true, lim)
		case "anthropic":
			return NewAnthropicEventEncoderWithPolicy(agTestPublicModel, lim, lossy)
		case "responses":
			return NewResponsesEventEncoder(agTestPublicModel, lim)
		case "gemini":
			return NewGeminiEventEncoder(agTestPublicModel, lim, true)
		default:
			panic("unknown dest dialect: " + dest)
		}
	}

	runOne := func(key string, raw []byte, src srcSpec, dest string, lossy bool) ([]byte, bool, *RouterError) {
		var buf bytes.Buffer
		var committed bool
		rerr := agSafeCall1(t, key, func() *RouterError {
			var body io.ReadCloser = io.NopCloser(bytes.NewReader(raw))
			if lossy {
				body = NewResponseRelaxer(src.srcDialect, lim).Stream(body, false)
			}
			frames := NewSSEFrameReader(body, lim)
			dec := src.newDec(lossy)
			enc := newEnc(dest, lossy)
			err := TranslateStream(frames, dec, enc, &buf, func() {}, lim, src.srcDialect)
			committed = enc.Committed()
			return err
		})
		return buf.Bytes(), committed, rerr
	}

	for _, src := range sources {
		files := agListJSONFixtures(t, filepath.Join(agCorpusDir, src.dir), false)
		for _, path := range files {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if !agIsSSEFixture(raw) {
				continue
			}
			stem := strings.TrimSuffix(filepath.Base(path), ".json")

			for _, tgt := range src.targets {
				key := fmt.Sprintf("%s/%s->%s", src.dir, stem, tgt.dialect)
				var exp agOutcomeExpectation

				_, strictCommitted, strictErr := runOne(key+"(strict)", raw, src, tgt.dialect, false)
				if strictErr != nil {
					agAssertValidRouterError(t, key+"(strict)", strictErr, 400, 599)
					prefix := "refused"
					if strictCommitted {
						prefix = "aborted_post_commit"
					}
					exp.Strict = fmt.Sprintf("%s:%d:%s", prefix, strictErr.Status, strictErr.Code)
					exp.Reason = agStableReason(strictErr.Msg)
				} else {
					exp.Strict = "ok"
				}

				lossyBytes, lossyCommitted, lossyErr := runOne(key+"(lossy)", raw, src, tgt.dialect, true)
				if lossyErr != nil {
					agAssertValidRouterError(t, key+"(lossy)", lossyErr, 400, 599)
					prefix := "refused"
					if lossyCommitted {
						prefix = "aborted_post_commit"
					}
					exp.Lossy = fmt.Sprintf("%s:%d:%s", prefix, lossyErr.Status, lossyErr.Code)
					if exp.Reason == "" {
						exp.Reason = agStableReason(lossyErr.Msg)
					}
				} else {
					exp.Lossy = "ok"
				}

				if tgt.snapSuffix != "" {
					if snapPath := agFindSnap(filepath.Join(agCorpusDir, src.dir), stem, []string{tgt.snapSuffix}); snapPath != "" {
						agSSE := agParseStreamingSnap(t, snapPath)
						if lossyErr != nil {
							exp.AGCompare = "router_refused"
						} else {
							rView := agExtractStreamSemantics(tgt.dialect, lossyBytes)
							aView := agExtractStreamSemantics(tgt.dialect, agSSE)
							diffs := agCompareResponseViews(rView, aView)
							if len(diffs) == 0 {
								exp.AGCompare = "match"
							} else {
								exp.AGCompare = "known_difference"
								exp.AGDiffs = diffs
							}
						}
					}
				}

				out[key] = exp
			}
		}
	}
}

// --- Helpers & panic guards ---

func agListJSONFixtures(t *testing.T, dir string, _ bool) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	sort.Strings(out)
	return out
}

func agIsSSEFixture(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}

func agFindSnap(dir, stem string, suffixes []string) string {
	for _, suf := range suffixes {
		p := filepath.Join(dir, stem+"."+suf+".snap")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func agSafeCall1(t *testing.T, label string, fn func() *RouterError) (rerr *RouterError) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: PANIC: %v", label, r)
		}
	}()
	return fn()
}

func agSafeCall2[A any](t *testing.T, label string, fn func() (A, *RouterError)) (a A, rerr *RouterError) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: PANIC: %v", label, r)
		}
	}()
	return fn()
}

func agSafeCall3[A, B any](t *testing.T, label string, fn func() (A, B, *RouterError)) (a A, b B, rerr *RouterError) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: PANIC: %v", label, r)
		}
	}()
	return fn()
}

func agAssertValidRouterError(t *testing.T, label string, rerr *RouterError, minStatus, maxStatus int) {
	t.Helper()
	if rerr.Code == "" {
		t.Errorf("%s: unclassified RouterError (empty Code): status=%d msg=%q", label, rerr.Status, rerr.Msg)
	}
	if rerr.Status < minStatus || rerr.Status > maxStatus {
		t.Errorf("%s: unexpected RouterError status=%d (want %d..%d) code=%q msg=%q", label, rerr.Status, minStatus, maxStatus, rerr.Code, rerr.Msg)
	}
}

func agFormatLosses(losses []Loss) []string {
	if len(losses) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(losses))
	out := make([]string, 0, len(losses))
	for _, l := range losses {
		s := l.Field + ":" + l.Action
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func agStableReason(msg string) string {
	msg = strings.TrimSpace(msg)
	// Decoders iterate map[string]json.RawMessage when checking closed field
	// sets, so payloads with multiple unknown fields can report any one of them.
	// Normalize generic unknown-field paths to keep expectations deterministic.
	if strings.HasPrefix(msg, "Upstream response feature \"") && strings.HasSuffix(msg, "\" has no representation") {
		return "Upstream response feature has no representation"
	}
	if strings.HasPrefix(msg, "Unsupported or invalid request field for translation:") {
		return "Unsupported or invalid request field for translation"
	}
	if len(msg) > 160 {
		return msg[:157] + "..."
	}
	return msg
}

// --- Agentgateway snapshot parsing ---

func agStripInstaHeader(raw []byte) []byte {
	// Insta snapshots start with "---\n...header...\n---\n".
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if !bytes.HasPrefix(raw, []byte("---\n")) {
		return raw
	}
	rest := raw[4:]
	idx := bytes.Index(rest, []byte("\n---\n"))
	if idx < 0 {
		return raw
	}
	return rest[idx+5:]
}

func agParseJSONSnap(t *testing.T, path, field string) (json.RawMessage, string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read snap %s: %v", path, err)
	}
	body := agStripInstaHeader(raw)
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("parse snap JSON %s: %v", path, err)
	}
	if errRaw, ok := envelope["error"]; ok {
		var s string
		if err := json.Unmarshal(errRaw, &s); err == nil {
			return nil, s
		}
		return nil, string(errRaw)
	}
	val, ok := envelope[field]
	if !ok {
		t.Fatalf("snap %s missing %q and \"error\"", path, field)
	}
	return val, ""
}

func agParseStreamingSnap(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read streaming snap %s: %v", path, err)
	}
	body := agStripInstaHeader(raw)
	// Streaming snaps have SSE frames followed by "\n\n\n{\n  \"input_tokens\"..." telemetry JSON.
	// Extract only SSE lines before the trailing telemetry JSON object.
	var sse bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "{") {
			break
		}
		sse.WriteString(line)
		sse.WriteByte('\n')
	}
	return sse.Bytes()
}

// --- Semantic request comparison ---

type agToolCallSem struct {
	Name string
	Args string // canonical JSON
}

type agTurnSem struct {
	Role        string
	Texts       []string
	ToolCalls   []agToolCallSem
	ToolResults []string
}

type agRequestSem struct {
	System      string
	Turns       []agTurnSem
	Tools       []string
	ToolChoice  string
	MaxTokens   *int64
	Temperature *float64
	TopP        *float64
	Stop        []string
	Reasoning   string
}

func agCompareRequestsSemantically(dialect string, routerJSON, agJSON []byte) []string {
	rSem := agExtractRequestSem(dialect, routerJSON)
	aSem := agExtractRequestSem(dialect, agJSON)

	var diffs []string
	if rSem.System != aSem.System {
		diffs = append(diffs, "system")
	}
	if len(rSem.Turns) != len(aSem.Turns) {
		diffs = append(diffs, fmt.Sprintf("turn_count(r=%d,ag=%d)", len(rSem.Turns), len(aSem.Turns)))
	} else {
		for i := range rSem.Turns {
			rt, at := rSem.Turns[i], aSem.Turns[i]
			if rt.Role != at.Role {
				diffs = append(diffs, fmt.Sprintf("turn[%d].role(r=%s,ag=%s)", i, rt.Role, at.Role))
			}
			if strings.Join(rt.Texts, "\n") != strings.Join(at.Texts, "\n") {
				diffs = append(diffs, fmt.Sprintf("turn[%d].text", i))
			}
			if !reflect.DeepEqual(rt.ToolCalls, at.ToolCalls) {
				diffs = append(diffs, fmt.Sprintf("turn[%d].tool_calls", i))
			}
			if !reflect.DeepEqual(rt.ToolResults, at.ToolResults) {
				diffs = append(diffs, fmt.Sprintf("turn[%d].tool_results", i))
			}
		}
	}
	if !reflect.DeepEqual(rSem.Tools, aSem.Tools) {
		diffs = append(diffs, fmt.Sprintf("tools(r=%d,ag=%d)", len(rSem.Tools), len(aSem.Tools)))
	}
	if rSem.ToolChoice != aSem.ToolChoice {
		diffs = append(diffs, fmt.Sprintf("tool_choice(r=%s,ag=%s)", rSem.ToolChoice, aSem.ToolChoice))
	}
	if !agIntPtrEq(rSem.MaxTokens, aSem.MaxTokens) {
		diffs = append(diffs, fmt.Sprintf("max_tokens(r=%s,ag=%s)", agFmtIntPtr(rSem.MaxTokens), agFmtIntPtr(aSem.MaxTokens)))
	}
	if !agFloatPtrEq(rSem.Temperature, aSem.Temperature) {
		diffs = append(diffs, fmt.Sprintf("temperature(r=%s,ag=%s)", agFmtFloatPtr(rSem.Temperature), agFmtFloatPtr(aSem.Temperature)))
	}
	if !agFloatPtrEq(rSem.TopP, aSem.TopP) {
		diffs = append(diffs, fmt.Sprintf("top_p(r=%s,ag=%s)", agFmtFloatPtr(rSem.TopP), agFmtFloatPtr(aSem.TopP)))
	}
	if !reflect.DeepEqual(rSem.Stop, aSem.Stop) {
		diffs = append(diffs, "stop")
	}
	if rSem.Reasoning != aSem.Reasoning {
		diffs = append(diffs, fmt.Sprintf("reasoning(r=%s,ag=%s)", rSem.Reasoning, aSem.Reasoning))
	}
	return diffs
}

func agExtractRequestSem(dialect string, raw []byte) agRequestSem {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return agRequestSem{}
	}
	switch dialect {
	case "chat":
		return agExtractChatReqSem(m)
	case "anthropic":
		return agExtractAnthropicReqSem(m)
	case "responses":
		return agExtractResponsesReqSem(m)
	case "gemini":
		return agExtractGeminiReqSem(m)
	default:
		return agRequestSem{}
	}
}

func agExtractChatReqSem(m map[string]any) agRequestSem {
	var sem agRequestSem
	var sysParts []string
	if msgs, ok := m["messages"].([]any); ok {
		for _, item := range msgs {
			msg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := agStr(msg["role"])
			if role == "system" || role == "developer" {
				if txt := agExtractOpenAIText(msg["content"]); txt != "" {
					sysParts = append(sysParts, txt)
				}
				continue
			}
			if role == "tool" {
				sem.Turns = append(sem.Turns, agTurnSem{
					Role:        "tool",
					ToolResults: []string{agExtractOpenAIText(msg["content"])},
				})
				continue
			}
			turn := agTurnSem{Role: role}
			if txt := agExtractOpenAIText(msg["content"]); txt != "" {
				turn.Texts = append(turn.Texts, txt)
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, tcRaw := range tcs {
					tc, ok := tcRaw.(map[string]any)
					if !ok {
						continue
					}
					fn, _ := tc["function"].(map[string]any)
					turn.ToolCalls = append(turn.ToolCalls, agToolCallSem{
						Name: agStr(fn["name"]),
						Args: agCanonicalJSONString(agStr(fn["arguments"])),
					})
				}
			}
			sem.Turns = append(sem.Turns, turn)
		}
	}
	sem.System = strings.Join(sysParts, "\n")
	if tools, ok := m["tools"].([]any); ok {
		for _, tRaw := range tools {
			tm, _ := tRaw.(map[string]any)
			if fn, ok := tm["function"].(map[string]any); ok {
				sem.Tools = append(sem.Tools, agStr(fn["name"]))
			} else if n := agStr(tm["name"]); n != "" {
				sem.Tools = append(sem.Tools, n)
			}
		}
		sort.Strings(sem.Tools)
	}
	sem.ToolChoice = agNormalizeToolChoice(m["tool_choice"])
	sem.MaxTokens = agAsInt64(m["max_completion_tokens"])
	if sem.MaxTokens == nil {
		sem.MaxTokens = agAsInt64(m["max_tokens"])
	}
	sem.Temperature = agAsFloat64(m["temperature"])
	sem.TopP = agAsFloat64(m["top_p"])
	sem.Stop = agAsStringSlice(m["stop"])
	if eff := agStr(m["reasoning_effort"]); eff != "" {
		sem.Reasoning = "effort:" + eff
	}
	return sem
}

func agExtractAnthropicReqSem(m map[string]any) agRequestSem {
	var sem agRequestSem
	switch sys := m["system"].(type) {
	case string:
		sem.System = sys
	case []any:
		var parts []string
		for _, p := range sys {
			pm, _ := p.(map[string]any)
			if t := agStr(pm["text"]); t != "" {
				parts = append(parts, t)
			}
		}
		sem.System = strings.Join(parts, "\n")
	}
	if msgs, ok := m["messages"].([]any); ok {
		for _, item := range msgs {
			msg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			turn := agTurnSem{Role: agStr(msg["role"])}
			switch c := msg["content"].(type) {
			case string:
				if c != "" {
					turn.Texts = append(turn.Texts, c)
				}
			case []any:
				for _, bRaw := range c {
					bm, ok := bRaw.(map[string]any)
					if !ok {
						continue
					}
					switch agStr(bm["type"]) {
					case "text":
						if t := agStr(bm["text"]); t != "" {
							turn.Texts = append(turn.Texts, t)
						}
					case "tool_use":
						turn.ToolCalls = append(turn.ToolCalls, agToolCallSem{
							Name: agStr(bm["name"]),
							Args: agCanonicalJSONValue(bm["input"]),
						})
					case "tool_result":
						turn.ToolResults = append(turn.ToolResults, agExtractOpenAIText(bm["content"]))
					}
				}
			}
			if len(turn.Texts) == 0 && len(turn.ToolCalls) == 0 && len(turn.ToolResults) > 0 && turn.Role == "user" {
				turn.Role = "tool"
			}
			sem.Turns = append(sem.Turns, turn)
		}
	}
	if tools, ok := m["tools"].([]any); ok {
		for _, tRaw := range tools {
			tm, _ := tRaw.(map[string]any)
			if n := agStr(tm["name"]); n != "" {
				sem.Tools = append(sem.Tools, n)
			}
		}
		sort.Strings(sem.Tools)
	}
	sem.ToolChoice = agNormalizeToolChoice(m["tool_choice"])
	sem.MaxTokens = agAsInt64(m["max_tokens"])
	sem.Temperature = agAsFloat64(m["temperature"])
	sem.TopP = agAsFloat64(m["top_p"])
	sem.Stop = agAsStringSlice(m["stop_sequences"])
	if th, ok := m["thinking"].(map[string]any); ok {
		typ := agStr(th["type"])
		switch typ {
		case "disabled":
			sem.Reasoning = "disabled"
		case "enabled":
			if b := agAsInt64(th["budget_tokens"]); b != nil {
				sem.Reasoning = fmt.Sprintf("budget:%d", *b)
			} else {
				sem.Reasoning = "enabled"
			}
		case "adaptive":
			eff := ""
			if oc, ok := m["output_config"].(map[string]any); ok {
				eff = agStr(oc["effort"])
			}
			sem.Reasoning = "adaptive:" + eff
		}
	}
	return sem
}

func agExtractResponsesReqSem(m map[string]any) agRequestSem {
	var sem agRequestSem
	var sysParts []string
	if inst := agStr(m["instructions"]); inst != "" {
		sysParts = append(sysParts, inst)
	}
	switch inp := m["input"].(type) {
	case string:
		if inp != "" {
			sem.Turns = append(sem.Turns, agTurnSem{Role: "user", Texts: []string{inp}})
		}
	case []any:
		for _, item := range inp {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ := agStr(im["type"])
			role := agStr(im["role"])
			if typ == "function_call" {
				tc := agToolCallSem{
					Name: agStr(im["name"]),
					Args: agCanonicalJSONString(agStr(im["arguments"])),
				}
				if len(sem.Turns) > 0 && sem.Turns[len(sem.Turns)-1].Role == "assistant" {
					sem.Turns[len(sem.Turns)-1].ToolCalls = append(sem.Turns[len(sem.Turns)-1].ToolCalls, tc)
				} else {
					sem.Turns = append(sem.Turns, agTurnSem{Role: "assistant", ToolCalls: []agToolCallSem{tc}})
				}
				continue
			}
			if typ == "function_call_output" {
				outStr := agExtractOpenAIText(im["output"])
				sem.Turns = append(sem.Turns, agTurnSem{Role: "tool", ToolResults: []string{outStr}})
				continue
			}
			if role == "system" || role == "developer" {
				if txt := agExtractOpenAIText(im["content"]); txt != "" {
					sysParts = append(sysParts, txt)
				}
				continue
			}
			if role != "" {
				turn := agTurnSem{Role: role}
				if txt := agExtractOpenAIText(im["content"]); txt != "" {
					turn.Texts = append(turn.Texts, txt)
				}
				sem.Turns = append(sem.Turns, turn)
			}
		}
	}
	sem.System = strings.Join(sysParts, "\n")
	if tools, ok := m["tools"].([]any); ok {
		for _, tRaw := range tools {
			tm, _ := tRaw.(map[string]any)
			if n := agStr(tm["name"]); n != "" {
				sem.Tools = append(sem.Tools, n)
			}
		}
		sort.Strings(sem.Tools)
	}
	sem.ToolChoice = agNormalizeToolChoice(m["tool_choice"])
	sem.MaxTokens = agAsInt64(m["max_output_tokens"])
	sem.Temperature = agAsFloat64(m["temperature"])
	sem.TopP = agAsFloat64(m["top_p"])
	if r, ok := m["reasoning"].(map[string]any); ok {
		if eff := agStr(r["effort"]); eff != "" {
			sem.Reasoning = "effort:" + eff
		}
	}
	return sem
}

func agExtractGeminiReqSem(m map[string]any) agRequestSem {
	var sem agRequestSem
	if si, ok := m["systemInstruction"].(map[string]any); ok {
		var parts []string
		if ps, ok := si["parts"].([]any); ok {
			for _, p := range ps {
				pm, _ := p.(map[string]any)
				if t := agStr(pm["text"]); t != "" {
					parts = append(parts, t)
				}
			}
		}
		sem.System = strings.Join(parts, "\n")
	}
	if contents, ok := m["contents"].([]any); ok {
		for _, cRaw := range contents {
			cm, ok := cRaw.(map[string]any)
			if !ok {
				continue
			}
			role := agStr(cm["role"])
			if role == "model" {
				role = "assistant"
			}
			turn := agTurnSem{Role: role}
			if parts, ok := cm["parts"].([]any); ok {
				for _, pRaw := range parts {
					pm, ok := pRaw.(map[string]any)
					if !ok {
						continue
					}
					if t := agStr(pm["text"]); t != "" {
						turn.Texts = append(turn.Texts, t)
					}
					if fc, ok := pm["functionCall"].(map[string]any); ok {
						turn.ToolCalls = append(turn.ToolCalls, agToolCallSem{
							Name: agStr(fc["name"]),
							Args: agCanonicalJSONValue(fc["args"]),
						})
					}
					if fr, ok := pm["functionResponse"].(map[string]any); ok {
						respVal := fr["response"]
						if rm, ok := respVal.(map[string]any); ok {
							if s, ok := rm["output"].(string); ok {
								turn.ToolResults = append(turn.ToolResults, s)
							} else if s, ok := rm["result"].(string); ok {
								turn.ToolResults = append(turn.ToolResults, s)
							} else {
								turn.ToolResults = append(turn.ToolResults, agCanonicalJSONValue(rm))
							}
						}
					}
				}
			}
			if len(turn.Texts) == 0 && len(turn.ToolCalls) == 0 && len(turn.ToolResults) > 0 && turn.Role == "user" {
				turn.Role = "tool"
			}
			sem.Turns = append(sem.Turns, turn)
		}
	}
	if tools, ok := m["tools"].([]any); ok {
		for _, tRaw := range tools {
			tm, _ := tRaw.(map[string]any)
			if fds, ok := tm["functionDeclarations"].([]any); ok {
				for _, fdRaw := range fds {
					fd, _ := fdRaw.(map[string]any)
					if n := agStr(fd["name"]); n != "" {
						sem.Tools = append(sem.Tools, n)
					}
				}
			}
		}
		sort.Strings(sem.Tools)
	}
	if tc, ok := m["toolConfig"].(map[string]any); ok {
		if fcc, ok := tc["functionCallingConfig"].(map[string]any); ok {
			mode := strings.ToLower(agStr(fcc["mode"]))
			allowed := agAsStringSlice(fcc["allowedFunctionNames"])
			if mode == "any" && len(allowed) == 1 {
				sem.ToolChoice = "named:" + allowed[0]
			} else if mode == "any" {
				sem.ToolChoice = "required"
			} else if mode != "" {
				sem.ToolChoice = mode
			}
		}
	}
	if gc, ok := m["generationConfig"].(map[string]any); ok {
		sem.MaxTokens = agAsInt64(gc["maxOutputTokens"])
		sem.Temperature = agAsFloat64(gc["temperature"])
		sem.TopP = agAsFloat64(gc["topP"])
		sem.Stop = agAsStringSlice(gc["stopSequences"])
		if tc, ok := gc["thinkingConfig"].(map[string]any); ok {
			if lvl := agStr(tc["thinkingLevel"]); lvl != "" {
				sem.Reasoning = "effort:" + strings.ToLower(lvl)
			} else if b := agAsInt64(tc["thinkingBudget"]); b != nil {
				if *b == 0 {
					sem.Reasoning = "disabled"
				} else {
					sem.Reasoning = fmt.Sprintf("budget:%d", *b)
				}
			}
		}
	}
	return sem
}

// --- Semantic response & stream comparison ---

type agUsageSem struct {
	Input     int64
	Output    int64
	Cached    int64
	Reasoning int64
}

type agResponseSem struct {
	Text       string
	ToolCalls  []agToolCallSem
	StopReason string
	Usage      agUsageSem
}

func agCompareResponsesSemantically(dialect string, routerJSON, agJSON []byte) []string {
	rSem := agExtractResponseSem(dialect, routerJSON)
	aSem := agExtractResponseSem(dialect, agJSON)
	return agCompareResponseViews(rSem, aSem)
}

func agCompareResponseViews(rSem, aSem agResponseSem) []string {
	var diffs []string
	if rSem.Text != aSem.Text {
		diffs = append(diffs, "text")
	}
	if !reflect.DeepEqual(rSem.ToolCalls, aSem.ToolCalls) {
		diffs = append(diffs, fmt.Sprintf("tool_calls(r=%d,ag=%d)", len(rSem.ToolCalls), len(aSem.ToolCalls)))
	}
	if rSem.StopReason != aSem.StopReason {
		diffs = append(diffs, fmt.Sprintf("stop_reason(r=%s,ag=%s)", rSem.StopReason, aSem.StopReason))
	}
	if rSem.Usage.Input != aSem.Usage.Input {
		diffs = append(diffs, fmt.Sprintf("usage.input(r=%d,ag=%d)", rSem.Usage.Input, aSem.Usage.Input))
	}
	if rSem.Usage.Output != aSem.Usage.Output {
		diffs = append(diffs, fmt.Sprintf("usage.output(r=%d,ag=%d)", rSem.Usage.Output, aSem.Usage.Output))
	}
	if rSem.Usage.Cached != aSem.Usage.Cached {
		diffs = append(diffs, fmt.Sprintf("usage.cached(r=%d,ag=%d)", rSem.Usage.Cached, aSem.Usage.Cached))
	}
	if rSem.Usage.Reasoning != aSem.Usage.Reasoning {
		diffs = append(diffs, fmt.Sprintf("usage.reasoning(r=%d,ag=%d)", rSem.Usage.Reasoning, aSem.Usage.Reasoning))
	}
	return diffs
}

func agExtractResponseSem(dialect string, raw []byte) agResponseSem {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return agResponseSem{}
	}
	switch dialect {
	case "chat":
		return agExtractChatRespSem(m)
	case "anthropic":
		return agExtractAnthropicRespSem(m)
	case "responses":
		return agExtractResponsesRespSem(m)
	case "gemini":
		return agExtractGeminiRespSem(m)
	default:
		return agResponseSem{}
	}
}

func agExtractChatRespSem(m map[string]any) agResponseSem {
	var sem agResponseSem
	if choices, ok := m["choices"].([]any); ok && len(choices) > 0 {
		if ch, ok := choices[0].(map[string]any); ok {
			sem.StopReason = agNormalizeStop(agStr(ch["finish_reason"]))
			if msg, ok := ch["message"].(map[string]any); ok {
				sem.Text = agStr(msg["content"])
				if tcs, ok := msg["tool_calls"].([]any); ok {
					for _, tcRaw := range tcs {
						tc, _ := tcRaw.(map[string]any)
						fn, _ := tc["function"].(map[string]any)
						sem.ToolCalls = append(sem.ToolCalls, agToolCallSem{
							Name: agStr(fn["name"]),
							Args: agCanonicalJSONString(agStr(fn["arguments"])),
						})
					}
				}
			}
		}
	}
	if u, ok := m["usage"].(map[string]any); ok {
		sem.Usage.Input = agIntVal(u["prompt_tokens"])
		sem.Usage.Output = agIntVal(u["completion_tokens"])
		if pd, ok := u["prompt_tokens_details"].(map[string]any); ok {
			sem.Usage.Cached = agIntVal(pd["cached_tokens"])
		}
		if cd, ok := u["completion_tokens_details"].(map[string]any); ok {
			sem.Usage.Reasoning = agIntVal(cd["reasoning_tokens"])
		}
	}
	return sem
}

func agExtractAnthropicRespSem(m map[string]any) agResponseSem {
	var sem agResponseSem
	sem.StopReason = agNormalizeStop(agStr(m["stop_reason"]))
	var texts []string
	if blocks, ok := m["content"].([]any); ok {
		for _, bRaw := range blocks {
			bm, _ := bRaw.(map[string]any)
			switch agStr(bm["type"]) {
			case "text":
				texts = append(texts, agStr(bm["text"]))
			case "tool_use":
				sem.ToolCalls = append(sem.ToolCalls, agToolCallSem{
					Name: agStr(bm["name"]),
					Args: agCanonicalJSONValue(bm["input"]),
				})
			}
		}
	}
	sem.Text = strings.Join(texts, "")
	if u, ok := m["usage"].(map[string]any); ok {
		in := agIntVal(u["input_tokens"])
		cr := agIntVal(u["cache_read_input_tokens"])
		cc := agIntVal(u["cache_creation_input_tokens"])
		sem.Usage.Input = in + cr + cc
		sem.Usage.Output = agIntVal(u["output_tokens"])
		sem.Usage.Cached = cr
	}
	return sem
}

func agExtractResponsesRespSem(m map[string]any) agResponseSem {
	var sem agResponseSem
	status := agStr(m["status"])
	if status == "incomplete" {
		if det, ok := m["incomplete_details"].(map[string]any); ok {
			sem.StopReason = agNormalizeStop(agStr(det["reason"]))
		} else {
			sem.StopReason = "incomplete"
		}
	} else {
		sem.StopReason = agNormalizeStop(status)
	}
	var texts []string
	if items, ok := m["output"].([]any); ok {
		for _, itRaw := range items {
			im, _ := itRaw.(map[string]any)
			switch agStr(im["type"]) {
			case "message":
				if content, ok := im["content"].([]any); ok {
					for _, cRaw := range content {
						cm, _ := cRaw.(map[string]any)
						if agStr(cm["type"]) == "output_text" {
							texts = append(texts, agStr(cm["text"]))
						}
					}
				}
			case "function_call":
				sem.ToolCalls = append(sem.ToolCalls, agToolCallSem{
					Name: agStr(im["name"]),
					Args: agCanonicalJSONString(agStr(im["arguments"])),
				})
			}
		}
	}
	sem.Text = strings.Join(texts, "")
	if len(sem.ToolCalls) > 0 && sem.StopReason == "stop" {
		sem.StopReason = "tool_calls"
	}
	if u, ok := m["usage"].(map[string]any); ok {
		sem.Usage.Input = agIntVal(u["input_tokens"])
		sem.Usage.Output = agIntVal(u["output_tokens"])
		if id, ok := u["input_tokens_details"].(map[string]any); ok {
			sem.Usage.Cached = agIntVal(id["cached_tokens"])
		}
		if od, ok := u["output_tokens_details"].(map[string]any); ok {
			sem.Usage.Reasoning = agIntVal(od["reasoning_tokens"])
		}
	}
	return sem
}

func agExtractGeminiRespSem(m map[string]any) agResponseSem {
	var sem agResponseSem
	if cands, ok := m["candidates"].([]any); ok && len(cands) > 0 {
		if ch, ok := cands[0].(map[string]any); ok {
			sem.StopReason = agNormalizeStop(agStr(ch["finishReason"]))
			if content, ok := ch["content"].(map[string]any); ok {
				var texts []string
				if parts, ok := content["parts"].([]any); ok {
					for _, pRaw := range parts {
						pm, _ := pRaw.(map[string]any)
						if t := agStr(pm["text"]); t != "" {
							texts = append(texts, t)
						}
						if fc, ok := pm["functionCall"].(map[string]any); ok {
							sem.ToolCalls = append(sem.ToolCalls, agToolCallSem{
								Name: agStr(fc["name"]),
								Args: agCanonicalJSONValue(fc["args"]),
							})
						}
					}
				}
				sem.Text = strings.Join(texts, "")
			}
		}
	}
	if len(sem.ToolCalls) > 0 && sem.StopReason == "stop" {
		sem.StopReason = "tool_calls"
	}
	if u, ok := m["usageMetadata"].(map[string]any); ok {
		sem.Usage.Input = agIntVal(u["promptTokenCount"])
		sem.Usage.Output = agIntVal(u["candidatesTokenCount"]) + agIntVal(u["thoughtsTokenCount"])
		sem.Usage.Cached = agIntVal(u["cachedContentTokenCount"])
		sem.Usage.Reasoning = agIntVal(u["thoughtsTokenCount"])
	}
	return sem
}

func agExtractStreamSemantics(dialect string, sse []byte) agResponseSem {
	// Parse SSE data payloads in order.
	var payloads [][]byte
	sc := bufio.NewScanner(bytes.NewReader(sse))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.HasPrefix(line, "data:") {
			d := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if d == "" || d == "[DONE]" {
				continue
			}
			payloads = append(payloads, []byte(d))
		}
	}

	switch dialect {
	case "chat":
		var text strings.Builder
		type tcAcc struct {
			name string
			args strings.Builder
		}
		tcs := map[int]*tcAcc{}
		var tcOrder []int
		var sem agResponseSem
		for _, p := range payloads {
			var m map[string]any
			dec := json.NewDecoder(bytes.NewReader(p))
			dec.UseNumber()
			if err := dec.Decode(&m); err != nil {
				continue
			}
			if choices, ok := m["choices"].([]any); ok && len(choices) > 0 {
				ch, _ := choices[0].(map[string]any)
				if fr := agStr(ch["finish_reason"]); fr != "" {
					sem.StopReason = agNormalizeStop(fr)
				}
				if delta, ok := ch["delta"].(map[string]any); ok {
					if c := agStr(delta["content"]); c != "" {
						text.WriteString(c)
					}
					if dtcs, ok := delta["tool_calls"].([]any); ok {
						for _, rawTC := range dtcs {
							tc, _ := rawTC.(map[string]any)
							idx := int(agIntVal(tc["index"]))
							acc, ok := tcs[idx]
							if !ok {
								acc = &tcAcc{}
								tcs[idx] = acc
								tcOrder = append(tcOrder, idx)
							}
							if fn, ok := tc["function"].(map[string]any); ok {
								if n := agStr(fn["name"]); n != "" {
									acc.name = n
								}
								if a := agStr(fn["arguments"]); a != "" {
									acc.args.WriteString(a)
								}
							}
						}
					}
				}
			}
			if u, ok := m["usage"].(map[string]any); ok {
				sem.Usage.Input = agIntVal(u["prompt_tokens"])
				sem.Usage.Output = agIntVal(u["completion_tokens"])
				if pd, ok := u["prompt_tokens_details"].(map[string]any); ok {
					sem.Usage.Cached = agIntVal(pd["cached_tokens"])
				}
				if cd, ok := u["completion_tokens_details"].(map[string]any); ok {
					sem.Usage.Reasoning = agIntVal(cd["reasoning_tokens"])
				}
			}
		}
		sem.Text = text.String()
		sort.Ints(tcOrder)
		for _, idx := range tcOrder {
			acc := tcs[idx]
			sem.ToolCalls = append(sem.ToolCalls, agToolCallSem{
				Name: acc.name,
				Args: agCanonicalJSONString(acc.args.String()),
			})
		}
		return sem

	case "anthropic":
		var text strings.Builder
		type tcAcc struct {
			name string
			args strings.Builder
		}
		tcs := map[int]*tcAcc{}
		var tcOrder []int
		var sem agResponseSem
		var inTok, crTok, ccTok, outTok int64
		for _, p := range payloads {
			var m map[string]any
			dec := json.NewDecoder(bytes.NewReader(p))
			dec.UseNumber()
			if err := dec.Decode(&m); err != nil {
				continue
			}
			switch agStr(m["type"]) {
			case "message_start":
				if msg, ok := m["message"].(map[string]any); ok {
					if u, ok := msg["usage"].(map[string]any); ok {
						inTok = agIntVal(u["input_tokens"])
						crTok = agIntVal(u["cache_read_input_tokens"])
						ccTok = agIntVal(u["cache_creation_input_tokens"])
						outTok = agIntVal(u["output_tokens"])
					}
				}
			case "content_block_start":
				idx := int(agIntVal(m["index"]))
				if cb, ok := m["content_block"].(map[string]any); ok {
					if agStr(cb["type"]) == "tool_use" {
						acc := &tcAcc{name: agStr(cb["name"])}
						tcs[idx] = acc
						tcOrder = append(tcOrder, idx)
					} else if agStr(cb["type"]) == "text" {
						text.WriteString(agStr(cb["text"]))
					}
				}
			case "content_block_delta":
				idx := int(agIntVal(m["index"]))
				if delta, ok := m["delta"].(map[string]any); ok {
					switch agStr(delta["type"]) {
					case "text_delta":
						text.WriteString(agStr(delta["text"]))
					case "input_json_delta":
						if acc, ok := tcs[idx]; ok {
							acc.args.WriteString(agStr(delta["partial_json"]))
						}
					}
				}
			case "message_delta":
				if delta, ok := m["delta"].(map[string]any); ok {
					if sr := agStr(delta["stop_reason"]); sr != "" {
						sem.StopReason = agNormalizeStop(sr)
					}
				}
				if u, ok := m["usage"].(map[string]any); ok {
					if _, has := u["input_tokens"]; has {
						inTok = agIntVal(u["input_tokens"])
					}
					if _, has := u["cache_read_input_tokens"]; has {
						crTok = agIntVal(u["cache_read_input_tokens"])
					}
					if _, has := u["cache_creation_input_tokens"]; has {
						ccTok = agIntVal(u["cache_creation_input_tokens"])
					}
					if _, has := u["output_tokens"]; has {
						outTok = agIntVal(u["output_tokens"])
					}
				}
			}
		}
		sem.Text = text.String()
		sort.Ints(tcOrder)
		for _, idx := range tcOrder {
			acc := tcs[idx]
			args := acc.args.String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			sem.ToolCalls = append(sem.ToolCalls, agToolCallSem{
				Name: acc.name,
				Args: agCanonicalJSONString(args),
			})
		}
		sem.Usage.Input = inTok + crTok + ccTok
		sem.Usage.Output = outTok
		sem.Usage.Cached = crTok
		return sem

	case "responses":
		// Prefer terminal response.completed / response.incomplete payload if present.
		for i := len(payloads) - 1; i >= 0; i-- {
			var m map[string]any
			dec := json.NewDecoder(bytes.NewReader(payloads[i]))
			dec.UseNumber()
			if err := dec.Decode(&m); err != nil {
				continue
			}
			typ := agStr(m["type"])
			if typ == "response.completed" || typ == "response.incomplete" || typ == "response.failed" {
				if respObj, ok := m["response"].(map[string]any); ok {
					return agExtractResponsesRespSem(respObj)
				}
			}
		}
		return agResponseSem{}

	case "gemini":
		var text strings.Builder
		var sem agResponseSem
		for _, p := range payloads {
			s := agExtractResponseSem("gemini", p)
			text.WriteString(s.Text)
			sem.ToolCalls = append(sem.ToolCalls, s.ToolCalls...)
			if s.StopReason != "" {
				sem.StopReason = s.StopReason
			}
			if s.Usage.Input > 0 || s.Usage.Output > 0 {
				sem.Usage = s.Usage
			}
		}
		sem.Text = text.String()
		if len(sem.ToolCalls) > 0 && sem.StopReason == "stop" {
			sem.StopReason = "tool_calls"
		}
		return sem
	}
	return agResponseSem{}
}

// --- Small normalization helpers ---

func agNormalizeStop(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "stop", "end_turn", "completed", "stop_sequence":
		return "stop"
	case "length", "max_tokens", "max_output_tokens":
		return "length"
	case "tool_calls", "tool_use":
		return "tool_calls"
	case "content_filter", "safety", "recitation", "blocklist", "prohibited_content", "spii":
		return "content_filter"
	case "refusal":
		return "refusal"
	case "failed":
		return "failed"
	default:
		return "other:" + strings.ToLower(strings.TrimSpace(raw))
	}
}

func agNormalizeToolChoice(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		if x == "any" {
			return "required"
		}
		return x
	case map[string]any:
		t := agStr(x["type"])
		switch t {
		case "auto", "none":
			return t
		case "any", "required":
			return "required"
		case "tool":
			return "named:" + agStr(x["name"])
		case "function":
			if fn, ok := x["function"].(map[string]any); ok {
				return "named:" + agStr(fn["name"])
			}
			return "named:" + agStr(x["name"])
		}
	}
	return ""
}

func agExtractOpenAIText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, p := range x {
			pm, _ := p.(map[string]any)
			if t := agStr(pm["text"]); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func agCanonicalJSONString(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

func agCanonicalJSONValue(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func agStr(v any) string {
	s, _ := v.(string)
	return s
}

func agAsInt64(v any) *int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return &n
		}
		if f, err := x.Float64(); err == nil {
			n := int64(f)
			return &n
		}
	case float64:
		n := int64(x)
		return &n
	case int64:
		return &x
	}
	return nil
}

func agIntVal(v any) int64 {
	if p := agAsInt64(v); p != nil {
		return *p
	}
	return 0
}

func agAsFloat64(v any) *float64 {
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return &f
		}
	case float64:
		return &x
	}
	return nil
}

func agAsStringSlice(v any) []string {
	switch x := v.(type) {
	case string:
		if x == "" {
			return nil
		}
		return []string{x}
	case []any:
		var out []string
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

func agIntPtrEq(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func agFloatPtrEq(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return math.Abs(*a-*b) < 1e-9
}

func agFmtIntPtr(p *int64) string {
	if p == nil {
		return "nil"
	}
	return strconv.FormatInt(*p, 10)
}

func agFmtFloatPtr(p *float64) string {
	if p == nil {
		return "nil"
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}
