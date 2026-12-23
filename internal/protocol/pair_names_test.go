package protocol

import "io"

// Pair names for tests. Production code has no per-pair functions: every
// translation goes through the hub (codec.go). The tests below each pin one
// client/upstream combination, so these names only select the two dialects.

func testDecode(from, to Dialect, raw []byte, opts RequestOptions) (*Generation, []Loss, *RouterError) {
	opts.To = to
	return CodecFor(from).DecodeRequest(raw, opts)
}

func testTranslate(from, to Dialect, raw []byte, model string, lim Limits, opts ResponseOptions) ([]byte, *RouterError) {
	opts.PublicModel, opts.Limits = model, lim
	return TranslateResponse(from, to, raw, opts)
}

func anthropicOptions(policy AnthropicResponsePolicy) ResponseOptions {
	return ResponseOptions{Lossy: policy.AllowGatewayBillingDrop, OmitThinking: policy.AllowPrivateReasoningDrop}
}

// AnthropicDecodeOptions are the Anthropic-only request options.
type AnthropicDecodeOptions struct{ StripClaudeBillingHeader bool }

func DefaultAnthropicDecodeOptions() AnthropicDecodeOptions {
	return AnthropicDecodeOptions{StripClaudeBillingHeader: true}
}

func decodeResponsesSource(raw []byte, lim Limits, to Dialect) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectResponses, to, raw, RequestOptions{Limits: lim})
}

type testTranslator struct {
	PublicModel                string
	IncludeUsage               bool
	Limits                     Limits
	Plan                       *ToolPlan
	AllowLossyDrops            bool
	AllowGatewayBillingDrop    bool
	AllowPrivateReasoningDrop  bool
	StripLlamaSwapLoadingState bool
}

func (t testTranslator) run(from, to Dialect, upstreamArray, clientArray bool, r io.Reader, w io.Writer, flush func()) *RouterError {
	opts := ResponseOptions{
		PublicModel: t.PublicModel, Limits: t.Limits, Plan: t.Plan, IncludeUsage: t.IncludeUsage,
		Lossy: t.AllowLossyDrops || t.AllowPrivateReasoningDrop, StripLlamaSwapLoadingState: t.StripLlamaSwapLoadingState,
		UpstreamArray: upstreamArray, ClientArray: clientArray,
	}
	if from == DialectAnthropic {
		opts.Lossy, opts.OmitThinking = t.AllowGatewayBillingDrop, t.AllowPrivateReasoningDrop
	}
	return TranslateResponseStream(from, to, r, w, flush, opts)
}

func DecodeChatRequest(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectChat, DialectAnthropic, raw, RequestOptions{Limits: lim})
}

func DecodeChatForResponses(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectChat, DialectResponses, raw, RequestOptions{Limits: lim})
}

func DecodeChatForGemini(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectChat, DialectGemini, raw, RequestOptions{Limits: lim})
}

func DecodeAnthropicRequest(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return DecodeAnthropicRequestWithOptions(raw, lim, DefaultAnthropicDecodeOptions())
}

func DecodeAnthropicRequestWithOptions(raw []byte, lim Limits, o AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectChat, raw, RequestOptions{Limits: lim, StripClaudeBillingHeader: o.StripClaudeBillingHeader})
}

func DecodeAnthropicForResponses(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return DecodeAnthropicForResponsesWithOptions(raw, lim, DefaultAnthropicDecodeOptions())
}

func DecodeAnthropicForResponsesWithOptions(raw []byte, lim Limits, o AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectResponses, raw, RequestOptions{Limits: lim, StripClaudeBillingHeader: o.StripClaudeBillingHeader})
}

func DecodeAnthropicCountTokensForResponses(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectResponses, raw, RequestOptions{Limits: lim, CountTokens: true, StripClaudeBillingHeader: true})
}

func DecodeAnthropicForGemini(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return DecodeAnthropicForGeminiWithOptions(raw, lim, DefaultAnthropicDecodeOptions())
}

func DecodeAnthropicForGeminiWithOptions(raw []byte, lim Limits, o AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectGemini, raw, RequestOptions{Limits: lim, StripClaudeBillingHeader: o.StripClaudeBillingHeader})
}

func DecodeAnthropicCountTokensForGemini(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectGemini, raw, RequestOptions{Limits: lim, CountTokens: true, StripClaudeBillingHeader: true})
}

func DecodeResponsesRequest(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectResponses, DialectChat, raw, RequestOptions{Limits: lim})
}

func DecodeResponsesForAnthropic(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectResponses, DialectAnthropic, raw, RequestOptions{Limits: lim})
}

func DecodeResponsesForGemini(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectResponses, DialectGemini, raw, RequestOptions{Limits: lim})
}

func DecodeGeminiRequest(raw []byte, model string, stream bool, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectGemini, DialectChat, raw, RequestOptions{Limits: lim, Model: model, Stream: stream})
}

func DecodeGeminiForAnthropic(raw []byte, model string, stream bool, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectGemini, DialectAnthropic, raw, RequestOptions{Limits: lim, Model: model, Stream: stream})
}

func DecodeGeminiForResponses(raw []byte, model string, stream bool, lim Limits) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectGemini, DialectResponses, raw, RequestOptions{Limits: lim, Model: model, Stream: stream})
}

func TranslateChatJSONToAnthropic(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectChat, DialectAnthropic, raw, model, lim, ResponseOptions{})
}

func TranslateChatJSONToAnthropicWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectChat, DialectAnthropic, raw, model, lim, ResponseOptions{Lossy: drop})
}

type ChatToAnthropicSSETranslator testTranslator

func (t *ChatToAnthropicSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectChat, DialectAnthropic, false, false, r, w, flush)
}

func TranslateChatJSONToResponses(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectChat, DialectResponses, raw, model, lim, ResponseOptions{})
}

func TranslateChatJSONToResponsesWithPlan(raw []byte, model string, lim Limits, plan *ToolPlan) ([]byte, *RouterError) {
	return TranslateChatJSONToResponsesWithPlanAndPolicy(raw, model, lim, plan, false)
}

func TranslateChatJSONToResponsesWithPlanAndPolicy(raw []byte, model string, lim Limits, plan *ToolPlan, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectChat, DialectResponses, raw, model, lim, ResponseOptions{Lossy: drop, Plan: plan})
}

type ChatToResponsesSSETranslator testTranslator

func (t *ChatToResponsesSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectChat, DialectResponses, false, false, r, w, flush)
}

func TranslateChatJSONToGemini(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectChat, DialectGemini, raw, model, lim, ResponseOptions{})
}

type ChatToGeminiSSETranslator testTranslator

func (t *ChatToGeminiSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectChat, DialectGemini, false, false, r, w, flush)
}

type ChatToGeminiJSONArrayTranslator testTranslator

func (t *ChatToGeminiJSONArrayTranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectChat, DialectGemini, false, true, r, w, flush)
}

func TranslateAnthropicJSON(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectChat, raw, model, lim, ResponseOptions{})
}

func TranslateAnthropicJSONWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectChat, raw, model, lim, ResponseOptions{Lossy: drop})
}

func TranslateAnthropicJSONWithOptions(raw []byte, model string, lim Limits, policy AnthropicResponsePolicy) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectChat, raw, model, lim, anthropicOptions(policy))
}

func TranslateAnthropicJSONToChatWithPlan(raw []byte, model string, lim Limits, plan *ToolPlan) ([]byte, *RouterError) {
	return TranslateAnthropicJSONToChatWithPlanAndPolicy(raw, model, lim, plan, false)
}

func TranslateAnthropicJSONToChatWithPlanAndPolicy(raw []byte, model string, lim Limits, plan *ToolPlan, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectChat, raw, model, lim, ResponseOptions{Lossy: drop, Plan: plan})
}

type SSETranslator testTranslator

func (t *SSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectAnthropic, DialectChat, false, false, r, w, flush)
}

func TranslateAnthropicJSONToResponses(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectResponses, raw, model, lim, ResponseOptions{})
}

func TranslateAnthropicJSONToResponsesWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectResponses, raw, model, lim, ResponseOptions{Lossy: drop})
}

func TranslateAnthropicJSONToResponsesWithOptions(raw []byte, model string, lim Limits, policy AnthropicResponsePolicy) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectResponses, raw, model, lim, anthropicOptions(policy))
}

func TranslateAnthropicJSONToResponsesWithPlan(raw []byte, model string, lim Limits, plan *ToolPlan) ([]byte, *RouterError) {
	return TranslateAnthropicJSONToResponsesWithPlanAndPolicy(raw, model, lim, plan, false)
}

func TranslateAnthropicJSONToResponsesWithPlanAndPolicy(raw []byte, model string, lim Limits, plan *ToolPlan, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectResponses, raw, model, lim, ResponseOptions{Lossy: drop, Plan: plan})
}

type AnthropicToResponsesSSETranslator testTranslator

func (t *AnthropicToResponsesSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectAnthropic, DialectResponses, false, false, r, w, flush)
}

func TranslateAnthropicJSONToGemini(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectGemini, raw, model, lim, ResponseOptions{})
}

func TranslateAnthropicJSONToGeminiWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectGemini, raw, model, lim, ResponseOptions{Lossy: drop})
}

func TranslateAnthropicJSONToGeminiWithOptions(raw []byte, model string, lim Limits, policy AnthropicResponsePolicy) ([]byte, *RouterError) {
	return testTranslate(DialectAnthropic, DialectGemini, raw, model, lim, anthropicOptions(policy))
}

type AnthropicToGeminiSSETranslator testTranslator

func (t *AnthropicToGeminiSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectAnthropic, DialectGemini, false, false, r, w, flush)
}

type AnthropicToGeminiJSONArrayTranslator testTranslator

func (t *AnthropicToGeminiJSONArrayTranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectAnthropic, DialectGemini, false, true, r, w, flush)
}

func TranslateResponsesJSONToChat(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectResponses, DialectChat, raw, model, lim, ResponseOptions{})
}

func TranslateResponsesJSONToChatWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectResponses, DialectChat, raw, model, lim, ResponseOptions{Lossy: drop})
}

func TranslateResponsesJSONToChatWithPlan(raw []byte, model string, lim Limits, plan *ToolPlan) ([]byte, *RouterError) {
	return TranslateResponsesJSONToChatWithPlanAndPolicy(raw, model, lim, plan, false)
}

func TranslateResponsesJSONToChatWithPlanAndPolicy(raw []byte, model string, lim Limits, plan *ToolPlan, drop bool) ([]byte, *RouterError) {
	if plan == nil {
		plan = &ToolPlan{} // the Chat decoder always attaches one
	}
	return testTranslate(DialectResponses, DialectChat, raw, model, lim, ResponseOptions{Lossy: drop, Plan: plan})
}

type ResponsesToChatSSETranslator testTranslator

func (t *ResponsesToChatSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectResponses, DialectChat, false, false, r, w, flush)
}

func TranslateResponsesJSONToAnthropic(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectResponses, DialectAnthropic, raw, model, lim, ResponseOptions{})
}

func TranslateResponsesJSONToAnthropicWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectResponses, DialectAnthropic, raw, model, lim, ResponseOptions{Lossy: drop})
}

type ResponsesToAnthropicSSETranslator testTranslator

func (t *ResponsesToAnthropicSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectResponses, DialectAnthropic, false, false, r, w, flush)
}

func TranslateResponsesJSONToGemini(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectResponses, DialectGemini, raw, model, lim, ResponseOptions{})
}

func TranslateResponsesJSONToGeminiWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectResponses, DialectGemini, raw, model, lim, ResponseOptions{Lossy: drop})
}

type ResponsesToGeminiSSETranslator testTranslator

func (t *ResponsesToGeminiSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectResponses, DialectGemini, false, false, r, w, flush)
}

type ResponsesToGeminiJSONArrayTranslator testTranslator

func (t *ResponsesToGeminiJSONArrayTranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectResponses, DialectGemini, false, true, r, w, flush)
}

func TranslateGeminiJSONToChat(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectGemini, DialectChat, raw, model, lim, ResponseOptions{})
}

func TranslateGeminiJSONToChatWithPlan(raw []byte, model string, lim Limits, plan *ToolPlan) ([]byte, *RouterError) {
	return TranslateGeminiJSONToChatWithPlanAndPolicy(raw, model, lim, plan, false)
}

func TranslateGeminiJSONToChatWithPlanAndPolicy(raw []byte, model string, lim Limits, plan *ToolPlan, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectGemini, DialectChat, raw, model, lim, ResponseOptions{Lossy: drop, Plan: plan})
}

type GeminiToChatSSETranslator testTranslator

func (t *GeminiToChatSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectGemini, DialectChat, false, false, r, w, flush)
}

type GeminiToChatJSONArrayTranslator testTranslator

func (t *GeminiToChatJSONArrayTranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectGemini, DialectChat, true, false, r, w, flush)
}

func TranslateGeminiJSONToAnthropic(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectGemini, DialectAnthropic, raw, model, lim, ResponseOptions{})
}

func TranslateGeminiJSONToAnthropicWithPolicy(raw []byte, model string, lim Limits, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectGemini, DialectAnthropic, raw, model, lim, ResponseOptions{Lossy: drop})
}

type GeminiToAnthropicSSETranslator testTranslator

func (t *GeminiToAnthropicSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectGemini, DialectAnthropic, false, false, r, w, flush)
}

type GeminiToAnthropicJSONArrayTranslator testTranslator

func (t *GeminiToAnthropicJSONArrayTranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectGemini, DialectAnthropic, true, false, r, w, flush)
}

func TranslateGeminiJSONToResponses(raw []byte, model string, lim Limits) ([]byte, *RouterError) {
	return testTranslate(DialectGemini, DialectResponses, raw, model, lim, ResponseOptions{})
}

func TranslateGeminiJSONToResponsesWithPlan(raw []byte, model string, lim Limits, plan *ToolPlan) ([]byte, *RouterError) {
	return TranslateGeminiJSONToResponsesWithPlanAndPolicy(raw, model, lim, plan, false)
}

func TranslateGeminiJSONToResponsesWithPlanAndPolicy(raw []byte, model string, lim Limits, plan *ToolPlan, drop bool) ([]byte, *RouterError) {
	return testTranslate(DialectGemini, DialectResponses, raw, model, lim, ResponseOptions{Lossy: drop, Plan: plan})
}

type GeminiToResponsesSSETranslator testTranslator

func (t *GeminiToResponsesSSETranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectGemini, DialectResponses, false, false, r, w, flush)
}

type GeminiToResponsesJSONArrayTranslator testTranslator

func (t *GeminiToResponsesJSONArrayTranslator) Translate(r io.Reader, w io.Writer, flush func()) *RouterError {
	return testTranslator(*t).run(DialectGemini, DialectResponses, true, false, r, w, flush)
}

func DecodeAnthropicCountTokensForResponsesWithOptions(raw []byte, lim Limits, o AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectResponses, raw, RequestOptions{Limits: lim, CountTokens: true, StripClaudeBillingHeader: o.StripClaudeBillingHeader})
}

func DecodeAnthropicCountTokensForGeminiWithOptions(raw []byte, lim Limits, o AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return testDecode(DialectAnthropic, DialectGemini, raw, RequestOptions{Limits: lim, CountTokens: true, StripClaudeBillingHeader: o.StripClaudeBillingHeader})
}
