package telemetry

import (
	"testing"

	"github.com/arhammahajan/router/internal/upstreamerr"
)

func TestClassifyErrorDetailed(t *testing.T) {
	cases := []struct {
		name           string
		status         int
		clientCanceled bool
		upstreamClass  upstreamerr.Class
		routerErrCode  string
		wantClass      string
		wantDetail     string
	}{
		{
			name:          "pre_commit_502_upstream_response_invalid",
			status:        502,
			routerErrCode: "upstream_response_invalid",
			wantClass:     ErrClassUpstreamInvalid,
			wantDetail:    "Upstream response invalid",
		},
		{
			name:          "post_commit_200_upstream_response_invalid",
			status:        200,
			routerErrCode: "upstream_response_invalid",
			wantClass:     ErrClassUpstreamInvalid,
			wantDetail:    "Upstream response invalid",
		},
		{
			name:          "pre_commit_502_upstream_truncated",
			status:        502,
			routerErrCode: "upstream_truncated",
			wantClass:     ErrClassUpstreamTruncated,
			wantDetail:    "Upstream stream truncated",
		},
		{
			name:          "post_commit_200_upstream_truncated",
			status:        200,
			routerErrCode: "upstream_truncated",
			wantClass:     ErrClassUpstreamTruncated,
			wantDetail:    "Upstream stream truncated",
		},
		{
			name:          "pre_commit_504_upstream_stream_stalled",
			status:        504,
			routerErrCode: "upstream_stream_stalled",
			wantClass:     ErrClassStreamStalled,
			wantDetail:    "Upstream stream stalled",
		},
		{
			name:          "post_commit_200_upstream_stream_stalled",
			status:        200,
			routerErrCode: "upstream_stream_stalled",
			wantClass:     ErrClassStreamStalled,
			wantDetail:    "Upstream stream stalled",
		},
		{
			name:          "post_commit_200_request_deadline_exceeded",
			status:        200,
			routerErrCode: "request_deadline_exceeded",
			wantClass:     ErrClassTimeout,
			wantDetail:    "Upstream timeout",
		},
		{
			name:          "genuine_transport_reset_stays_upstream_reset",
			status:        502,
			routerErrCode: "upstream_reset",
			wantClass:     ErrClassUpstreamReset,
			wantDetail:    "Upstream connection error",
		},
		{
			name:          "empty_code_502_falls_back_to_upstream_reset",
			status:        502,
			routerErrCode: "",
			wantClass:     ErrClassUpstreamReset,
			wantDetail:    "Upstream connection error",
		},
		{
			name:          "post_commit_200_context_length_exceeded",
			status:        200,
			routerErrCode: "context_length_exceeded",
			wantClass:     ErrClassContextOverflow,
			wantDetail:    "Context window exceeded",
		},
		{
			name:          "upstream_class_fallback_for_quota_exhausted",
			status:        429,
			upstreamClass: upstreamerr.ClassQuotaExhausted,
			routerErrCode: "invalid_request_error",
			wantClass:     ErrClassQuotaExhausted,
			wantDetail:    "Upstream quota exhausted",
		},
		{
			name:           "client_canceled_wins_over_router_code",
			status:         502,
			clientCanceled: true,
			routerErrCode:  "upstream_response_invalid",
			wantClass:      ErrClassClientCanceled,
			wantDetail:     "Client closed request",
		},
		{
			name:          "clean_200_empty_code_is_none",
			status:        200,
			routerErrCode: "",
			wantClass:     ErrClassNone,
			wantDetail:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotClass, gotDetail := ClassifyErrorDetailed(tc.status, tc.clientCanceled, tc.upstreamClass, tc.routerErrCode)
			if gotClass != tc.wantClass || gotDetail != tc.wantDetail {
				t.Fatalf("ClassifyErrorDetailed(%d, %v, %q, %q) = (%q, %q), want (%q, %q)",
					tc.status, tc.clientCanceled, tc.upstreamClass, tc.routerErrCode,
					gotClass, gotDetail, tc.wantClass, tc.wantDetail)
			}
		})
	}
}

func TestRequestProbeRouterErrorCodeAndUsage(t *testing.T) {
	var nilProbe *RequestProbe
	nilProbe.SetRouterErrorCode("upstream_response_invalid")
	if got := nilProbe.RouterErrorCode(); got != "" {
		t.Fatalf("nil probe RouterErrorCode() = %q, want empty", got)
	}
	nilProbe.SetUsage(Usage{Input: 10})
	if _, ok := nilProbe.Usage(); ok {
		t.Fatal("nil probe Usage() reported ok=true")
	}

	p := &RequestProbe{}
	if _, ok := p.Usage(); ok {
		t.Fatal("fresh probe Usage() reported ok=true")
	}
	p.SetRouterErrorCode("upstream_response_invalid")
	p.SetRouterErrorCode("") // empty must not erase recorded code
	if got := p.RouterErrorCode(); got != "upstream_response_invalid" {
		t.Fatalf("RouterErrorCode() = %q, want upstream_response_invalid", got)
	}
	want := Usage{Input: 200, CacheRead: 100, CacheWrite: 50, CacheWrite1h: 25, Output: 30, Reasoning: 10}
	p.SetUsage(want)
	got, ok := p.Usage()
	if !ok || got != want {
		t.Fatalf("Usage() = (%+v, %v), want (%+v, true)", got, ok, want)
	}
}
