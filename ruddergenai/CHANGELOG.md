# Changelog

## [0.7.10](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.9...ruddergenai/v0.7.10) (2026-12-24)


### Miscellaneous

* release main ([#192](https://github.com/rudderlabs/ai-sdk-go/issues/192)) ([e1e61a4](https://github.com/rudderlabs/ai-sdk-go/commit/e1e61a4fe91d54f1df9995b052fe4ef7e0016923))

## [0.7.9](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.8...ruddergenai/v0.7.9) (2026-12-21)


### Miscellaneous

* release main ([#189](https://github.com/rudderlabs/ai-sdk-go/issues/189)) ([9bd1d92](https://github.com/rudderlabs/ai-sdk-go/commit/9bd1d92304d1a19d0ed1bd62535075d2af28ca19))

## [0.7.8](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.7...ruddergenai/v0.7.8) (2026-12-17)


### Miscellaneous

* release main ([#181](https://github.com/rudderlabs/ai-sdk-go/issues/181)) ([c20913e](https://github.com/rudderlabs/ai-sdk-go/commit/c20913e97bd54a16d3263ff065853eaf084a0703))

## [0.7.7](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.6...ruddergenai/v0.7.7) (2026-12-15)


### Miscellaneous

* **ruddergenai:** pin retry jitter and document split spans [SDK-7243] ([#179](https://github.com/rudderlabs/ai-sdk-go/issues/179)) ([6f974ab](https://github.com/rudderlabs/ai-sdk-go/commit/6f974ab7f866b204105a4f792e7b9c4f9e248464))

## [0.7.6](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.5...ruddergenai/v0.7.6) (2026-12-14)


### Miscellaneous

* release main ([#160](https://github.com/rudderlabs/ai-sdk-go/issues/160)) ([d38959b](https://github.com/rudderlabs/ai-sdk-go/commit/d38959bf44c62cc435d796a857db04a35c640529))

## [0.7.5](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.4...ruddergenai/v0.7.5) (2026-12-11)


### Bug Fixes

* require Go 1.26.12 for the net/http security fixes [SDK-7645] ([#158](https://github.com/rudderlabs/ai-sdk-go/issues/158)) ([aeca88c](https://github.com/rudderlabs/ai-sdk-go/commit/aeca88ca7a2a368a7b10eef78cbdb4d0af5e2c38))


### Miscellaneous

* post release results to Slack [SDK-7644] ([#157](https://github.com/rudderlabs/ai-sdk-go/issues/157)) ([b4ed7d6](https://github.com/rudderlabs/ai-sdk-go/commit/b4ed7d68250cd28ec5740ad5b842604666fce499))

## [0.7.4](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.3...ruddergenai/v0.7.4) (2026-12-10)


### Bug Fixes

* lower provider minimums and test the latest releases [SDK-7548] ([#150](https://github.com/rudderlabs/ai-sdk-go/issues/150)) ([a877113](https://github.com/rudderlabs/ai-sdk-go/commit/a8771133b4acbd3e2dbfe911effe2b32d386d4d5))

## [0.7.3](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.2...ruddergenai/v0.7.3) (2026-12-07)


### Miscellaneous

* release main ([#140](https://github.com/rudderlabs/ai-sdk-go/issues/140)) ([b45dd97](https://github.com/rudderlabs/ai-sdk-go/commit/b45dd97d7792ade16dbf29505f6393b84675afc8))

## [0.7.2](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.1...ruddergenai/v0.7.2) (2026-11-30)


### Miscellaneous

* release main ([#135](https://github.com/rudderlabs/ai-sdk-go/issues/135)) ([1e3d5cc](https://github.com/rudderlabs/ai-sdk-go/commit/1e3d5cc7a621042496073a64cafd7259c00ad2db))

## [0.7.1](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.7.0...ruddergenai/v0.7.1) (2026-11-27)


### Bug Fixes

* count tool outputs with successful false as failed calls [SDK-6934] ([#110](https://github.com/rudderlabs/ai-sdk-go/issues/110)) ([272b550](https://github.com/rudderlabs/ai-sdk-go/commit/272b55064b6c4504c0f37212c77e7d1049b79d06))
* **genai:** never bill the tracing twin of a cancelled stream [SDK-7211] ([#123](https://github.com/rudderlabs/ai-sdk-go/issues/123)) ([52c7cd1](https://github.com/rudderlabs/ai-sdk-go/commit/52c7cd158724e6a1c1676aa0dc13b95c27508fa5))


### Miscellaneous

* **deps:** bump golang.org/x/text from 0.42.0 to 0.44.0 in the gomod-non-major group across 1 directory ([#126](https://github.com/rudderlabs/ai-sdk-go/issues/126)) ([a87341c](https://github.com/rudderlabs/ai-sdk-go/commit/a87341c08745e1550838cb6af341be59ed37ab7d))
* remove unused code and simplify docs [SDK-7231] ([#114](https://github.com/rudderlabs/ai-sdk-go/issues/114)) ([f3864d5](https://github.com/rudderlabs/ai-sdk-go/commit/f3864d5b205640236615fd36b646debe4843493a))
* **spec:** add the is_error with successful: false fixture case [SDK-7225] ([#127](https://github.com/rudderlabs/ai-sdk-go/issues/127)) ([0aebc25](https://github.com/rudderlabs/ai-sdk-go/commit/0aebc2507d6ffceeb9e4ea0c72bf56ba802bcd92))

## [0.7.0](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.6.1...ruddergenai/v0.7.0) (2026-11-18)


### Features

* send one span per call with EmitSpans and the span processor ([#89](https://github.com/rudderlabs/ai-sdk-go/issues/89)) ([cb8abde](https://github.com/rudderlabs/ai-sdk-go/commit/cb8abde8f94ee771ba94063a750e9b59b944c59a))


### Bug Fixes

* **core:** honour marshalers when capturing content ([#104](https://github.com/rudderlabs/ai-sdk-go/issues/104)) ([b83922e](https://github.com/rudderlabs/ai-sdk-go/commit/b83922ee180d48fd2542d0d2612b6ad792c4a595))


### Miscellaneous

* add overhead benchmarks, a load test and fuzz tests ([#94](https://github.com/rudderlabs/ai-sdk-go/issues/94)) ([678a66c](https://github.com/rudderlabs/ai-sdk-go/commit/678a66c82f72fdc1936e613715b40b752f61a6f2))

## [0.6.1](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.6.0...ruddergenai/v0.6.1) (2026-11-16)


### Bug Fixes

* count a forced schema tool with no result as structured output ([#85](https://github.com/rudderlabs/ai-sdk-go/issues/85)) ([f6c062a](https://github.com/rudderlabs/ai-sdk-go/commit/f6c062a091778364f31973732f54734ec2dbcfc1))

## [0.6.0](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.5.0...ruddergenai/v0.6.0) (2026-11-13)


### Features

* add per-call input and output text to ai_llm_response_received ([#65](https://github.com/rudderlabs/ai-sdk-go/issues/65)) ([0294667](https://github.com/rudderlabs/ai-sdk-go/commit/029466731c2bfe5e1da6d75a7e34d8f8ffce2f23))
* emit wrapper and manual spans with WithEmitSpans ([#72](https://github.com/rudderlabs/ai-sdk-go/issues/72)) ([9b6e3c7](https://github.com/rudderlabs/ai-sdk-go/commit/9b6e3c785d0db8e651cd6a63a9173433e55ddb5d))

## [0.5.0](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.4.2...ruddergenai/v0.5.0) (2026-11-12)


### Features

* **mcp:** add OAuth client and remembered client name to MCP events ([#53](https://github.com/rudderlabs/ai-sdk-go/issues/53)) ([dbe17bc](https://github.com/rudderlabs/ai-sdk-go/commit/dbe17bc8153c4ad10c97a12f5871bdc1bf5f2cc7))


### Miscellaneous

* **release:** bump integration core requirements with each core release ([#60](https://github.com/rudderlabs/ai-sdk-go/issues/60)) ([e5045b8](https://github.com/rudderlabs/ai-sdk-go/commit/e5045b898d09d8ab068d28331e786245adf320ec))

## [0.4.2](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.4.1...ruddergenai/v0.4.2) (2026-11-05)


### Bug Fixes

* **deps:** require analytics-go v4.5.1 ([#45](https://github.com/rudderlabs/ai-sdk-go/issues/45)) ([b61362f](https://github.com/rudderlabs/ai-sdk-go/commit/b61362fe3ebe5a5d70b0bc441b5797172bd92ef7))

## [0.4.1](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.4.0...ruddergenai/v0.4.1) (2026-11-04)


### Bug Fixes

* **deps:** require analytics-go v4.5.0 ([#41](https://github.com/rudderlabs/ai-sdk-go/issues/41)) ([d127413](https://github.com/rudderlabs/ai-sdk-go/commit/d1274137c03d7fce50d96325faf74c716becde8e))

## [0.4.0](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.3.0...ruddergenai/v0.4.0) (2026-11-04)


### Features

* **catalog:** cover every SDK property and reuse shared properties ([#38](https://github.com/rudderlabs/ai-sdk-go/issues/38)) ([7531e7f](https://github.com/rudderlabs/ai-sdk-go/commit/7531e7fe8e9aac531a99b25e7c27067e098e4e9e))

## [0.3.0](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.2.1...ruddergenai/v0.3.0) (2026-10-30)


### Features

* add v0.4 server fields from the customer audit ([#31](https://github.com/rudderlabs/ai-sdk-go/issues/31)) ([b5d1544](https://github.com/rudderlabs/ai-sdk-go/commit/b5d1544ba1505bc9cbd0181aaa986399ae5fabb4))

## [0.2.1](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.2.0...ruddergenai/v0.2.1) (2026-10-27)


### Bug Fixes

* argument_keys set diff, stream usage, app_error, analytics-go 4.4 ([#26](https://github.com/rudderlabs/ai-sdk-go/issues/26)) ([ff4e7a4](https://github.com/rudderlabs/ai-sdk-go/commit/ff4e7a431bba72ccb6be192eb0c002c498b485d5))

## [0.2.0](https://github.com/rudderlabs/ai-sdk-go/compare/ruddergenai/v0.1.0...ruddergenai/v0.2.0) (2026-10-23)


### ⚠ BREAKING CHANGES

* add Flush(ctx) and Shutdown(ctx) with one shared deadline ([#18](https://github.com/rudderlabs/ai-sdk-go/issues/18))

### Features

* add Flush(ctx) and Shutdown(ctx) with one shared deadline ([#18](https://github.com/rudderlabs/ai-sdk-go/issues/18)) ([270a398](https://github.com/rudderlabs/ai-sdk-go/commit/270a3989b9b441777f8c1f7da3fde16aa3ed1434))


### Bug Fixes

* make the integrations releasable with core v0.2.0 ([#20](https://github.com/rudderlabs/ai-sdk-go/issues/20)) ([76cb575](https://github.com/rudderlabs/ai-sdk-go/commit/76cb57528eb130b78ae3bcc9372db066c0dec438))
* price India-region Bedrock models and align MCP event_name fallback ([#14](https://github.com/rudderlabs/ai-sdk-go/issues/14)) ([3594546](https://github.com/rudderlabs/ai-sdk-go/commit/3594546f84858cedb4031c163625a4327bdfb608))


### Miscellaneous

* raise minimum Go version to 1.26.9 ([#12](https://github.com/rudderlabs/ai-sdk-go/issues/12)) ([ebe549b](https://github.com/rudderlabs/ai-sdk-go/commit/ebe549b50605da1e7896f2303a3c223c45ecd516))

## 0.1.0 (2026-10-19)


### ⚠ BREAKING CHANGES

* apply the cross-SDK parity round-up fixes ([#9](https://github.com/rudderlabs/ai-sdk-go/issues/9))

### Features

* add AI interaction events and provider integrations ([#2](https://github.com/rudderlabs/ai-sdk-go/issues/2)) ([ecbd5c6](https://github.com/rudderlabs/ai-sdk-go/commit/ecbd5c660272e4fef84f7ece64406f40d1877749))


### Bug Fixes

* **anthropic,mcp:** send requested_model and pin declared MCP events ([#10](https://github.com/rudderlabs/ai-sdk-go/issues/10)) ([2538907](https://github.com/rudderlabs/ai-sdk-go/commit/2538907b23555abb84ea2983813b6fc9c15ce051))
* apply the cross-SDK parity round-up fixes ([#9](https://github.com/rudderlabs/ai-sdk-go/issues/9)) ([87a76fd](https://github.com/rudderlabs/ai-sdk-go/commit/87a76fd3252458d503398b56f383ed5ad8861dfc))
