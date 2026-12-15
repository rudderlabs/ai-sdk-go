// Package rudderopenaiv4 tracks github.com/openai/openai-go/v4 calls as RudderStack AI events:
// Chat Completions and the Responses API, streamed or not, through the client's middleware.
//
// Calls inside an interaction ([rudderstackai.RunInteraction]) report into it; a call outside one
// emits its own ai_response_received. Tracking never changes what the app sends or receives,
// except that a streamed chat request asks for usage (stream_options.include_usage) and the usage
// chunk that adds is hidden from the app.
//
//	client := openai.NewClient(rudderopenaiv4.WithTracking())
//	err := rudderstackai.RunInteraction(ctx, rudderstackai.InteractionOptions{UserID: "u1"},
//		func(ctx context.Context, _ *rudderstackai.Interaction) error {
//			_, err := client.Chat.Completions.New(ctx, params)
//			return err
//		})
//
// For an OpenAI-compatible gateway, name it: rudderopenaiv4.WithTracking(rudderopenaiv4.WithProvider("openrouter")).
package rudderopenaiv4

import (
	"errors"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/packages/ssestream"
	analytics "github.com/rudderlabs/analytics-go/v4"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/kit"
	"github.com/rudderlabs/ai-sdk-go/internal/openaiwire"
)

type config struct {
	details   rudderstackai.CallDetails
	provider  string
	analytics analytics.Client
	// streamUsage: nil asks with a fallback, true always asks, false never does.
	streamUsage *bool
}

// Option configures [Middleware] and [WithTracking].
type Option func(*config)

// WithProvider sets the provider label sent as provider. Defaults to openai; set it for
// OpenAI-compatible endpoints: openrouter, litellm, gateway, azure (azure.ai.openai), vllm, ...
func WithProvider(provider string) Option {
	return func(c *config) {
		if provider != "" {
			c.provider = provider
		}
	}
}

// WithAnalytics sets the RudderStack client for calls made outside an interaction when the
// configured global client should not be used.
func WithAnalytics(client analytics.Client) Option {
	return func(c *config) { c.analytics = client }
}

// WithStreamUsage sets whether streamed Chat Completions ask for usage
// (stream_options.include_usage), so tokens and cost are known. Without it, usage is asked on
// every host and a request the host rejects (HTTP 400 or 422 naming the parameter, or with no
// error code) is sent once more without it; once a host names it, this middleware stops adding it
// there. true always adds it (no resend); false never does, and streams without usage are
// recorded with unknown usage, unpriced.
func WithStreamUsage(on bool) Option {
	return func(c *config) { c.streamUsage = &on }
}

// WithTracking returns a client or request option that tracks the client's Chat Completions and
// Responses API calls. It is option.WithMiddleware(Middleware(opts...)).
func WithTracking(opts ...Option) option.RequestOption {
	return option.WithMiddleware(Middleware(opts...))
}

// Middleware returns an openai-go middleware that tracks Chat Completions (POST
// .../chat/completions) and Responses API (POST .../responses) calls; other requests pass through.
func Middleware(opts ...Option) option.Middleware {
	c := config{provider: "openai"}
	for _, o := range opts {
		o(&c)
	}
	return openaiwire.Middleware(c.provider, c.analytics, c.details, c.streamUsage)
}

func init() {
	// Errors the app gets back from openai-go map like the failed calls recorded for them.
	kit.RegisterErrorClassifier(func(err error) (string, bool) {
		var apiErr *openai.Error
		if errors.As(err, &apiErr) {
			return kit.HTTPErrorType(apiErr.StatusCode, map[string]any{"error": map[string]any{"code": apiErr.Code, "type": apiErr.Type, "message": apiErr.Message}}), true
		}
		var streamErr *ssestream.StreamError
		if errors.As(err, &streamErr) {
			return openaiwire.ClassifyStreamError(streamErr.Event.Data), true
		}
		return "", false
	})
}

// WithCallPurpose labels the purpose of model calls through this integration.
func WithCallPurpose(purpose string) Option {
	return func(c *config) { c.details.CallPurpose = purpose }
}

// WithFallbackUsed records whether the app selected a fallback provider or model.
func WithFallbackUsed(used bool) Option { return func(c *config) { c.details.FallbackUsed = &used } }

// WithBYOK records whether the call used the end customer's own provider key.
func WithBYOK(byok bool) Option { return func(c *config) { c.details.BYOK = &byok } }
