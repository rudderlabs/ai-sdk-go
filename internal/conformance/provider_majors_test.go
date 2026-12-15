package conformance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/openai/openai-go/v4"
	openaioption "github.com/openai/openai-go/v4/option"

	"github.com/rudderlabs/ai-sdk-go/rudderanthropicv2"
	"github.com/rudderlabs/ai-sdk-go/rudderopenaiv4"
)

func TestOpenAIV4Conformance(t *testing.T) {
	testProviderSuccess(t, "openai_chat", "openai.chat", func(ctx context.Context, body []byte) error {
		client := openai.NewClient(
			openaioption.WithBaseURL(llm.URL+"/v1"), openaioption.WithAPIKey("sk-test"), openaioption.WithMaxRetries(0),
			openaioption.WithUnsafeAllowHTTP(), rudderopenaiv4.WithTracking(),
		)
		_, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{}, openaioption.WithRequestBody("application/json", body))
		return err
	})
}

func TestAnthropicV2Conformance(t *testing.T) {
	testProviderSuccess(t, "anthropic_create", "anthropic.messages", func(ctx context.Context, body []byte) error {
		client := anthropic.NewClient(
			anthropicoption.WithBaseURL(llm.URL), anthropicoption.WithAPIKey("sk-ant-test"), anthropicoption.WithMaxRetries(0),
			rudderanthropicv2.WithTracking(),
		)
		_, err := client.Messages.New(ctx, anthropic.MessageNewParams{}, anthropicoption.WithRequestBody("application/json", body))
		return err
	})
}

func testProviderSuccess(t *testing.T, name, api string, call func(context.Context, []byte) error) {
	t.Helper()
	previous := apis[api]
	t.Cleanup(func() { apis[api] = previous })
	apis[api] = func(ctx context.Context, _ *run, step obj) error {
		body, err := json.Marshal(step["params"])
		if err != nil {
			return err
		}
		return call(ctx, body)
	}
	for _, sc := range loadFixture(t) {
		if sc.Name == name {
			runScenario(t, sc)
			return
		}
	}
	t.Fatalf("scenario %q not found", name)
}
