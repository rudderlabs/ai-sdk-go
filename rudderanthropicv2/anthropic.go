// Package rudderanthropicv2 tracks Anthropic Messages API calls made with
// github.com/anthropics/anthropic-sdk-go/v2, also through its Bedrock and Vertex AI clients.
//
// Attach it as client middleware. Calls inside an interaction report into it; a call outside one
// emits its own ai_response_received.
//
//	client := anthropic.NewClient(rudderanthropicv2.WithTracking())
//	err := rudderstackai.RunInteraction(ctx, rudderstackai.InteractionOptions{UserID: "u1"},
//		func(ctx context.Context, i *rudderstackai.Interaction) error {
//			_, err := client.Messages.New(ctx, params)
//			return err
//		})
//
// With the Bedrock or Vertex AI client, pass the tracking option before bedrock.WithConfig /
// vertex.WithGoogleAuth (middleware runs in registration order), so it sees the Messages request
// and the SSE stream those options translate to:
//
//	client := anthropic.NewClient(rudderanthropicv2.WithTracking(rudderanthropicv2.WithProvider("aws.bedrock")),
//		bedrock.WithLoadDefaultConfig(ctx))
//
// Token normalisation: Anthropic reports cache reads and writes apart from input_tokens. Events
// report input as the total (uncached + cache read + cache write), with cache reads also counted
// as cached input, so totals mean the same for every provider.
package rudderanthropicv2

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	analytics "github.com/rudderlabs/analytics-go/v4"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/anthropicwire"
	"github.com/rudderlabs/ai-sdk-go/internal/kit"
)

// Option configures [Middleware] and [WithTracking].
type Option func(*config)

type config struct {
	details   rudderstackai.CallDetails
	provider  string
	analytics analytics.Client
}

// WithProvider sets the provider label sent as provider. Defaults to anthropic; use aws.bedrock
// or gcp.vertex_ai for the SDK's Bedrock and Vertex AI clients.
func WithProvider(provider string) Option { return func(c *config) { c.provider = provider } }

// WithAnalytics sets the RudderStack client for calls made when no interaction or context names
// one.
func WithAnalytics(client analytics.Client) Option { return func(c *config) { c.analytics = client } }

// WithTracking returns a client option that tracks Messages API calls (streamed or not).
func WithTracking(opts ...Option) option.RequestOption {
	return newTrackingOption(option.RequestOption.Apply, Middleware(opts...))
}

type trackingOption[Config any] struct{ middleware option.Middleware }

// newTrackingOption infers the SDK's internal request config type from Apply.
func newTrackingOption[Config any](_ func(option.RequestOption, *Config) error, middleware option.Middleware) trackingOption[Config] {
	return trackingOption[Config]{middleware: middleware}
}

// Apply composes tracking into the existing chain without counting it as an auth
// middleware: the SDK's noCredentialsSentinel skips its check if the chain has more than one entry.
func (o trackingOption[Config]) Apply(cfg *Config) error {
	field := reflect.ValueOf(cfg).Elem().FieldByName("Middlewares")
	if !field.CanAddr() || !field.Addr().CanInterface() {
		return errors.New("rudderanthropicv2: cannot preserve SDK credential checks: middleware field unavailable")
	}
	chain, ok := field.Addr().Interface().(*[]option.Middleware)
	if !ok {
		return errors.New("rudderanthropicv2: cannot preserve SDK credential checks: unexpected middleware type")
	}
	middlewares := *chain
	if len(middlewares) == 0 {
		*chain = append(middlewares, o.middleware)
		return nil
	}
	last := len(middlewares) - 1
	previous := middlewares[last]
	middlewares[last] = func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		return previous(req, func(req *http.Request) (*http.Response, error) {
			return o.middleware(req, next)
		})
	}
	return nil
}

// Middleware returns the tracking middleware, for option.WithMiddleware.
// Prefer [WithTracking] to preserve the SDK's default missing-credentials check.
func Middleware(opts ...Option) option.Middleware {
	c := config{provider: "anthropic"}
	for _, o := range opts {
		o(&c)
	}
	return anthropicwire.Middleware(c.provider, c.analytics, c.details)
}

func init() {
	kit.RegisterErrorClassifier(func(err error) (string, bool) {
		var e *anthropic.Error
		if !errors.As(err, &e) {
			return "", false
		}
		var body map[string]any
		_ = json.Unmarshal([]byte(e.RawJSON()), &body)
		return kit.HTTPErrorType(e.StatusCode, body), true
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
