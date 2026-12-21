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
