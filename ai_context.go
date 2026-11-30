package rudderstackai

import (
	"context"
	"net/http"

	analytics "github.com/rudderlabs/analytics-go/v4"
)

// ContextValues are request-wide defaults for the interactions, integrations, [TrackAction] and
// [TrackScore] and [TrackClassification] calls made with a context from [WithValues]. Empty fields inherit from an
// enclosing WithValues.
type ContextValues struct {
	UserID         string
	AnonymousID    string
	ConversationID string
	Feature        string
	// AccountID is the customer, workspace or tenant the work is for (account_id).
	AccountID string
	// OnBehalfOf is the human who requested or owns the work (on_behalf_of); not the actor.
	OnBehalfOf string
	// AgentVersion names the app release or configuration; Variant names its experiment arm.
	AgentVersion string
	Variant      string
	// Surface is where the user met the AI.
	Surface Surface
	// Analytics is the RudderStack client for events made under this context.
	Analytics analytics.Client
	// Context is extra message context merged into every event, such as {"app": {"build": "7"}}.
	Context map[string]any
	// Request is the incoming request: its RudderStack JavaScript SDK cookies supply
	// anonymousId, context.sessionId and a fallback userId. Explicit values always win.
	Request *http.Request
	// Cookies is the same cookies as a raw Cookie header. Wins over Request.
	Cookies string
	// CookieValues is the same cookies by name (raw values). Wins over Cookies.
	CookieValues map[string]string
}

// contextValues is the merged, validated form of ContextValues.
type contextValues struct {
	agentVersion, variant                                               string
	userID, anonymousID, conversationID, feature, accountID, onBehalfOf string
	surface                                                             Surface
	analytics                                                           analytics.Client
	context                                                             map[string]any
	// contextFill and sessionID are a restored run's: the snapshot's message context, which fills
	// only the keys context does not set (at every send), and its cookie session, which only
	// events sent from this scope add.
	contextFill         map[string]any
	contextRoots        appRoots
	sessionID           int64
	cookies             map[string]string
	identityFromCookies *bool
	// disconnected reports whether the client of the request went away ([Middleware]).
	disconnected func() bool
}

type ctxKey int

const (
	keyValues ctxKey = iota
	keyInteraction
	keyUntracked
)

// appContext is the app message context of this scope: context, with a restored snapshot's
// filling its gaps; context itself without one.
func (cv *contextValues) appContext() map[string]any {
	if cv == nil {
		return nil
	}
	return fillContext(cv.context, cv.contextFill)
}

func (cv *contextValues) appRoots() appRoots {
	if cv == nil {
		return nil
	}
	if len(cv.contextFill) == 0 {
		return contextRoots(cv.context, cv.context, cv.contextRoots)
	}
	out := contextRoots(cv.contextFill, cv.contextFill, nil)
	for k, root := range contextRoots(cv.context, cv.context, cv.contextRoots) {
		out[k] = root
	}
	return out
}

func valuesFrom(ctx context.Context) *contextValues {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(keyValues).(*contextValues)
	return v
}

// WithValues returns a context carrying request-wide defaults: identity, conversation, feature,
// the RudderStack client and extra message context. Values left empty inherit from the parent.
//
//	ctx = rudderstackai.WithValues(r.Context(), rudderstackai.ContextValues{UserID: user.ID, Request: r})
func WithValues(ctx context.Context, v ContextValues) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	merged := contextValues{}
	if parent := valuesFrom(ctx); parent != nil {
		merged = *parent
	}
	header := v.Cookies
	if header == "" {
		header = requestCookies(v.Request)
	}
	cookies := rudderstackCookies(header, v.CookieValues)
	inherit(&merged.userID, v.UserID)
	inherit(&merged.anonymousID, v.AnonymousID)
	inherit(&merged.conversationID, v.ConversationID)
	inherit(&merged.feature, v.Feature)
	inherit(&merged.accountID, v.AccountID)
	inherit(&merged.onBehalfOf, v.OnBehalfOf)
	inherit(&merged.agentVersion, v.AgentVersion)
	inherit(&merged.variant, v.Variant)
	if v.Surface != "" {
		merged.surface = v.Surface
	}
	if v.Analytics != nil {
		merged.analytics = v.Analytics
	}
	if v.Context != nil {
		merged.context, merged.contextFill, merged.contextRoots = v.Context, nil, nil // a new context replaces the enclosing one
	}
	if cookies != nil {
		merged.cookies = cookies
	}
	return context.WithValue(ctx, keyValues, &merged)
}

func inherit(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

// FromContext returns the interaction a context carries (from [StartInteraction],
// [RunInteraction] or [RunTask]), or nil. Once that interaction paused and its snapshot was
// restored in this process, it returns the restored interaction, as model calls with ctx do.
func FromContext(ctx context.Context) *Interaction {
	if ctx == nil {
		return nil
	}
	i, _ := ctx.Value(keyInteraction).(*Interaction)
	return i.latest()
}

// withUntracked marks a context whose model calls (the SDK's own: the classifier, an evaluator)
// are never tracked.
func withUntracked(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, keyInteraction, (*Interaction)(nil))
	return context.WithValue(ctx, keyUntracked, true)
}

func isUntracked(ctx context.Context) bool {
	b, _ := ctx.Value(keyUntracked).(bool)
	return b
}
