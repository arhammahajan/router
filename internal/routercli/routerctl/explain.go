package routerctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// ExplainRequest is the payload sent to POST /diagnostics/explain.
type ExplainRequest struct {
	Model     string            `json:"model"`
	Ingress   string            `json:"ingress,omitempty"`
	Body      json.RawMessage   `json:"body,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	UserAgent string            `json:"user_agent,omitempty"`
	Stream    *bool             `json:"stream,omitempty"`
}

// ExplainModel queries the authenticated POST /diagnostics/explain endpoint
// and returns the raw JSON explanation payload.
func ExplainModel(ctx context.Context, opts Options, req ExplainRequest) (json.RawMessage, error) {
	base := baseURL(opts)
	if base == "" {
		return nil, fmt.Errorf("no router URL configured")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode explain request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/diagnostics/explain", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("invalid router URL %q: %w", opts.Router.URL, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	authHeader(httpReq, opts.Router.APIKey)

	resp, err := httpClient(opts).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("post %s/diagnostics/explain: %w", base, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("post %s/diagnostics/explain: %w", base, err)
	}
	if resp.StatusCode != http.StatusOK {
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &env) == nil && (env.Error.Code != "" || env.Error.Message != "") {
			return nil, fmt.Errorf("explain failed (%d %s): %s", resp.StatusCode, env.Error.Code, env.Error.Message)
		}
		return nil, fmt.Errorf("post %s/diagnostics/explain: status %d", base, resp.StatusCode)
	}
	return json.RawMessage(body), nil
}
