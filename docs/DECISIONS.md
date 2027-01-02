# Design decisions

Why the code is the way it is. Every entry records a decision, the alternative
it was chosen over, and what it costs. The rejected ideas are at the bottom,
with the reason they were rejected.

If you are wondering why something is written a particular way, the answer is
probably here rather than in a comment.

## Foundations

- **Phase 1 · Basic proxy.** Single endpoint forwarding to OpenAI, full HTTP
  cycle, error taxonomy with `Retryable`, graceful shutdown.
- **Phase 2 · Multi-provider normalization.** Anthropic client, canonical
  schema, anti-corruption layer per vendor, model-prefix routing, vendor
  passthrough for unmodelled fields.
- **Phase 3 · Streaming (partial).** SSE reader for OpenAI as an iterator;
  handler multiplexes chunks, heartbeats, idle timeout and cancellation with
  a goroutine, a channel and `select`. Anthropic streaming still missing.
- **Infrastructure.** 6 CI workflows, e2e suite, smoke script, fake upstream,
  10 MB scratch image, release pipeline with SBOM, security scanning.

## The record

### Anthropic streaming

Implemented `anthropic.ChatStream` and its iterator in a new `stream.go`,
mirroring the OpenAI one. Phase 3 is now complete: both vendors stream.

**Decisions**

- **Dispatch on the payload's `type` field, not the `event:` line.** The
  vendor sends both and they always agree, but keying off the JSON means one
  parser instead of two and no chance of the two drifting apart.
- **Metadata is stitched across events.** `message_start` carries the id, the
  model and `input_tokens`; `message_delta` carries the stop reason and
  `output_tokens`; the total exists in neither. The iterator holds that state
  between calls, which is why it has more fields than the OpenAI one.
- **`message_stop` is the clean end.** There is no `[DONE]` here, so a stream
  that ends without it is reported as truncated rather than complete.
- **A mid-stream `error` event becomes `Stream.Err`.** The vendor reports late
  failures inside a 200 response; surfacing them any other way would let a
  broken answer look finished.
- **Deltas that are neither text nor tool calls are dropped.** Reasoning does not
  belong in the answer.
- **Extracted `mapStopReason`** out of `fromAnthropic` so the buffered and the
  streaming paths share one mapping table instead of two copies that could
  drift. Behaviour unchanged; the existing tests cover it.

### Tool calls

The canonical schema now models tools, tool calls and tool results, so an agent
can work through the gateway with either vendor.

**Decisions**

- **All the results of a turn go in one message to Anthropic.** The canonical
  schema has one message per result. Sent apart, they tell the model that calls
  come one at a time.
- **The assistant turn goes back exactly as Anthropic wrote it**, in
  `provider_content`. Its reasoning blocks are signed, and the API refuses a turn
  where some are missing or out of order. The canonical fields cannot express
  them, so rebuilding the turn from those would lose the reasoning. The rejected
  alternative, keeping the turns in the gateway, would have given it state to
  share between replicas.
- **OpenAI never receives `provider_content`.** It rejects unknown fields, and a
  conversation can reach it halfway through a failover.
- **While streaming, `provider_content` is not sent.** The calls arrive, and the
  turn is rebuilt from them without its reasoning. An agent that needs it should
  not stream.
- **`Cache-Control: no-store` skips the cache.** An evaluation asks the same
  question many times to see how the answers vary.

### Gateway API keys and authentication

New `internal/auth` package, a `requireAuth` middleware, and the caller's name
carried in the request context for the phases that follow.

**Decisions**

- **Secrets are stored as SHA-256 digests only.** The process never holds a
  usable credential, so a memory dump or a stray state log leaks nothing.
  Comparison goes through `subtle.ConstantTimeCompare`.
- **Refusing to start beats defaulting to open.** With neither
  `GATEWAY_API_KEYS` nor `GATEWAY_AUTH_DISABLED=true`, the gateway exits with a
  message naming both options. An unauthenticated gateway is reachable, but
  only on purpose.
- **`/healthz` is not guarded.** A probe that needs a credential stops working
  exactly when something is wrong.
- **Duplicate secrets are a configuration error.** Two callers sharing one
  credential would make rate limit buckets and audit trails meaningless.
- **`-genkey` lives in the binary.** Issuing a key needs no openssl, no
  scripts, nothing else installed.
- **The 401 never echoes what was presented**, and an unknown key logs
  identically to a malformed one.

 Smoke grew to 29 checks.

### Distributed rate limiting

New `internal/ratelimit` package with two implementations behind one
interface, plus a middleware that meters every authenticated caller. First
external dependency in the project: `github.com/redis/go-redis/v9`.

**Decisions**

- **Token bucket, not a fixed window.** A window per minute lets a caller
  spend a whole allowance in the last second of one window and again in the
  first second of the next. A bucket absorbs bursts up to its size while
  capping the sustained rate.
- **The bucket runs as a Lua script inside Redis.** Read-modify-write from Go
  is a race: two replicas reading "one token left" at the same instant both
  allow, and the effective limit multiplies by the replica count. Redis
  evaluates a script atomically. `TestRedis_SharesOneBucketAcrossInstances`
  exists specifically to catch a regression here.
- **The clock comes from the gateway, not from Redis.** Keeps the script
  deterministic and replicable; instances need only agree on time to within a
  refill interval, which NTP covers.
- **Buckets carry a TTL.** Otherwise Redis grows one key per caller forever.
- **Metered on the authenticated caller, never on the address.** Clients
  behind one NAT would otherwise share an allowance, and a client that changes
  address would get a fresh one. Forwarding headers are not trusted: anyone
  can set them.
- **Fail open on limiter errors, and log loudly.** A limiter outage becoming a
  gateway outage is the larger failure.
- **Integration tests need a real Redis** and run behind the `integration`
  build tag, with a Redis service container in CI. Faking the script would
  test nothing that matters.

 Smoke grew to 35 checks.

### Automatic fallback and circuit breaker

New `provider.Router` owning the retry policy and one circuit breaker per
provider, plus `provider.Breaker` as a three-state machine. The handler now
goes through the router instead of resolving a single provider.

**Decisions**

- **Falling back rewrites the model, not just the provider.** `gpt-4o-mini`
  does not exist on Anthropic, so a chain that only swapped vendors would
  always fail. Configured as one variable: `model:fallback|fallback`.
- **Only retryable errors fail over.** `provider.Error.Retryable`, written in
  phase 1 for exactly this, decides. A 400 is returned verbatim and the chain
  stops.
- **Full jitter on the backoff.** The exponential curve matters less than the
  jitter: without it, every client that failed together retries together.
- **One probe at a time in half-open.** Letting a crowd through on the first
  hopeful moment puts the provider straight back under the load that broke it.
- **Cancellation is not a provider failure.** A caller giving up must not
  count against a circuit or spend the rest of the chain.
- **Unresolvable fallback targets are skipped, not fatal.** A chain naming a
  model this deployment does not serve should degrade, not break a request
  that could still be served.
- **Streaming fails over only before the first frame.** After that the status
  is committed and splicing two completions would corrupt the answer.
- **One generic `do` serves both paths**, so buffered and streaming cannot
  drift apart in how they fail over.
- **`/healthz` reports circuit state.** It is the first thing to look at when
  answers start coming from the wrong vendor.

 Smoke grew to 39 checks.

### Prometheus metrics

New `internal/metrics` package and a `/metrics` endpoint, with recording hooks
in both the buffered and the streaming paths.

**Decisions**

- **The model label is capped at 100 distinct values.** A label taken from user
  input is the classic way to kill a Prometheus server: one fresh model name
  per request is one fresh time series per request. Past the cap everything
  collapses into `other`, losing detail but never the server.
- **`llmgw_rate_limited_total` carries no caller label** for the same reason,
  with the added wrinkle that the dimension would be attacker-controlled.
- **Duration buckets run to 160 seconds.** The client library's defaults stop
  at 10, which would put most streamed answers in `+Inf`.
- **First-token latency is its own histogram.** On a streamed answer the total
  duration is not what a user perceives; the wait for the first word is.
- **Outcomes are a small closed set** (`ok`, `client_error`, `upstream_error`,
  `timeout`, `cancelled`). They are label values, so the set has to stay
  bounded.
- **A request served by nobody is still counted**, under provider `none`,
  or the error rate would hide the outages that never reached a vendor.
- **`/metrics` is unauthenticated**, like `/healthz`: it exposes counts rather
  than content, and a scrape endpoint needing a credential is one more thing
  for a monitoring stack to get wrong.
- **A dedicated registry, not the default one.** The process publishes what it
  chooses to, not whatever a dependency happened to register.

 Smoke grew to 46 checks.

### Response cache

New `internal/cache` package with in-memory and Redis stores, plus
`singleflight` in front of it.

**Decisions**

- **Exact match, not semantic.** Semantic caching needs embeddings and a
  similarity threshold, and returns the wrong answer the moment the threshold
  is off. This one either matches or it does not.
- **The key is a digest of a struct, not a concatenation.** Field boundaries
  stay unambiguous, so a model `a` with message `bc` cannot collide with model
  `ab` and message `c`. Unmodelled vendor parameters are included, since one
  of them can change the answer completely.
- **`singleflight` collapses identical concurrent requests.** This is the case
  a plain lookup cannot help with: under a burst of the same question none of
  the copies has stored anything yet, so every one would go upstream.
- **A cache failure degrades to a miss.** A broken cache makes the gateway
  slower, never broken.
- **Cache hits do not count tokens.** Counting them again would inflate the
  cost the dashboard reports for something that cost nothing.
- **Redis needs no Lua here**, unlike the rate limiter: storing an answer twice
  is redundant, whereas two replicas both spending the last token is wrong.
- **Streaming is not cached.** Replaying a stream faithfully needs the frame
  timing too, and accumulating a copy while forwarding adds a failure mode to
  the hot path for a case that repeats far less often.
- **Off by default.** Reusing an answer is a product decision, not a default
  the operator should discover from a bill.

 Smoke grew to 49 checks.

### Bug hunt

Eight defects found by reading every package and reproducing each one with a
failing test before fixing it. Every fix carries the test that proves it.

1. **A cancelled probe stranded a circuit forever.** Half-open hands out one
   probe slot, and three paths in the fallback loop returned without reporting
   an outcome. A caller that took the slot and gave up kept it, so the circuit
   refused everything from then on and a recovered provider never came back.
   Fixed with `Breaker.Release` and a deferred call that also covers a panic.
2. **The in-process rate limiter grew without bound.** With authentication
   disabled the bucket key is a client address, so the map grew for the life of
   the process: a memory leak with a rate limit attached. Now bounded, dropping
   fully refilled buckets first, since those refund nothing.
3. **The sweep was O(n) per request once over the bound**, turning a flood of
   distinct callers into quadratic work. Now spaced out, so the cost amortises.
4. **`singleflight` failed every follower when the leader disconnected.** The
   shared call ran on whichever context arrived first. The deadline is kept,
   the cancellation is not.
5. **No cap on a whole streamed answer.** The idle timeout catches silence, not
   an upstream that never stops talking, which could hold a connection, a
   goroutine and a paid-for call indefinitely.
6. **The streaming select did not watch its context**, so a client that walked
   away was noticed only at the next chunk or heartbeat, paying for tokens in
   between.
7. **A panic partway through a response spliced an error object into it.** The
   status was already on the wire, so the recovery corrupted whatever was being
   streamed and logged a superfluous WriteHeader. It now aborts the connection,
   which is the honest signal, and still answers cleanly when nothing was sent.
8. **SIGTERM during any stream exited with code 1.** Streams outlive any
   sensible grace period, so `Shutdown` always timed out and an orchestrator
   read a normal rolling deploy as a crash. Streams are now told to wind up
   first, and an expired grace period logs rather than fails.

Two more, outside the gateway itself:

- **A provider returning neither a result nor an error panicked the handler.**
  Now a diagnosable 502 rather than an opaque recovered 500.
- **The smoke script reported found matches as failures.** `grep -q` exits on
  the first match and closes the pipe; `printf` died of SIGPIPE and
  `set -o pipefail` turned that into the pipeline's status. Only bodies large
  enough that `printf` was still writing were affected, which is why only the
  29 KB metrics scrape ever flaked. Twenty consecutive green runs since.

Also fixed while reading: unusable zero durations accepted silently, response
bodies closed without draining (so connections could not be reused), and a
plain mutex on the metrics hot path.

### Teams and allowed models

New `internal/policy` package. A YAML file groups the keys into teams and lists
the models of each one.

**Decisions**

- **A file, not an admin API.** A file in Git already has review, history and a
  way back. An API would need its own users, its own storage and its own audit.
- **The secrets stay out of it.** The file names the keys, and
  `GATEWAY_API_KEYS` holds them. Whoever reviews a permission does not need to
  see a credential.
- **Every doubt is an error at startup.** A key without a team, a key in two
  teams, a key that does not exist, an unknown field: each one would otherwise
  be a permission that nobody meant.
- **The rule follows the request into the fallback.** Checking only the model
  that was asked for would let an outage hand a team a model it may not use.
- **Teams do not share the cache**, even with the shared scope. The answer to a
  request may come from a fallback, so an entry written for one team can hold
  the answer of a model that another may not use.
- **The refusals have the team as a label.** Teams come from the file, so their
  number is known, unlike the callers of the rate limiter.

### Budgets

New `internal/budget` package, prices in the policy file, and three metrics.

**Decisions**

- **Check before, count after.** The cost is only known at the end, so requests in
  flight can go over the limit together. Reserving the worst case of each one
  would refuse work that fits, and cutting an answer halfway wastes what it cost.
- **Whole numbers of billionths of a dollar.** A cheap model costs 0.0000001 USD
  per token. Adding floats many times drifts, and adding integers does not.
- **No built-in prices.** They change without notice and companies negotiate them.
  A price that is wrong in silence is worse than one that the operator must write.
- **A budget needs prices.** Without the price of a model, a limit on it stops
  nothing, so the request is refused with the reason and the fallback skips it.
- **The gateway asks OpenAI for the usage of every stream.** The first version of
  the metrics trusted the client to ask, and so it missed most streams.
- **An answer without a token count is estimated, a little high.** Otherwise, to
  hang up on the last word would be a way to work for free.
- **A Redis failure does not stop the teams, and does not free them either.** Each
  instance goes on from the last total and hands over its part later. Refusing
  everything would turn a Redis restart into an outage, and forgetting would turn
  it into a free day.
- **An empty Redis gets its total back.** The script raises the total to the
  highest one that the caller has seen before it adds. It runs in Redis, so the
  instances that do it at once agree. What they spent between the loss and the
  first of them may be missing.

**Known limits**

- If Redis and every replica restart at the same time, the count starts again.
  The bundled Redis has no disk. Use one with persistence if that matters.
- Hidden reasoning is part of the usage that vendors report, but not of an
  estimate, which only sees the text.

### Personal data

New `internal/mask` package, chosen by each team in the policy file.

**Decisions**

- **Placeholders that come back, not asterisks.** With `***` the model cannot write
  to the customer, and people turn off what gets in their way.
- **Numbered by order of appearance.** The same value has the same placeholder in the
  whole conversation, so the model can tell two people apart. As a conversation only
  grows at the end, its beginning does not change and the vendor can still cache it.
- **Only what can be checked.** An IBAN, a card and a DNI have a control digit. The
  expressions take the longest candidate, and the control digit decides where it ends,
  because people write numbers in groups and put other numbers after them.
- **No model to find names.** It would add a second model to the path of every request,
  with its own latency and its own mistakes. The README says what is not covered.
- **Before the cache, not after.** The cache then has no personal data. It also means
  that two people who ask the same about themselves share one answer, and each one
  reads their own data.
- **A stream holds back as little as possible.** Only the text from a `[` that may
  still become one of the placeholders of this request.
- **`provider_content` passes untouched.** The vendor signs it. What came through the
  gateway has placeholders, but a client can put there whatever it wants.

**Known limits**

- The descriptions and schemas of the tools are not masked. They are written by a
  developer, not by a customer.
- If the model writes a placeholder in another way, such as `EMAIL_1` without the
  brackets, the client reads that.

### Audit log

New `internal/audit` package and one middleware around the API route.

**Decisions**

- **No content, ever.** There is no option for it. A log that support, security and
  finance can read would undo the masking, and would hold more personal data than
  the application itself.
- **The names of the tools are in.** With agents, the question after an incident is
  not only which model answered but what it tried to do.
- **The middleware is outside the authentication**, so a wrong key also leaves a
  record. It writes the record in a deferred call, so a panic does too.
- **A full disk does not stop the answers.** It counts in
  `llmgw_audit_failures_total`, which has an alert. If your rules say that nothing may
  happen without a record, this is the decision to change.
- **One line of JSON on the standard output.** In Kubernetes something already
  collects it. `"type":"audit"` tells it apart from the other lines.

### Azure OpenAI

New `internal/provider/azure` package, on top of the client of `openai`.

**Decisions**

- **The v1 API and nothing older.** It is the one of OpenAI at another address, with no
  `api-version` in every request, so the package only adds the credentials and the name
  of the deployment.
- **An explicit prefix.** The name of a deployment is free and is often the name of the
  model, so `gpt-4o` alone would be ambiguous. `azure/` also makes the fallback between
  the two readable.
- **The identity of the pod before a key.** The exchange with Entra ID is one request, so
  it is written here with the standard library rather than with the SDK of Azure. It
  covers Workload Identity only. A managed identity of a virtual machine is another
  protocol, and the gateway runs in Kubernetes.
- **One token for all the requests**, renewed at four fifths of its life, with the file
  of Kubernetes read again each time.
- **No token means that the provider is out of reach**, and not that the request is
  wrong. So the circuit opens and the fallback answers.
- **`*` in the policy now means any text, slashes too.** With shell patterns, `"*"` left
  out every model of Azure.

**Known limits**

- Written from the documentation of Microsoft, which gives two audiences for the token.
  The default is the one in the pages of the v1 API. It has not met a real resource yet.

### Tools of MCP servers

New `internal/mcp` package and one route, `/mcp/{server}`.

**Decisions**

- **A message is written again and never copied.** Two JSON readers can disagree about a field that is there twice, or
  that is in capitals. Then the gateway would check one tool and the server would run another. A fuzz test looks for a
  message with two readings.
- **The body decides, and the headers have to agree.** The protocol repeats the method and the tool in headers so that a
  proxy does not need to read the body. Trusting them would let a caller write anything there.
- **A list of what passes, not of what does not.** A method that the gateway does not know, such as `resources/read`,
  could reach data that no rule speaks about.
- **A tool that is not allowed gets an error of the protocol, with the status 200.** The agent reads it and can go on.
  After a 403 many clients take the whole server for lost.
- **The list is filtered, and the call is checked too.** Hiding a tool saves tokens and temptations. It is not a control.
- **Sessions are sealed with the key of the client** instead of kept in a table. Every replica can check them, and a
  session id that leaks, or that a server gives twice, is of no use to another key. A new key ends the sessions.
- **`cacheScope` becomes `private`.** A server may say that its list is the same for everybody, and after the filter it
  is not.
- **No redirects.** One would take the token of the gateway to wherever the server says.

**What it costs**

- The gateway reads every message, so it is not a plain proxy and has to learn what the protocol changes.
- Each step of a client is a request for the rate limiter, and the official client makes three to call
  one tool, or six with a server of an older version.

## Discarded ideas

- **Semantic caching.** Listed as a bonus in the original plan. Needs an
  embedding model in the request path and a similarity threshold that is wrong
  in both directions; the exact-match cache is honest about what it does.
- **Caching streamed answers.** Would need to accumulate a copy while
  forwarding and replay frame timing on a hit. Real, but it adds a failure
  mode to the hot path for the case that repeats least.
- **LRU eviction in the in-memory cache.** Recency tracking means a linked
  list and a write on every read; for entries that expire on a timer anyway it
  buys very little.
- **Per-caller labels on the rate limit metric.** An unbounded,
  attacker-controlled label dimension is how a Prometheus server dies.
