package upstreamerr

import (
	"math"
	"net/http"
	"testing"
	"time"
)

func TestClassifyTable(t *testing.T) {
	cases := []struct {
		name             string
		status           int
		header           http.Header
		body             string
		wantClass        Class
		wantNonRetryable bool
		wantPrompt       int64
		wantMax          int64
		wantDelay        time.Duration
	}{
		// --- OpenAI ---
		{
			name:             "openai_context_length_exceeded_chat",
			status:           400,
			body:             `{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 150000 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       150000,
			wantMax:          128000,
		},
		{
			name:             "openai_context_length_exceeded_requested",
			status:           400,
			body:             `{"error":{"message":"This model's maximum context length is 8192 tokens. However, you requested 10240 tokens (9000 in the messages, 1240 in the completion).","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       10240,
			wantMax:          8192,
		},
		{
			name:             "openai_responses_context_window",
			status:           400,
			body:             `{"error":{"message":"Your input exceeds the context window of this model. Please adjust your input and try again.","type":"invalid_request_error","param":"input","code":"context_length_exceeded"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
		},
		{
			name:             "openai_429_insufficient_quota",
			status:           429,
			body:             `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`,
			wantClass:        ClassQuotaExhausted,
			wantNonRetryable: true,
		},
		{
			name:             "openai_429_plain_rate_limit",
			status:           429,
			body:             `{"error":{"message":"Rate limit reached for gpt-4o on requests per min (RPM)","type":"requests","code":"rate_limit_exceeded"}}`,
			wantClass:        ClassRateLimit,
			wantNonRetryable: false,
		},
		{
			name:             "openai_content_policy_violation",
			status:           400,
			body:             `{"error":{"message":"Your request was rejected as a result of our safety system.","type":"invalid_request_error","code":"content_policy_violation"}}`,
			wantClass:        ClassContentFilter,
			wantNonRetryable: true,
		},
		{
			name:             "openai_user_param_string_above_max_length_not_overflow",
			status:           400,
			body:             `{"error":{"message":"Invalid 'user': string too long. Expected a string with maximum length 64.","type":"invalid_request_error","param":"user","code":"string_above_max_length"}}`,
			wantClass:        ClassOther,
			wantNonRetryable: false,
		},

		// --- Anthropic ---
		{
			name:             "anthropic_prompt_is_too_long_with_counts",
			status:           400,
			body:             `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       210000,
			wantMax:          200000,
		},
		{
			name:             "anthropic_content_filtering_policy",
			status:           400,
			body:             `{"type":"error","error":{"type":"invalid_request_error","message":"Output blocked by content filtering policy"}}`,
			wantClass:        ClassContentFilter,
			wantNonRetryable: true,
		},
		{
			name:             "anthropic_credit_balance_low",
			status:           400,
			body:             `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`,
			wantClass:        ClassQuotaExhausted,
			wantNonRetryable: true,
		},
		{
			name:             "anthropic_overloaded_529",
			status:           529,
			body:             `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			wantClass:        ClassOverloaded,
			wantNonRetryable: false,
		},

		// --- Gemini ---
		{
			name:             "gemini_input_token_count_overflow",
			status:           400,
			body:             `{"error":{"code":400,"message":"The input token count (1050000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       1050000,
			wantMax:          1048576,
		},
		{
			name:             "gemini_400_api_key_invalid",
			status:           400,
			body:             `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`,
			wantClass:        ClassAuth,
			wantNonRetryable: true,
		},
		{
			name:             "gemini_429_resource_exhausted_with_retry_info",
			status:           429,
			body:             `{"error":{"code":429,"message":"Quota exceeded for quota metric 'Generate Content API requests per minute'.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17s"}]}}`,
			wantClass:        ClassRateLimit,
			wantNonRetryable: false,
			wantDelay:        17 * time.Second,
		},
		{
			name:             "gemini_429_retry_info_fractional_seconds",
			status:           429,
			body:             `{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2.5s"}]}}`,
			wantClass:        ClassRateLimit,
			wantNonRetryable: false,
			wantDelay:        2500 * time.Millisecond,
		},
		{
			name:             "gemini_429_retry_after_header_overrides_retry_info",
			status:           429,
			header:           http.Header{"Retry-After": []string{"5"}},
			body:             `{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17s"}]}}`,
			wantClass:        ClassRateLimit,
			wantNonRetryable: false,
			wantDelay:        0,
		},
		{
			name:             "gemini_429_retry_info_overflow_saturates",
			status:           429,
			body:             `{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"999999999999999999999s"}]}}`,
			wantClass:        ClassRateLimit,
			wantNonRetryable: false,
			wantDelay:        time.Duration(math.MaxInt64),
		},

		// --- DeepSeek ---
		{
			name:             "deepseek_context_length",
			status:           400,
			body:             `{"error":{"message":"This model's maximum context length is 65536 tokens. However, you requested 70000 tokens in the messages, Please reduce the length of the messages.","type":"invalid_request_error","code":"invalid_request_error"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       70000,
			wantMax:          65536,
		},

		// --- OpenRouter wrapped ---
		{
			name:             "openrouter_wrapped_overflow_beats_invalid_prompt",
			status:           400,
			body:             `{"error":{"code":400,"message":"Provider returned error","metadata":{"error_type":"invalid_prompt","provider_name":"Anthropic","raw":"{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"prompt is too long: 205000 tokens > 200000 maximum\"}}"}}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       205000,
			wantMax:          200000,
		},
		{
			name:             "openrouter_wrapped_502_context_overflow_non_retryable",
			status:           502,
			body:             `{"error":{"code":502,"message":"Provider returned error","metadata":{"provider_name":"DeepSeek","raw":"input tokens exceed the configured limit"}}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
		},

		{
			name:             "opencode_go_cliproxyapi_input_tokens_exceed_configured_limit",
			status:           400,
			body:             `{"error":{"message":"Upstream request failed: [400001] Input tokens (1300024) exceed the configured limit 960000. Please reduce the length of the messages.","type":"invalid_request_error"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       1300024,
			wantMax:          960000,
		},

		// --- Bedrock / Mantle ---
		{
			name:             "bedrock_mantle_prompt_tokens_exceed_model_maximum",
			status:           400,
			body:             `{"error":{"type":"validation_error","message":"prompt tokens (145000) exceed model maximum (128000)"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       145000,
			wantMax:          128000,
		},
		{
			name:             "bedrock_converse_input_too_long",
			status:           400,
			header:           http.Header{"X-Amzn-Errortype": []string{"ValidationException:http://internal.amazon.com/coral/com.amazon.bedrock/"}},
			body:             `{"message":"Input is too long for requested model."}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
		},
		{
			name:             "bedrock_service_quota_exceeded_header",
			status:           400,
			header:           http.Header{"X-Amzn-Errortype": []string{"com.amazon.bedrock#ServiceQuotaExceededException"}},
			body:             `{"message":"Your account has reached the limit."}`,
			wantClass:        ClassQuotaExhausted,
			wantNonRetryable: true,
		},

		// --- Proxy-rewritten 5xx & HTML error pages ---
		{
			name:             "proxy_rewritten_500_context_overflow_non_retryable",
			status:           500,
			body:             `{"error":{"message":"This model's maximum context length is 32768 tokens. However, your messages resulted in 40000 tokens."}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       40000,
			wantMax:          32768,
		},
		{
			name:             "html_proxy_502_bad_gateway_stays_retryable_other",
			status:           502,
			body:             `<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body><center><h1>502 Bad Gateway</h1></center></body></html>`,
			wantClass:        ClassOther,
			wantNonRetryable: false,
		},
		{
			name:             "html_proxy_503_overloaded_stays_retryable",
			status:           503,
			body:             `<html><head><title>503 Service Temporarily Unavailable</title></head><body>Busy</body></html>`,
			wantClass:        ClassOverloaded,
			wantNonRetryable: false,
		},

		// --- Zhipu exact numeric/string code 1261 ---
		{
			name:             "zhipu_code_1261_string",
			status:           400,
			body:             `{"error":{"code":"1261","message":"Input parameter error"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
		},
		{
			name:             "zhipu_code_1261_number",
			status:           400,
			body:             `{"error":{"code":1261,"message":"Input parameter error"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
		},
		{
			name:             "unrelated_message_containing_1261_not_overflow",
			status:           500,
			body:             `{"error":{"code":"internal_error","message":"request id 1261 failed"}}`,
			wantClass:        ClassOther,
			wantNonRetryable: false,
		},

		// --- Status-constrained phrases and status fallbacks ---
		{
			name:             "status_401_fallback_auth",
			status:           401,
			body:             `{"error":{"message":"Unauthorized"}}`,
			wantClass:        ClassAuth,
			wantNonRetryable: true,
		},
		{
			name:             "status_402_fallback_quota",
			status:           402,
			body:             `{"error":{"message":"Payment required"}}`,
			wantClass:        ClassQuotaExhausted,
			wantNonRetryable: true,
		},
		{
			name:             "responses_inband_failed_overflow",
			status:           0,
			body:             `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
		},
		{
			name:             "llama_cpp_context_size",
			status:           400,
			body:             `{"error":{"message":"request (12000 tokens) exceeds the available context size (8192 tokens), try increasing it","type":"exceed_context_size_error"}}`,
			wantClass:        ClassContextOverflow,
			wantNonRetryable: true,
			wantPrompt:       12000,
			wantMax:          8192,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.status, tc.header, []byte(tc.body))
			if got.Class != tc.wantClass {
				t.Errorf("Class = %q, want %q", got.Class, tc.wantClass)
			}
			if got.NonRetryable != tc.wantNonRetryable {
				t.Errorf("NonRetryable = %v, want %v", got.NonRetryable, tc.wantNonRetryable)
			}
			if got.Overflow.PromptTokens != tc.wantPrompt || got.Overflow.MaxTokens != tc.wantMax {
				t.Errorf("Overflow = %+v, want {%d %d}", got.Overflow, tc.wantPrompt, tc.wantMax)
			}
			if got.RetryDelay != tc.wantDelay {
				t.Errorf("RetryDelay = %v, want %v", got.RetryDelay, tc.wantDelay)
			}
		})
	}
}
