package routerctl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	routerenv "github.com/arhammahajan/router/internal/routercli/env"
)

func TestExplainModelHTTP(t *testing.T) {
	var gotAuth string
	var gotReq ExplainRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/diagnostics/explain" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"requested_model":"m1","resolved":true}`))
	}))
	defer srv.Close()

	opts := Options{
		Router: routerenv.RouterSettings{URL: srv.URL, APIKey: "secret-key"},
	}
	raw, err := ExplainModel(context.Background(), opts, ExplainRequest{
		Model:   "m1",
		Ingress: "openai-responses",
	})
	if err != nil {
		t.Fatalf("ExplainModel failed: %v", err)
	}
	if gotAuth != "Bearer secret-key" || gotReq.Model != "m1" || gotReq.Ingress != "openai-responses" {
		t.Fatalf("unexpected request: auth=%q req=%+v", gotAuth, gotReq)
	}
	if !strings.Contains(string(raw), `"resolved":true`) {
		t.Fatalf("unexpected response: %s", raw)
	}
}

func TestExplainModelPreservesFallbacksPayload(t *testing.T) {
	want := `{"requested_model":"primary","resolved":true,"fallbacks":{"strategy":"quota","sticky_session":true,"sticky_session_ttl":600,"fallback_on_first_byte_timeout":true,"targets":[{"route":"b","resolved":true,"provider":"pb","upstream_model":"m-b","upstream_dialect":"gemini","mode":"translated","healthy":true,"quota_score":"0.250"}],"context_window_targets":[{"route":"cw","resolved":true,"provider":"pc","upstream_model":"m-c","upstream_dialect":"openai-responses","mode":"translated","healthy":true,"quota_score":"0.500"}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(want))
	}))
	defer srv.Close()

	opts := Options{
		Router: routerenv.RouterSettings{URL: srv.URL, APIKey: "secret-key"},
	}
	raw, err := ExplainModel(context.Background(), opts, ExplainRequest{Model: "primary", Ingress: "anthropic"})
	if err != nil {
		t.Fatalf("ExplainModel failed: %v", err)
	}
	var doc struct {
		Fallbacks *struct {
			Strategy                   string  `json:"strategy"`
			StickySession              bool    `json:"sticky_session"`
			StickySessionTTL           float64 `json:"sticky_session_ttl"`
			FallbackOnFirstByteTimeout bool    `json:"fallback_on_first_byte_timeout"`
			Targets                    []struct {
				Route      string `json:"route"`
				QuotaScore string `json:"quota_score"`
			} `json:"targets"`
			ContextWindowTargets []struct {
				Route      string `json:"route"`
				QuotaScore string `json:"quota_score"`
			} `json:"context_window_targets"`
		} `json:"fallbacks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Fallbacks == nil || doc.Fallbacks.Strategy != "quota" || !doc.Fallbacks.StickySession ||
		doc.Fallbacks.StickySessionTTL != 600 || !doc.Fallbacks.FallbackOnFirstByteTimeout ||
		len(doc.Fallbacks.Targets) != 1 || doc.Fallbacks.Targets[0].QuotaScore != "0.250" ||
		len(doc.Fallbacks.ContextWindowTargets) != 1 || doc.Fallbacks.ContextWindowTargets[0].QuotaScore != "0.500" {
		t.Fatalf("unexpected fallbacks payload: %+v", doc.Fallbacks)
	}
}
