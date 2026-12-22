package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
)

// ForwardRequest is one opaque request for an API the router does not
// interpret. Exactly one of Body (replayable) and Stream (sent once) is used.
type ForwardRequest struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
	Stream  io.Reader
	Length  int64 // of Stream; -1 when unknown
}

// Forward sends req and returns the upstream response with its body open,
// whatever the status: callers relay it unchanged. Replayable requests are
// retried under the configured policy, before anything reached the client.
// The caller closes the body, which also ends the attempt's deadline.
func (c *Client) Forward(ctx context.Context, p *config.Provider, retry config.Retry, req ForwardRequest) (*http.Response, *protocol.RouterError) {
	for attempt := 1; ; attempt++ {
		resp, preSend, rerr := c.forwardOnce(ctx, p, req)
		last := attempt >= retry.MaxAttempts || req.Stream != nil
		if rerr != nil {
			if last || !preSend || !retry.ConnectErrors {
				return nil, rerr
			}
		} else if last || !retryableStatus(retry, resp.StatusCode) {
			return resp, nil
		}
		wait := backoff(retry, attempt)
		if resp != nil {
			wait = max(wait, parseRetryAfter(resp.Header.Get("Retry-After")))
		}
		if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
			if resp != nil {
				return resp, nil // the refusal itself is the best answer left
			}
			return nil, rerr
		}
		if resp != nil {
			resp.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctxErr(ctx)
		case <-time.After(wait):
		}
	}
}

func (c *Client) forwardOnce(ctx context.Context, p *config.Provider, req ForwardRequest) (resp *http.Response, preSend bool, rerr *protocol.RouterError) {
	cancel := context.CancelFunc(func() {})
	if p.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.Timeout*float64(time.Second)))
	}
	fail := func(preSend bool, rerr *protocol.RouterError) (*http.Response, bool, *protocol.RouterError) {
		cancel()
		return nil, preSend, rerr
	}
	var body io.Reader
	if req.Stream != nil {
		body = req.Stream
	} else if len(req.Body) > 0 {
		body = bytes.NewReader(req.Body)
	}
	out, err := http.NewRequestWithContext(ctx, req.Method, req.URL, body)
	if err != nil {
		return fail(false, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamReset, Msg: "Upstream request failed"})
	}
	if req.Stream != nil {
		out.ContentLength = req.Length
	}
	out.GetBody = nil // no hidden replay
	for name, value := range req.Headers {
		out.Header.Set(name, value)
	}
	res, err := c.http.Do(out)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || isTimeout(err) || os.IsTimeout(err) {
			return fail(false, &protocol.RouterError{Status: 504, Code: "request_deadline_exceeded",
				Msg: "Overall upstream request deadline exceeded; the request may have been accepted and billed."})
		}
		return fail(isPreSend(err), &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamReset, Msg: "Upstream request failed"})
	}
	if isRedirect(res.StatusCode) {
		res.Body.Close()
		return fail(false, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream redirect refused"})
	}
	res.Body = &streamBody{rc: res.Body, cancel: cancel}
	// The request asked for identity; undo gzip from upstreams that ignore it,
	// since Content-Encoding does not travel downstream.
	switch strings.ToLower(strings.TrimSpace(res.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		gr, err := gzip.NewReader(res.Body)
		if err != nil {
			res.Body.Close()
			return nil, false, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamTruncated, Msg: "Upstream response was truncated"}
		}
		res.Body = &gunzipBody{Reader: gr, raw: res.Body}
		res.ContentLength = -1
	default:
		res.Body.Close()
		return nil, false, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream response encoding is not supported"}
	}
	return res, false, nil
}

type gunzipBody struct {
	*gzip.Reader
	raw io.Closer
}

func (g *gunzipBody) Close() error {
	g.Reader.Close()
	return g.raw.Close()
}

// ProxyWebSocket upgrades the client connection and joins it to target. The
// frames are opaque. onError writes the refusal when no upgrade happened.
func (c *Client) ProxyWebSocket(w http.ResponseWriter, r *http.Request, target *url.URL, headers map[string]string, onError func(http.ResponseWriter)) {
	proxy := &httputil.ReverseProxy{
		Transport: c.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			handshake := http.Header{}
			for name, values := range pr.Out.Header {
				if strings.HasPrefix(name, "Sec-Websocket-") || name == "Connection" || name == "Upgrade" {
					handshake[name] = values
				}
			}
			for name, value := range headers {
				handshake.Set(name, value)
			}
			handshake.Del("Content-Type")
			handshake.Del("Accept-Encoding")
			pr.Out.Header = handshake
			pr.Out.URL = target
			pr.Out.Host = target.Host
		},
		ModifyResponse: func(res *http.Response) error {
			if isRedirect(res.StatusCode) {
				return errors.New("upstream redirect refused")
			}
			res.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { onError(w) },
	}
	proxy.ServeHTTP(w, r)
}

// APIFamily is a vendor API with its own paths beyond generation.
type APIFamily string

const (
	FamilyOpenAI    APIFamily = "openai"
	FamilyAnthropic APIFamily = "anthropic"
	FamilyGemini    APIFamily = "gemini"
)

// FamilyDialect returns the dialect through which p speaks family.
func FamilyDialect(p *config.Provider, family APIFamily) (string, bool) {
	candidates := []string{config.DialectOpenAIChat, config.DialectOpenAIResponses}
	switch family {
	case FamilyAnthropic:
		candidates = []string{config.DialectAnthropic}
	case FamilyGemini:
		candidates = []string{config.DialectGemini}
	}
	for _, dialect := range candidates {
		if p.SupportsDialect(dialect) {
			return dialect, true
		}
	}
	return "", false
}

// FamilyURL returns the upstream URL of path (no leading slash, no version)
// in the vendor API that p speaks through dialect. A Gemini upload/ or
// download/ path goes before the version, as Google's media endpoints do.
func FamilyURL(p *config.Provider, dialect, path string) (string, *protocol.RouterError) {
	base, rerr := GenerationEndpoint(p, dialect)
	if rerr != nil {
		return "", rerr
	}
	switch dialect {
	case config.DialectOpenAIChat:
		base = strings.TrimSuffix(base, "/chat/completions")
	case config.DialectOpenAIResponses:
		base = strings.TrimSuffix(base, "/responses")
	case config.DialectAnthropic:
		base = strings.TrimSuffix(base, "/messages")
	case config.DialectGemini:
		for _, media := range []string{"upload/", "download/"} {
			if rest, ok := strings.CutPrefix(path, media); ok {
				slash := strings.LastIndex(base, "/")
				return base[:slash] + "/" + strings.TrimSuffix(media, "/") + base[slash:] + "/" + rest, nil
			}
		}
	}
	return base + "/" + path, nil
}

// GeminiMethodURL builds <base>/<model resource>:<method> for any method.
func GeminiMethodURL(p *config.Provider, upstreamModel, method, alt string) (string, *protocol.RouterError) {
	base, err := provider.ForKind(p.Kind).GenerationEndpoint(p.BaseURL, config.DialectGemini)
	if err != nil {
		return "", &protocol.RouterError{Status: 500, Code: "internal", Msg: "unsupported upstream dialect in this build"}
	}
	return geminiMethodURL(base, upstreamModel, method, alt)
}
