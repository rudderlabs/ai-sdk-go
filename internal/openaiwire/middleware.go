// Package openaiwire tracks OpenAI calls at the HTTP wire level.
package openaiwire

import (
	"net/http"
	"strings"
	"sync"

	analytics "github.com/rudderlabs/analytics-go/v4"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/kit"
)

const integration = "openai"

func Middleware(provider string, client analytics.Client, details rudderstackai.CallDetails, streamUsage *bool) func(*http.Request, func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	cfg := config{provider: provider, analytics: client, details: details, streamUsage: streamUsage}
	chat := chatSpec(cfg, &rejectedHosts{hosts: map[string]bool{}})
	responses := responsesSpec(cfg)
	return func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		path := strings.TrimSuffix(req.URL.Path, "/")
		switch {
		case strings.HasSuffix(path, "/chat/completions"):
			return chat.Intercept(req, next)
		case strings.HasSuffix(path, "/responses"):
			return responses.Intercept(req, next)
		}
		return next(req)
	}
}

// rejectedHosts remembers hosts that named stream_options in a rejection, so this middleware stops
// adding it there instead of paying a failed request each time.
type rejectedHosts struct {
	mu    sync.Mutex
	hosts map[string]bool
}

func (r *rejectedHosts) has(host string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosts[host]
}

func (r *rejectedHosts) add(host string) {
	r.mu.Lock()
	r.hosts[host] = true
	r.mu.Unlock()
}

// gateway is what a LiteLLM proxy reports in its response headers.
type gateway struct {
	cost *float64
	// model is the deployment that served the call; the body's model is the alias asked for.
	model string
}

func gatewayHeaders(resp *http.Response) gateway {
	var g gateway
	if resp == nil {
		return g
	}
	if c, ok := reportedCost(resp.Header.Get("x-litellm-response-cost")); ok {
		g.cost = c
	}
	g.model = strings.TrimSpace(resp.Header.Get("x-litellm-model-name"))
	return g
}

// streamErrorType maps a streamed error event (a chunk with a top-level error) like Node's
// APIError: a quota or rate-limit code is rate_limit, anything else api_error.
func streamErrorType(data map[string]any) string {
	if e := kit.Map(data["error"]); e != nil && kit.Map(e["error"]) != nil {
		data = e
	}
	return kit.HTTPErrorType(0, data)
}

type config struct {
	details   rudderstackai.CallDetails
	provider  string
	analytics analytics.Client
	// streamUsage: nil asks with a fallback, true always asks, false never does.
	streamUsage *bool
}

func ClassifyStreamError(raw []byte) string {
	data, ok := decode(raw)
	if !ok {
		return "api_error"
	}
	return streamErrorType(data)
}
