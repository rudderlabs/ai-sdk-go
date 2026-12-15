# OpenAI example

A support answer from a streamed Chat Completions call (`gpt-4.1-mini`), tracked by `rudderopenai.WithTracking()` inside `rudderstackai.RunInteraction`, with a registered price overriding the default, then the user's thumbs-up sent with `TrackAction`.

See [setup](../README.md#setup).

```sh
go run ./examples/openai --check
RUDDERSTACK_WRITE_KEY=... RUDDERSTACK_DATA_PLANE_URL=... go run ./examples/openai --live

# Needs OPENAI_API_KEY:
go run ./examples/openai
```

`EMIT_SPANS=1` also sends one `ai_otel_span` for the model call (`WithEmitSpans(true)`), the product-and-traces setup ([choose a setup](../../docs/tracing.md#choose-a-setup)); the check then also expects that span, joined to the answer's `interaction_id`.

`--check` replays `spec/fixtures/cassettes/examples/node-openai.json` (the cassette has no tool call) and must produce:

- `ai_user_prompt_created` and `ai_response_received` tagged `openai` in `context.wrapperLibrary`, for `user_42`, with the interaction and conversation IDs;
- `ai_response_received`: `response_status: success`, `primary_model` as served (`gpt-4.1-mini-2025-04-14`), `finish_reason: stop`, 29 input and 11 output tokens, `total_cost_usd` with `total_cost_source: registered`, `time_to_first_token_ms`;
- `ai_user_action` (`feedback_given`, thumbs up) with the same interaction and conversation IDs, tagged `manual`;
