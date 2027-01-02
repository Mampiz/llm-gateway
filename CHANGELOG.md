# Changelog

Notable changes to llm-gateway. Format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Tool calls, with OpenAI and Anthropic, streamed or not. Before, a request with
  tools to a `claude-` model lost them without an error, and a tool result was
  rejected.
- `provider_content` in an assistant message with tool calls from Anthropic. Send
  the message back as it came and the model keeps its reasoning between calls.
- `Cache-Control: no-store` in a request gets an answer that is not from the cache.
- Teams. `GATEWAY_POLICY_FILE` says which keys belong to a team and which models it
  may use, and the chart takes the same rules in `policy`.
- Budgets. A team can have a limit in dollars per day or per month, with the prices
  in the policy file. `llmgw_cost_usd_total`, `llmgw_budget_spent_usd` and
  `llmgw_budget_limit_usd` show the spending, and there is an alert at 80%.
- Personal data. With `mask`, the vendors of a team get placeholders instead of
  emails, IBANs, cards and Spanish identity numbers, and the client gets the values
  back in the answer.
- Audit log. `GATEWAY_AUDIT_LOG` writes one JSON line per request with the caller, the
  team, the models, the tools, the tokens, the cost and the reason of a refusal, and
  never the content.
- Tools of MCP servers. `/mcp/SERVER` passes the calls of an agent to a server of the
  Model Context Protocol, and `tools` in the policy says which ones a team may use.
- Azure OpenAI. `azure/NAME` is a deployment of the resource in
  `AZURE_OPENAI_ENDPOINT`, with a key or, in AKS, with the identity of the pod.

### Changed

- The bundled Redis evicts what expires first, so that a full cache never pushes
  out a budget.

### Fixed

- Streams from OpenAI were missing from `llmgw_tokens_total` unless the client asked
  for the token count. The gateway now always asks for it, and passes it on only to
  the clients that did.
- `llmgw_tokens_total` counted the tokens of a streamed fallback under the model
  that had failed.
- A key in `GATEWAY_API_KEYS` without a name appeared whole in the startup error,
  and so in the log. The errors now give its position.

## [1.0.2] 2026-12-30

### Security

- Built with Go 1.26.12 or newer, to pick up CVE fixes in the standard library,
  including CVE-2026-97044 (denial of service).

### Fixed

- The bundled Redis carried the labels the chart selects the gateway by. The
  PodDisruptionBudget counted it as a gateway replica, so a node drain could
  evict every gateway pod at once. The autoscaler averaged its CPU with the
  gateway's, and `kubectl port-forward` to the Service could land on it.
- The Grafana dashboard showed "No data" where a gateway with no errors should
  show an error rate of zero.
- On shutdown, two goroutines could write to the same streamed answer at once.
  Now only the request handler writes to the client.

### Upgrading

- `helm upgrade` is enough. The gateway's own selector is unchanged, so its
  Deployment stays and does a rolling update, as on any chart upgrade.
- Redis is replaced by a new Deployment, now called `<fullname>-redis-cache`,
  and starts empty: rate limits reset and cached answers are paid for once more.
  Its Service keeps its name.

## [1.0.1] 2026-12-07

### Fixed

- The caller that actually made the upstream call in a `singleflight` group was
  counted as a cache hit. Only the callers that shared its answer are now.

### Changed

- The image is built with Go 1.27.
- Verification scripts print in English, matching the rest of the repository.
- The README was rewritten for users, with terminal recordings.
- CI validates the rendered chart with `kubeconform` instead of a live cluster.

## [1.0.0] 2026-09-01

The first release with every capability in place and verified end to end.

### Added

- **One OpenAI-compatible endpoint** in front of OpenAI and Anthropic, with the
  provider chosen per request from the model name. Longest prefix wins, so
  wiring order never changes routing.
- **A canonical schema and an anti-corruption layer per vendor.** Endpoints,
  auth headers, system prompt placement, content shape, stop-reason vocabulary
  and stream framing all differ; none of that vocabulary leaves its package.
- **Streaming over SSE for both vendors**, with heartbeats, an idle timeout, a
  hard cap on total duration, and prompt teardown when a client disconnects.
- **Gateway-issued API keys**, held as SHA-256 digests, with a `-genkey` flag.
- **Per-caller rate limiting** as a token bucket, evaluated as a Lua script
  inside Redis so the limit holds across replicas.
- **Automatic fallback** with jittered exponential backoff and a per-provider
  circuit breaker.
- **A response cache** with `singleflight`, so a burst of identical questions
  costs one upstream call.
- **Prometheus metrics** at `/metrics`, including time to first token.
- **A Helm chart, alerting rules and a Grafana dashboard** under `deploy/`.
- **Vendor parameter passthrough**: fields the gateway does not model reach the
  providers that understand them rather than being rejected or dropped.

### Fixed

Found by auditing every package, each with the test that reproduces it:

- A cancelled probe left a circuit stranded half-open forever, so a recovered
  provider never returned to rotation.
- The in-process rate limiter grew a bucket per caller without bound, and its
  sweep was O(n) per request once over the bound.
- `singleflight` failed every waiting caller when whichever one happened to
  arrive first disconnected.
- A streamed answer had no cap on total duration, and the multiplexer did not
  watch its own context, so a departed client kept paying for tokens.
- A panic partway through a response spliced an error object into it; it now
  aborts the connection instead.
- SIGTERM during any stream exited non-zero, which an orchestrator reads as a
  crash. Streams are now told to wind up first.
- Zero-valued duration settings were accepted and quietly disabled the gateway.
- Response bodies were closed without being drained, so connections could not
  be reused.
- The smoke script reported found matches as failures: `grep -q` closing the
  pipe killed `printf` with SIGPIPE, and `set -o pipefail` promoted that to the
  pipeline's status.

### Security

- Client keys are never stored or logged in plaintext, and a rejected key is
  never echoed back.
- Starting with neither keys nor an explicit opt-out is a startup error.
- Request bodies, upstream error bodies and SSE lines are all read under caps.
- Vendor parameter passthrough cannot overwrite a field the gateway controls.
- The container is built from `scratch` and runs unprivileged with a read-only
  root filesystem.

[1.0.2]: https://github.com/Mampiz/llm-gateway/compare/v1.0.1...v1.0.2
[1.0.1]: https://github.com/Mampiz/llm-gateway/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/Mampiz/llm-gateway/releases/tag/v1.0.0
