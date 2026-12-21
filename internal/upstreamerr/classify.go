// Package upstreamerr classifies bounded upstream HTTP and in-stream error
// payloads into deterministic retry and telemetry classes, extracts optional
// Google RetryInfo delays, and parses integer-only token counts from context
// overflow messages.
//
// Privacy invariant: raw upstream error text is inspected only inside this
// package to determine a closed Class enum, a RetryDelay, and optional
// positive integer token counts. Raw upstream text is never returned to
// callers or forwarded into translated responses or telemetry.
package upstreamerr

import (
	"cmp"
	"encoding/json"
	"html"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Class is the closed normalized upstream failure category.
type Class string

const (
	ClassContextOverflow Class = "context_overflow"
	ClassContentFilter   Class = "content_filter"
	ClassQuotaExhausted  Class = "quota_exhausted"
	ClassAuth            Class = "auth"
	ClassRateLimit       Class = "rate_limit"
	ClassOverloaded      Class = "overloaded"
	ClassOther           Class = "other"
)

// OverflowLimits holds strictly positive integer token counts extracted from
// an upstream context-overflow message (prompt tokens N and model maximum M).
// No other upstream text is ever retained.
type OverflowLimits struct {
	PromptTokens int64
	MaxTokens    int64
}

// HasCounts reports whether both positive integer counts were extracted.
func (o OverflowLimits) HasCounts() bool {
	return o.PromptTokens > 0 && o.MaxTokens > 0
}

// Classification is the body-aware classification of one upstream error.
type Classification struct {
	Class        Class
	NonRetryable bool
	// RetryDelay is the wait suggested by a Google API google.rpc.RetryInfo
	// detail, populated only when no Retry-After header is present.
	RetryDelay time.Duration
	// Overflow carries positive integer counts when Class == ClassContextOverflow
	// and both counts could be parsed unambiguously from the upstream message.
	Overflow OverflowLimits
}

// Classify inspects status, response headers (may be nil), and a bounded
// upstream error body to determine the error class, whether retrying is
// futile (NonRetryable), any Google RetryInfo delay, and integer-only
// overflow token counts.
func Classify(status int, header http.Header, body []byte) Classification {
	code, message := parseErrorBody(body)
	if header != nil {
		code = cmp.Or(awsErrorType(header.Get("X-Amzn-ErrorType")), code)
	}

	var cls Classification
	if class, ok := classifyVendor(status, code, message); ok {
		cls.Class = class
	} else {
		cls.Class = classifyStatus(status)
	}
	cls.NonRetryable = isNonRetryableClass(cls.Class)

	if cls.Class == ClassContextOverflow {
		cls.Overflow = extractOverflowLimits(message)
	}

	if header == nil || strings.TrimSpace(header.Get("Retry-After")) == "" {
		cls.RetryDelay = googleRetryDelay(body)
	}
	return cls
}

// ClassifyBody classifies an in-band stream error payload where no HTTP status
// or response headers are available.
func ClassifyBody(body []byte) Classification {
	return Classify(0, nil, body)
}

func isNonRetryableClass(c Class) bool {
	switch c {
	case ClassContextOverflow, ClassContentFilter, ClassQuotaExhausted, ClassAuth:
		return true
	default:
		return false
	}
}

func classifyStatus(status int) Class {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ClassAuth
	case http.StatusPaymentRequired:
		return ClassQuotaExhausted
	case http.StatusTooManyRequests:
		return ClassRateLimit
	case http.StatusServiceUnavailable, 529:
		return ClassOverloaded
	default:
		return ClassOther
	}
}

// phraseRule requires every lowercased word/substring to appear in the error
// haystack, optionally constrained to specific HTTP status codes.
type phraseRule struct {
	words    []string
	statuses map[int]bool // nil or empty matches any status
}

func matchesPhraseRules(status int, haystack string, rules []phraseRule) bool {
	for _, r := range rules {
		if len(r.statuses) > 0 && !r.statuses[status] {
			continue
		}
		if containsAll(haystack, r.words) {
			return true
		}
	}
	return false
}

// classifyVendor detects deterministic rejections signaled by vendor error
// codes or fixed messages, including errors whose HTTP status a proxy rewrote
// to a retryable 429 or 5xx. Context overflow is checked first because
// OpenRouter reports it alongside invalid_prompt (a content-filter code).
func classifyVendor(status int, code, message string) (Class, bool) {
	haystack := strings.ToLower(code + " " + message)

	// Exclude parameter-validation errors (e.g. OpenAI "user" param max 64
	// chars) that look superficially like length errors.
	if !isParamLengthValidation(haystack) {
		// Zhipu's numeric code 1261 must match exactly to avoid matching
		// arbitrary token counts or request IDs.
		if code == "1261" ||
			containsAny(haystack, contextOverflowTokens) ||
			matchesPhraseRules(status, haystack, contextOverflowPhrases) {
			return ClassContextOverflow, true
		}
	}

	if containsAny(haystack, contentFilterTokens) ||
		matchesPhraseRules(status, haystack, contentFilterPhrases) {
		return ClassContentFilter, true
	}

	if containsAny(haystack, quotaTokens) ||
		matchesPhraseRules(status, haystack, quotaPhrases) {
		return ClassQuotaExhausted, true
	}

	if containsAny(haystack, authTokens) ||
		matchesPhraseRules(status, haystack, authPhrases) {
		return ClassAuth, true
	}

	if containsAny(haystack, rateLimitTokens) ||
		matchesPhraseRules(status, haystack, rateLimitPhrases) {
		return ClassRateLimit, true
	}

	if containsAny(haystack, overloadedTokens) ||
		matchesPhraseRules(status, haystack, overloadedPhrases) {
		return ClassOverloaded, true
	}

	return "", false
}

func isParamLengthValidation(haystack string) bool {
	if strings.Contains(haystack, "string_above_max_length") {
		return true
	}
	return strings.Contains(haystack, "invalid 'user'") && strings.Contains(haystack, "string too long")
}

// contextOverflowTokens are vendor error codes and fixed messages for inputs
// that exceed the model's context window across OpenAI, OpenRouter, Anthropic,
// Bedrock/Mantle, Gemini, DeepSeek, xAI, DashScope, MiniMax, Zhipu, llama.cpp
// and Ollama.
var contextOverflowTokens = []string{
	"context_length_exceeded",
	"maximum context length",
	"exceeds the context window",
	"input tokens exceed the configured limit",
	"prompt is too long",
	"exceed context limit",
	"input is too long for requested model",
	"too many total text bytes",
	"input token count",
	"maximum prompt length",
	"range of input length",
	"context window exceeds limit",
	"prompt too long",
	"prompt exceeds max length",
	"prompt 超长",
	"longer than the context length",
	"exceeds the context length",
	"model's maximum context limit",
	"is longer than the model's context length",
	"`inputs` tokens + `max_new_tokens` must be",
	"exceeds the available context size",
	"exceeds the maximum number of tokens allowed",
	"exceed model maximum",
}

var contextOverflowPhrases = []phraseRule{
	{words: []string{"current length is", "while limit is"}},
	{words: []string{"maximum input length is", "tokens"}},
	{words: []string{"input too long:", "input tokens, limit is"}},
	{words: []string{"prompt tokens", "exceed", "maximum"}},
	// OpenCode Go / Hunyuan: "Input tokens (1300024) exceed the configured limit 960000."
	{words: []string{"input tokens (", "exceed the configured limit"}},
}

// contentFilterTokens are stable vendor codes and fixed messages for content
// moderation rejections across Azure, OpenAI, Anthropic, Zhipu, and DashScope.
var contentFilterTokens = []string{
	"content_filter",
	"content_policy",
	"sensitive_words",
	"data_inspection_failed",
	"datainspectionfailed",
	"invalid_prompt",
	"content filtering policy",
	"responsibleaipolicyviolation",
	"your request was rejected as a result of our safety system",
	"your task failed as a result of our safety system",
}

var contentFilterPhrases = []phraseRule{
	{
		statuses: map[int]bool{400: true, 422: true, 451: true},
		words:    []string{"filtered", "content management"},
	},
}

// quotaTokens are billing and hard-quota rejections not cleared by retrying:
// OpenAI's insufficient_quota (sent with 429) and successors, Anthropic's low
// credit balance, and Bedrock's ServiceQuotaExceededException (sent with 400).
// Generic "quota exceeded" is deliberately excluded so Gemini's per-minute
// 429 RESOURCE_EXHAUSTED rate limits remain retryable.
var quotaTokens = []string{
	"insufficient_quota",
	"credit_balance_exhausted",
	"spend_limit_exceeded",
	"usage_limit_exceeded",
	"servicequotaexceededexception",
	"billing_error",
	"billing_hard_limit_reached",
	"billing_not_active",
	"credit balance is too low",
	"exceeded your current quota",
}

var quotaPhrases = []phraseRule{
	{
		statuses: map[int]bool{400: true, 402: true, 429: true},
		words:    []string{"insufficient", "quota"},
	},
	{
		statuses: map[int]bool{400: true, 402: true, 429: true},
		words:    []string{"spending limit", "exceeded"},
	},
}

// authTokens are invalid-credential rejections, including ones sent with HTTP
// 400 by Gemini (API_KEY_INVALID) and xAI ("Incorrect API key provided").
var authTokens = []string{
	"api key not valid",
	"api_key_invalid",
	"incorrect api key",
	"invalid_api_key",
	"authentication_error",
	"permission_error",
}

var authPhrases = []phraseRule{
	{
		statuses: map[int]bool{400: true, 401: true, 403: true},
		words:    []string{"invalid", "api key"},
	},
}

var rateLimitTokens = []string{
	"rate_limit_error",
	"rate_limit_exceeded",
	"too_many_requests",
	"throttlingexception",
}

var rateLimitPhrases = []phraseRule{
	{
		statuses: map[int]bool{0: true, 429: true},
		words:    []string{"resource_exhausted"},
	},
}

var overloadedTokens = []string{
	"overloaded_error",
	"server_is_overloaded",
	"service_unavailable_error",
	"serviceunavailableexception",
}

var overloadedPhrases = []phraseRule{
	{
		statuses: map[int]bool{500: true, 502: true, 503: true, 529: true},
		words:    []string{"overloaded"},
	},
}

func containsAny(haystack string, tokens []string) bool {
	for _, token := range tokens {
		if strings.Contains(haystack, token) {
			return true
		}
	}
	return false
}

func containsAll(haystack string, words []string) bool {
	for _, word := range words {
		if !strings.Contains(haystack, word) {
			return false
		}
	}
	return true
}

// parseErrorBody extracts the vendor error code and message from JSON error
// envelopes (OpenAI, Anthropic, Gemini, OpenRouter metadata.raw, Responses
// response.failed, AWS top-level, RFC 9457 Problem Details) or shortens an
// HTML proxy error page to its <title>.
func parseErrorBody(rawBody []byte) (string, string) {
	body := strings.TrimSpace(string(rawBody))
	if body == "" {
		return "", ""
	}
	var payload map[string]any
	if json.Unmarshal([]byte(body), &payload) != nil || payload == nil {
		return "", pageTitle(body)
	}

	switch e := payload["error"].(type) {
	case string:
		return "", strings.TrimSpace(e)
	case map[string]any:
		return extractErrorMap(e, body)
	case nil:
		// OpenAI Responses in-band response.failed envelope nests error under response.error.
		if respObj, ok := payload["response"].(map[string]any); ok {
			if respErr, ok := respObj["error"].(map[string]any); ok {
				return extractErrorMap(respErr, body)
			}
		}
		code := cmp.Or(
			stringField(payload, "code"),
			numericCode1261(payload, "code"),
			stringField(payload, "type"),
			stringField(payload, "status"),
		)
		msg := cmp.Or(
			stringField(payload, "message"),
			stringField(payload, "Message"),
			problemMessage(payload),
			body,
		)
		return code, msg
	default:
		return "", body
	}
}

func extractErrorMap(e map[string]any, fallbackBody string) (string, string) {
	meta, _ := e["metadata"].(map[string]any)
	// OpenRouter uses a numeric code and names the failure in metadata;
	// Anthropic names it in type alone, Google in status.
	code := cmp.Or(
		stringField(e, "code"),
		numericCode1261(e, "code"),
		stringField(meta, "error_type"),
		stringField(e, "type"),
		stringField(e, "status"),
	)
	msg := stringField(e, "message")
	// Include structured Google ErrorInfo reasons (e.g. API_KEY_INVALID) in
	// the inspected message so vendor auth/quota tokens match even when the
	// human message is brief.
	if details, ok := e["details"].([]any); ok {
		for _, item := range details {
			dm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if reason := stringField(dm, "reason"); reason != "" {
				if msg == "" {
					msg = reason
				} else if !strings.Contains(msg, reason) {
					msg += " " + reason
				}
			}
		}
	}
	// Aggregator gateways (OpenRouter) wrap the upstream provider's real error
	// under error.metadata.raw while error.message is a generic placeholder.
	if raw := stringField(meta, "raw"); raw != "" {
		if pn := stringField(meta, "provider_name"); pn != "" {
			raw = pn + ": " + raw
		}
		if msg == "" {
			msg = raw
		} else {
			msg += " — " + raw
		}
	}
	return code, cmp.Or(msg, fallbackBody)
}

func numericCode1261(m map[string]any, key string) string {
	if n, ok := m[key].(float64); ok && n == 1261 {
		return "1261"
	}
	return ""
}

// awsErrorType extracts the exception name from an AWS X-Amzn-ErrorType header
// formatted as "Name:url" or "namespace#Name".
func awsErrorType(header string) string {
	name, _, _ := strings.Cut(header, ":")
	if _, after, ok := strings.Cut(name, "#"); ok {
		name = after
	}
	return strings.TrimSpace(name)
}

var titleTag = regexp.MustCompile(`(?is)^<(?:!doctype\s+html|html).*?<title[^>]*>(.*?)</title>`)

// pageTitle shortens an HTML proxy/CDN error page to its <title>; any other
// body is returned unchanged.
func pageTitle(body string) string {
	m := titleTag.FindStringSubmatch(body)
	if m == nil {
		return body
	}
	if title := strings.Join(strings.Fields(html.UnescapeString(m[1])), " "); title != "" {
		return title
	}
	return body
}

// problemMessage extracts title/detail from an RFC 9457 Problem Details JSON
// document, returning empty for any other payload.
func problemMessage(payload map[string]any) string {
	title, detail := stringField(payload, "title"), stringField(payload, "detail")
	if title != "" && detail != "" {
		return title + " — " + detail
	}
	return cmp.Or(title, detail)
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

// googleRetryDelay reads retryDelay from a Google API error body's
// error.details[] entry with @type "type.googleapis.com/google.rpc.RetryInfo".
func googleRetryDelay(body []byte) time.Duration {
	if len(body) == 0 {
		return 0
	}
	var payload struct {
		Error struct {
			Details []struct {
				Type       string `json:"@type"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return 0
	}
	for _, d := range payload.Error.Details {
		if d.Type != "type.googleapis.com/google.rpc.RetryInfo" {
			continue
		}
		if delay := parseGoogleDuration(d.RetryDelay); delay > 0 {
			return delay
		}
	}
	return 0
}

// parseGoogleDuration parses a protobuf JSON duration string such as "17s" or
// "17.5s". Enormous valid positive durations saturate to math.MaxInt64 rather
// than being ignored as zero so deadline checks treat them as unaffordable.
func parseGoogleDuration(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d > 0 {
			return d
		}
		return 0
	}
	// Check for overflow on a valid positive protobuf seconds string "<int>[.<frac>]s".
	if !strings.HasSuffix(s, "s") || len(s) < 2 {
		return 0
	}
	num := s[:len(s)-1]
	whole, frac, hasDot := strings.Cut(num, ".")
	if whole == "" || !allASCII(whole) || (hasDot && (frac == "" || !allASCII(frac))) {
		return 0
	}
	if strings.TrimLeft(whole, "0") == "" && strings.TrimLeft(frac, "0") == "" {
		return 0
	}
	return time.Duration(math.MaxInt64)
}

func allASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type overflowPattern struct {
	re       *regexp.Regexp
	maxFirst bool // true when capture group 1 is max and group 2 is prompt
}

var overflowPatterns = []overflowPattern{
	// Anthropic: "prompt is too long: 210000 tokens > 200000 maximum"
	{re: regexp.MustCompile(`(?i)prompt is too long:\s*(\d+)\s*tokens\s*>\s*(\d+)\s*maximum`)},
	// Bedrock Mantle: "prompt tokens (150000) exceed model maximum (128000)"
	{re: regexp.MustCompile(`(?i)prompt tokens\s*\((\d+)\)\s*exceed\s*model\s*maximum\s*\((\d+)\)`)},
	// OpenAI / DeepSeek / vLLM: "This model's maximum context length is 128000 tokens. However, your messages resulted in 150000 tokens."
	// or "This model's maximum context length is 8192 tokens. However, you requested 10000 tokens..."
	{re: regexp.MustCompile(`(?i)maximum context length is\s*(\d+)\s*tokens[^\n]{0,120}?\b(?:resulted in|requested)\s*(\d+)\s*tokens`), maxFirst: true},
	// Gemini: "The input token count (1050000) exceeds the maximum number of tokens allowed (1048576)."
	{re: regexp.MustCompile(`(?i)input token count\s*\((\d+)\)\s*exceeds the maximum number of tokens allowed\s*\((\d+)\)`)},
	// Cerebras: "Current length is 10000 while limit is 8192"
	{re: regexp.MustCompile(`(?i)current length is\s*(\d+)\s*while limit is\s*(\d+)`)},
	// Generic: "Input too long: 10000 input tokens, limit is 8192"
	{re: regexp.MustCompile(`(?i)input too long:\s*(\d+)\s*input tokens,\s*limit is\s*(\d+)`)},
	// OpenCode Go / Hunyuan: "Input tokens (1300024) exceed the configured limit 960000."
	{re: regexp.MustCompile(`(?i)input tokens\s*\((\d+)\)\s*exceed the configured limit\s*(\d+)`)},
	// llama.cpp: "request (10000 tokens) exceeds the available context size (8192 tokens)"
	{re: regexp.MustCompile(`(?i)request\s*\((\d+)\s*tokens\)\s*exceeds the available context size\s*\((\d+)\s*tokens\)`)},
}

// extractOverflowLimits extracts strictly positive integer (prompt, max) token
// counts from known provider overflow messages. Returns zero value when counts
// cannot be parsed unambiguously.
func extractOverflowLimits(message string) OverflowLimits {
	if message == "" {
		return OverflowLimits{}
	}
	for _, p := range overflowPatterns {
		m := p.re.FindStringSubmatch(message)
		if len(m) != 3 {
			continue
		}
		g1, err1 := strconv.ParseInt(m[1], 10, 64)
		g2, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 != nil || err2 != nil || g1 <= 0 || g2 <= 0 {
			continue
		}
		if p.maxFirst {
			return OverflowLimits{PromptTokens: g2, MaxTokens: g1}
		}
		return OverflowLimits{PromptTokens: g1, MaxTokens: g2}
	}
	return OverflowLimits{}
}
