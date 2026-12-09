# Performance and limits

The SDK runs in your process for each model call and MCP request. It adds tens of microseconds to model calls that take hundreds of milliseconds to seconds: well under 1%. Content capture adds under a millisecond per interaction, and up to a few for CJK or emoji text (see below).

- [Overhead](#overhead)
- [How it is measured](#how-it-is-measured)
- [Load](#load)
- [Limits](#limits)
- [Fuzz tests](#fuzz-tests)

## Overhead

The overhead is the median (p50) of the same call with and without the SDK. "CI" is a GitHub-hosted `ubuntu-latest` runner (AMD EPYC 9V45, 4 vCPUs, Go 1.26.11); "laptop" is an Apple M4 Pro (Go 1.26.11). Shared runners vary from run to run, so the budget is about twice the CI measurement.

| Work                                                                   | Budget (CI)                 | CI                  | Laptop              |
| ---------------------------------------------------------------------- | --------------------------- | ------------------- | ------------------- |
| Interaction with one wrapped model call                                | ≤ 50 µs                     | 23 µs               | 19 µs               |
| Interaction with one `RecordCall`, no wrapper                          |                             | 12 µs               | 10 µs               |
| MCP `tools/call` through `WrapMCPServer`                               | ≤ 50 µs; ≤ 300 µs CPU       | no change; 131 µs CPU | 11 µs; 39 µs CPU  |
| Each streamed chunk                                                    | ≤ 9 µs                      | 4.5 µs              | 3.9 µs              |
| `WithEmitSpans`, added per model call                                  | ≤ +60 µs                    | +28 µs              | +24 µs              |
| `WithEmitSpans`, added per streamed chunk                              | ≤ +1.5 µs                   | +0.6 µs             | under 1 µs          |
| `WithCaptureContent` with `WithLLMCallEvents`, 8 KB of prompt and answer | ≤ 1.3 ms                  | 0.63 ms             | 0.32 ms             |

On CI the MCP round trip's p50 did not change measurably (the go-sdk in-memory round trip alone takes 118 µs and varies more than that), while process CPU, which counts every goroutine, rose by about 131 µs per call; that row therefore has a CPU budget too. The content row's CI figure comes from an AMD EPYC 7763 runner. Masking captured text is the slowest step; text with fullwidth forms or format characters, such as CJK punctuation or emoji ZWJ sequences, is also masked in a folded view and costs a few times more (`interaction/openai+content-cjk` and `-emoji` below).

Extra allocations per call repeat exactly from run to run and are gated in CI: about 300 for an interaction with one wrapped call, 315 for an MCP call, 48 per streamed chunk and 640 with content capture. Each must stay within `internal/benchreport/alloc_budget.json`, set at the measurement plus 25%. Timings are a published target, not a CI gate.

## How it is measured

`make bench` runs root and `rudderopenai` `BenchmarkOverhead` against an in-process OpenAI `http.RoundTripper`, in-memory go-sdk MCP transports and an analytics client that drops events. No network time is counted. Each scenario has `baseline` and `sdk` sub-benchmarks. `BENCH_ROUNDS` (default 5) runs baseline then SDK per scenario to reduce drift. Repeated sub-benchmark names get Go's `#01`, `#02` suffixes; `internal/benchreport` takes each metric's median across rounds and generates the table.

| Scenario                          | What runs                                                                                              |
| --------------------------------- | ------------------------------------------------------------------------------------------------------ |
| `interaction/manual`              | `RunInteraction` with one `RecordCall`: all of it is SDK work, so it has no baseline                  |
| `interaction/openai`              | `RunInteraction` with one wrapped chat completion                                                      |
| `interaction/openai-stream`       | The same, streamed: 100 content chunks                                                                 |
| `interaction/openai+content`      | A 4 KB prompt and a 4 KB answer, `WithCaptureContent` and `WithLLMCallEvents` on, all masked           |
| `interaction/openai+content-cjk`  | The same with CJK text with fullwidth punctuation as prompt and answer                                 |
| `interaction/openai+content-emoji` | The same with emoji with ZWJ sequences as prompt and answer                                           |
| `interaction/openai+spans`        | `interaction/openai` with `WithEmitSpans`                                                              |
| `interaction/openai-stream+spans` | `interaction/openai-stream` with `WithEmitSpans`                                                       |
| `mcp/tools-call`                  | One `tools/call` through `WrapMCPServer`, over in-memory transports                                    |

Each benchmark reports, beside `ns/op`, `B/op` and `allocs/op`, the p50 and p99 of one call (`p50-ns`, `p99-ns`), process CPU per call (`cpu-ns/op`, from `getrusage`, so it includes other goroutines) and garbage collections per 10,000 calls (`gc/10k-op`). The raw output goes to `bench-results/go.txt`, the table's data to `bench-results/go.json`.

## Load

`make load` runs `TestLoad` in `internal/conformance` and `TestLoadMCPMaps` in the root package (build tag `load`). `TestLoad` runs 200 goroutines at 500 interactions per second. Nine in ten interactions make two wrapped OpenAI calls with a tool call between them, and every tenth makes one streamed call instead; every fiftieth provider request fails with HTTP 429. Each interaction is followed by an MCP `tools/call` carrying the interaction's ID. Events go through analytics-go to a local data plane. A second phase repeats the workload while the data plane answers HTTP 500, and counts every event (see [Delivery](#delivery)).

The run fails on missing prompt, answer or tool-call events with a healthy data plane, interactions left open, an `internal` error, MCP maps exceeding their cap or never reaching it, a second-phase event that is neither delivered nor lost after analytics-go's retries, or post-GC heap growth above 25% plus 8 MB from warm-up. The MCP cap is 2,000; `TestLoad` requires eviction only after more than 2,000 MCP calls. It also fails if the second phase rejects no data or recovery flush does not finish. On CI, 30 seconds at 500 interactions/second delivered all 15,000 answers and 15,000 tool calls. Heap fell from 10.3 MB after warm-up to 4.2 MB. PRs run 30 seconds; `main` and nightly jobs run 5 minutes. Override with `LOAD_SECONDS`, `LOAD_RATE` and `LOAD_WORKERS`.

On the laptop, 5,000 interactions per second (about 15,000 events per second) went through without loss.

### Delivery

Events leave through the analytics-go client you pass to `Configure`. `Enqueue` puts each event on a 100-slot queue, which one goroutine drains into batches; each batch uploads, and retries, in its own goroutine. `Enqueue` never refuses an event because the queue is full (it can still reject one that is invalid or too large): if that goroutine falls behind and the queue fills, the sending goroutine waits for room. So the SDK never reports a full queue as `limit_reached`, unlike the Node.js and Python SDKs, and the first load phase needs no pacing wait.

analytics-go drops whole batches instead, passing every message in them to `Config.Callback`'s `Failure`: a batch that still fails after 10 attempts (backing off from 100 ms to 30 s by default), and a batch that arrives while 1,000 uploads are already in flight (`ErrTooManyRequests`). While the data plane is down, retrying batches hold their events, so the client's memory grows until the outage ends or that cap is reached; the SDK's own memory stays flat. The load test's second phase counts each event by name: delivered plus lost after retries equals sent.

## Limits

Memory caps and their effects: [configuration](configuration.md#limits). Product-event trimming: [events](events.md#event-size). MCP state caps: [MCP limits](mcp.md#limits). Span budgets: [tracing](tracing.md#privacy-and-size).

Masking keeps one compiled copy of its rules per CPU (`GOMAXPROCS` when the process starts), about 46 KB each, so that masking goroutines don't queue on regexp2's locks; masking calls take turns over the copies, so a process that masks at all keeps all of them.

Captured content keeps 64 levels of nesting and at most 100,000 values of each captured value (a context, a content field, a span attribute, a tool argument or result, custom properties), counting a shared object at each place it appears; later values are left out. Map keys count in sorted order and struct fields in declaration order, as encoding/json writes them. Input messages over that budget lose their newest messages, which the event size trim would otherwise keep. Only captured content is budgeted: `result_size_bytes`, MCP status and signals, rule inputs and the span summary are computed from the whole value exactly as before. Sizes, and an MCP result's status when a rule is declared for its tool, are read by encoding up to 6.4 million values (64 times the budget) for each value measured; a tool call measures at most three (the call, its arguments and its result), so a report encodes at most 19.2 million. Past that, each shared container is read once from the resolved copy, to the same size main's encoding gives; a rule then sees one decoded container wherever its result shares one. The exception is a byte slice or array whose element type has its own marshaler, which is still encoded whole. Two reads differ from encoding the whole value when app code is stateful: a shared `json.RawMessage` is read once at each depth, and past that limit a shared byte value whose element type has its own marshaler is encoded once, not at each place. So a marshaler that returns different output on each call, or one that rewrites a `json.RawMessage` the result also holds, can give a different size or MCP status. Unchanged from before: an MCP result without a rule is encoded whole, as is any result behind the MCP libraries' own `CallToolResult` encoding, which also encodes it whole for the wire. Non-span product-event app context follows the [app-value limits](privacy.md).

An interaction leaves only its ID behind once it ends, in a map of recently ended IDs capped at `MaxMapEntries`. MCP keeps each session's or interaction's call position, and one `retry_count` entry per distinct tool and arguments, so a long session can fill a map. These maps hold up to `MaxMapEntries` entries per server and drop the least recently set first.

## Fuzz tests

Go's native fuzzing covers the protocol and content parsers, and masking. Every `go test` runs the seed inputs; a weekly CI job fuzzes each target for 60 seconds and uploads any failing input.

| Target | Package | Checks |
| --- | --- | --- |
| `FuzzJoinIDs` | root | Any `_meta` JSON gives bounded IDs, and a valid `traceparent` wins over `com.rudderstack/trace_id` |
| `FuzzTraceparent` | root | A `traceparent` whose fields are hex of the right length gives a trace ID exactly when it is valid W3C; any other gives a 32-digit lowercase ID or none |
| `FuzzMaskMatchesReference` | root | Masking gives byte for byte what running every rule over the whole text gives |
| `FuzzChatUsage`, `FuzzMessagesUsage`, `FuzzUsage` | `rudderopenai`, `rudderanthropic`, `ruddergenai` | Whatever a response carries as usage, the app gets the provider SDK's result unchanged, and every event validates with non-negative integer token totals |
| `FuzzChatStreamSplit`, `FuzzResponsesStreamSplit`, `FuzzMessagesStreamSplit` | `rudderopenai`, `rudderanthropic` | A recorded stream gives the same chunks and events however its bytes are split |
| `FuzzChatStreamCut`, `FuzzResponsesStreamCut`, `FuzzMessagesStreamCut` | `rudderopenai`, `rudderanthropic` | A cut or corrupted stream reaches the app exactly as the provider SDK alone delivers it, and still ends in one conforming answer |

Run one with `go test -run '^$' -fuzz '^FuzzChatUsage$' -fuzztime 60s ./rudderopenai`. A failing input lands under `testdata/fuzz/`; commit it to keep it as a seed.
