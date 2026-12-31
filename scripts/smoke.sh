#!/usr/bin/env bash
# Starts a fake upstream and the gateway, drives every route through them and
# reports pass/fail per check. Everything is torn down on exit, including on
# Ctrl-C or an early failure.
#
#   make smoke
set -uo pipefail

cd "$(dirname "$0")/.."

GW_KEY=${GW_KEY:-gw_smoketestkey}
FAKE_PORT=${FAKE_PORT:-9000}
GW_PORT=${GW_PORT:-8080}
GW="http://127.0.0.1:${GW_PORT}"

green() { printf '\033[32m%s\033[0m' "$1"; }
red()   { printf '\033[31m%s\033[0m' "$1"; }
dim()   { printf '\033[2m%s\033[0m' "$1"; }

pass=0
fail=0

# check <name> <expected-status> <curl args...>
check() {
  local name=$1 want=$2; shift 2
  local body status
  body=$(curl -sS -o /tmp/smoke.body -w '%{http_code}' "$@" 2>/dev/null)
  status=$body
  if [ "$status" = "$want" ]; then
    printf '  %s %-46s %s\n' "$(green '✓')" "$name" "$(dim "HTTP $status")"
    pass=$((pass + 1))
  else
    printf '  %s %-46s %s\n' "$(red '✗')" "$name" "$(red "HTTP $status, want $want")"
    sed 's/^/      /' /tmp/smoke.body 2>/dev/null | head -3
    fail=$((fail + 1))
  fi
}

# contains <name> <needle> <curl args...>
contains() {
  local name=$1 needle=$2; shift 2
  local body rc
  body=$(curl -sS --fail-with-body "$@" 2>/dev/null); rc=$?
  if grep -q -F -- "$needle" <<<"$body"; then
    printf '  %s %-46s %s\n' "$(green '✓')" "$name" "$(dim "contains '$needle'")"
    pass=$((pass + 1))
  else
    printf '  %s %-46s %s\n' "$(red '✗')" "$name" "$(red "no contains '$needle'")"
    printf '      %s\n' "$(dim "curl exited $rc, ${#body} bytes")"
    printf '      %s\n' "$body" | head -3
    fail=$((fail + 1))
  fi
}

# icontains <name> <needle> <curl args...>   case-insensitive contains
icontains() {
  local name=$1 needle=$2; shift 2
  local body rc
  body=$(curl -sS --fail-with-body "$@" 2>/dev/null); rc=$?
  if grep -qi -F -- "$needle" <<<"$body"; then
    printf '  %s %-46s %s\n' "$(green '✓')" "$name" "$(dim "contains '$needle'")"
    pass=$((pass + 1))
  else
    printf '  %s %-46s %s\n' "$(red '✗')" "$name" "$(red "no contains '$needle'")"
    printf '      %s\n' "$(dim "curl exited $rc, ${#body} bytes")"
    printf '      %s\n' "$body" | head -3
    fail=$((fail + 1))
  fi
}

# absent <name> <needle> <curl args...>
absent() {
  local name=$1 needle=$2; shift 2
  local body rc
  body=$(curl -sS --fail-with-body "$@" 2>/dev/null); rc=$?
  if grep -q -F -- "$needle" <<<"$body"; then
    printf '  %s %-46s %s\n' "$(red '✗')" "$name" "$(red "leaked '$needle' (curl $rc)")"
    fail=$((fail + 1))
  else
    printf '  %s %-46s %s\n' "$(green '✓')" "$name" "$(dim "no '$needle'")"
    pass=$((pass + 1))
  fi
}

json() { printf '%s' "$1"; }
post() { echo -H 'Content-Type: application/json'; }

cleanup() {
  [ -n "${FB_PID:-}" ]   && kill "$FB_PID"   2>/dev/null
  [ -n "${RL_PID:-}" ]   && kill "$RL_PID"   2>/dev/null
  [ -n "${GW_PID:-}" ]   && kill "$GW_PID"   2>/dev/null
  [ -n "${FAKE_PID:-}" ] && kill "$FAKE_PID" 2>/dev/null
  wait 2>/dev/null
}
trap cleanup EXIT INT TERM

echo "== building =="
go build -o bin/gateway ./cmd/gateway || exit 1
go build -o bin/fakeupstream ./cmd/fakeupstream || exit 1

echo "== starting the fake upstream on :${FAKE_PORT} =="
./bin/fakeupstream -addr ":${FAKE_PORT}" > /tmp/smoke-fake.log 2>&1 &
FAKE_PID=$!

echo "== starting the gateway on :${GW_PORT} =="
GATEWAY_ADDR=":${GW_PORT}" \
GATEWAY_LOG_LEVEL=warn \
GATEWAY_API_KEYS="smoke:${GW_KEY}" \
OPENAI_API_KEY=sk-fake-openai \
OPENAI_BASE_URL="http://127.0.0.1:${FAKE_PORT}/v1" \
ANTHROPIC_API_KEY=sk-fake-anthropic \
ANTHROPIC_BASE_URL="http://127.0.0.1:${FAKE_PORT}/v1" \
GATEWAY_CACHE_TTL=60s \
  ./bin/gateway > /tmp/smoke-gw.log 2>&1 &
GW_PID=$!

for _ in $(seq 40); do
  curl -sf "${GW}/healthz" >/dev/null 2>&1 && break
  sleep 0.25
done
if ! curl -sf "${GW}/healthz" >/dev/null 2>&1; then
  red "the gateway never came up"; echo; cat /tmp/smoke-gw.log; exit 1
fi

CT=(-H 'Content-Type: application/json' -H "Authorization: Bearer ${GW_KEY}")
OPENAI_REQ='{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}'
CLAUDE_REQ='{"model":"claude-sonnet-5","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"},{"role":"system","content":"in English"}]}'
MOCK_REQ='{"model":"mock-1","messages":[{"role":"user","content":"hello"}]}'

echo
echo "== health =="
check "healthz responds"                200 "${GW}/healthz"
contains "lists all three providers"   "anthropic" "${GW}/healthz"

echo
echo "== routing by model =="
check    "gpt-*     -> openai"          200 "${CT[@]}" -d "$OPENAI_REQ" "${GW}/v1/chat/completions"
contains "answer came from openai"    "openai heard" "${CT[@]}" -d "$OPENAI_REQ" "${GW}/v1/chat/completions"
check    "claude-*  -> anthropic"       200 "${CT[@]}" -d "$CLAUDE_REQ" "${GW}/v1/chat/completions"
contains "answer came from anthropic" "anthropic heard" "${CT[@]}" -d "$CLAUDE_REQ" "${GW}/v1/chat/completions"
check    "mock-*    -> mock"            200 "${CT[@]}" -d "$MOCK_REQ" "${GW}/v1/chat/completions"

echo
echo "== Anthropic translation =="
absent   "thinking blocks filtered out"   "MUST NOT REACH" "${CT[@]}" -d "$CLAUDE_REQ" "${GW}/v1/chat/completions"
contains "translated back to OpenAI shape"     '"object":"chat.completion"' "${CT[@]}" -d "$CLAUDE_REQ" "${GW}/v1/chat/completions"
contains "usage remapped and totalled"     '"total_tokens":16' "${CT[@]}" -d "$CLAUDE_REQ" "${GW}/v1/chat/completions"

echo
echo "== tool calls =="
TOOLS='"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]'
ASK='{"role":"user","content":"weather?"}'
CALL='{"id":"toolu_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Barcelona\"}"}}'
WROTE='[{"type":"thinking","thinking":"","signature":"signed-by-the-vendor"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Barcelona"}}]'
TURN='{"role":"assistant","content":"","tool_calls":['"$CALL"'],"provider_content":'"$WROTE"'}'
RESULT='{"role":"tool","tool_call_id":"toolu_1","content":"22 degrees"}'
for model in gpt-4o-mini claude-sonnet-5; do
  contains "${model}: asks for the tool"  '"finish_reason":"tool_calls"' "${CT[@]}" -d '{"model":"'"$model"'","messages":['"$ASK"'],'"$TOOLS"'}' "${GW}/v1/chat/completions"
  # The same history for both, as after a failover from Anthropic to OpenAI.
  contains "${model}: reads the result"   'read the result' "${CT[@]}" -d '{"model":"'"$model"'","messages":['"$ASK,$TURN,$RESULT"'],'"$TOOLS"'}' "${GW}/v1/chat/completions"
done
contains "the vendor's own turn reaches the caller" 'signed-by-the-vendor' "${CT[@]}" -d '{"model":"claude-sonnet-5","messages":['"$ASK"'],'"$TOOLS"'}' "${GW}/v1/chat/completions"

echo
echo "== authentication =="
NOAUTH=(-H 'Content-Type: application/json')
check "no key -> 401"                401 "${NOAUTH[@]}" -d "$OPENAI_REQ" "${GW}/v1/chat/completions"
check "unknown key -> 401"           401 "${NOAUTH[@]}" -H 'Authorization: Bearer gw_wrong' -d "$OPENAI_REQ" "${GW}/v1/chat/completions"
check "healthz stays open"           200 "${GW}/healthz"

echo
echo "== request validation =="
check "malformed JSON -> 400"          400 "${CT[@]}" -d '{"model":' "${GW}/v1/chat/completions"
check "no model -> 400"                400 "${CT[@]}" -d '{"messages":[{"role":"user","content":"h"}]}' "${GW}/v1/chat/completions"
check "no messages -> 400"             400 "${CT[@]}" -d '{"model":"gpt-4o"}' "${GW}/v1/chat/completions"
check "unknown fields accepted"   200 "${CT[@]}" -d '{"model":"gpt-4o","messages":[{"role":"user","content":"h"}],"top_p":0.9,"presence_penalty":1}' "${GW}/v1/chat/completions"
check "GET on the endpoint -> 405"       405 "${GW}/v1/chat/completions"
check "unknown route -> 404"         404 "${GW}/nope"

echo
echo "== streaming =="
STREAM_REQ='{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hello"}]}'
check    "stream returns 200"             200 "${CT[@]}" -d "$STREAM_REQ" "${GW}/v1/chat/completions"
contains "emits SSE frames"                "data: " "${CT[@]}" -d "$STREAM_REQ" "${GW}/v1/chat/completions"
contains "ends with [DONE]"              "[DONE]" "${CT[@]}" -d "$STREAM_REQ" "${GW}/v1/chat/completions"
contains "text arrives as deltas"        '"delta"' "${CT[@]}" -d "$STREAM_REQ" "${GW}/v1/chat/completions"

CLAUDE_STREAM='{"model":"claude-sonnet-5","stream":true,"messages":[{"role":"user","content":"hello"}]}'
check    "claude-* streams too"   200 "${CT[@]}" -d "$CLAUDE_STREAM" "${GW}/v1/chat/completions"
contains "translated to OpenAI chunks"      '"chat.completion.chunk"' "${CT[@]}" -d "$CLAUDE_STREAM" "${GW}/v1/chat/completions"
absent   "pings never reach the client"    '"ping"' "${CT[@]}" -d "$CLAUDE_STREAM" "${GW}/v1/chat/completions"

echo
echo "== upstream error propagation =="
kill "$FAKE_PID" 2>/dev/null; wait "$FAKE_PID" 2>/dev/null
./bin/fakeupstream -addr ":${FAKE_PORT}" -fail 429 >> /tmp/smoke-fake.log 2>&1 &
FAKE_PID=$!
sleep 1
# A distinct body per check: the cache would otherwise serve the answer from
# the healthy run above and these would never reach the upstream at all.
check    "upstream 429 propagates"  429 "${CT[@]}" -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"a question for the 429"}]}' "${GW}/v1/chat/completions"
contains "vendor message preserved" "told to fail" "${CT[@]}" -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"a question for the error message"}]}' "${GW}/v1/chat/completions"

kill "$FAKE_PID" 2>/dev/null; wait "$FAKE_PID" 2>/dev/null
check "upstream down -> 502"           502 "${CT[@]}" -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"a question for the dead upstream"}]}' "${GW}/v1/chat/completions"
contains "healthz exposes the circuits"  "circuits" "${GW}/healthz"

echo
echo "== response cache =="
CACHE_REQ='{"model":"mock-1","messages":[{"role":"user","content":"pregunta cacheable unica"}]}'
icontains "first call -> MISS"          "x-cache: MISS" -D - -o /dev/null "${CT[@]}" -d "$CACHE_REQ" "${GW}/v1/chat/completions"
icontains "second call -> HIT"           "x-cache: HIT"  -D - -o /dev/null "${CT[@]}" -d "$CACHE_REQ" "${GW}/v1/chat/completions"
icontains "different question -> MISS"        "x-cache: MISS" -D - -o /dev/null "${CT[@]}" -d '{"model":"mock-1","messages":[{"role":"user","content":"otra distinta"}]}' "${GW}/v1/chat/completions"

echo
echo "== metrics =="
check    "/metrics responds"               200 "${GW}/metrics"
contains "counts requests"               "llmgw_requests_total" "${GW}/metrics"
contains "latency histogram"          "llmgw_request_duration_seconds" "${GW}/metrics"
contains "counts tokens"              "llmgw_tokens_total" "${GW}/metrics"
contains "circuit state"         "llmgw_circuit_state" "${GW}/metrics"
contains "Go runtime metrics"      "go_goroutines" "${GW}/metrics"
check    "/metrics needs no credential"     200 "${NOAUTH[@]}" "${GW}/metrics"

echo
echo "== automatic fallback =="
# Restart the fake so only the OpenAI dialect is unreachable is not possible
# with one process, so instead point the gateway's primary at a dead port and
# let the chain reach the live secondary.
FB_PORT=$((GW_PORT + 2))
./bin/fakeupstream -addr ":${FAKE_PORT}" >> /tmp/smoke-fake.log 2>&1 &
FAKE_PID=$!
sleep 1
GATEWAY_ADDR=":${FB_PORT}" \
GATEWAY_LOG_LEVEL=error \
GATEWAY_API_KEYS="smoke:${GW_KEY}" \
OPENAI_API_KEY=sk-fake-openai \
OPENAI_BASE_URL="http://127.0.0.1:1/v1" \
ANTHROPIC_API_KEY=sk-fake-anthropic \
ANTHROPIC_BASE_URL="http://127.0.0.1:${FAKE_PORT}/v1" \
GATEWAY_FALLBACK_MODELS="gpt-4o-mini:claude-sonnet-5" \
GATEWAY_RETRY_BASE_DELAY=1ms \
  ./bin/gateway > /tmp/smoke-fb.log 2>&1 &
FB_PID=$!
for _ in $(seq 40); do curl -sf "http://127.0.0.1:${FB_PORT}/healthz" >/dev/null 2>&1 && break; sleep 0.25; done

FB="http://127.0.0.1:${FB_PORT}"
check    "primary down -> 200 via fallback" 200 "${CT[@]}" -d "$OPENAI_REQ" "${FB}/v1/chat/completions"
contains "the secondary answers"   "anthropic heard" "${CT[@]}" -d "$OPENAI_REQ" "${FB}/v1/chat/completions"
contains "the primary's circuit opens"   "open" "${FB}/healthz"
kill "$FB_PID" 2>/dev/null; wait "$FB_PID" 2>/dev/null

echo
echo "== rate limiting =="
RL_PORT=$((GW_PORT + 1))
GATEWAY_ADDR=":${RL_PORT}" \
GATEWAY_LOG_LEVEL=error \
GATEWAY_API_KEYS="smoke:${GW_KEY}" \
GATEWAY_RATE_LIMIT_RPS=0.01 \
GATEWAY_RATE_LIMIT_BURST=2 \
  ./bin/gateway > /tmp/smoke-rl.log 2>&1 &
RL_PID=$!
for _ in $(seq 40); do curl -sf "http://127.0.0.1:${RL_PORT}/healthz" >/dev/null 2>&1 && break; sleep 0.25; done

RL="http://127.0.0.1:${RL_PORT}"
check "1 of 2 in the burst -> 200"          200 "${CT[@]}" -d "$MOCK_REQ" "${RL}/v1/chat/completions"
check "2 of 2 in the burst -> 200"          200 "${CT[@]}" -d "$MOCK_REQ" "${RL}/v1/chat/completions"
check "past the burst -> 429"           429 "${CT[@]}" -d "$MOCK_REQ" "${RL}/v1/chat/completions"
contains "Retry-After header"          "Retry-After" -D - -o /dev/null "${CT[@]}" -d "$MOCK_REQ" "${RL}/v1/chat/completions"
icontains "X-RateLimit-Limit header"   "x-ratelimit-limit" -D - -o /dev/null "${CT[@]}" -d "$MOCK_REQ" "${RL}/v1/chat/completions"
icontains "X-RateLimit-Remaining header" "x-ratelimit-remaining" -D - -o /dev/null "${CT[@]}" -d "$MOCK_REQ" "${RL}/v1/chat/completions"
kill "$RL_PID" 2>/dev/null; wait "$RL_PID" 2>/dev/null

echo
echo "== teams =="
TM_PORT=$((GW_PORT + 3))
POLICY=$(mktemp)
AUDIT=$(mktemp)
cat > "$POLICY" <<'YAML'
teams:
  payments: {keys: [alice], models: ["mock-*"]}
  research: {keys: [bob], models: ["*"]}
  intern: {keys: [carol], models: ["*"], budget: {usd: 1, per: day}}
  support: {keys: [dora], models: ["*"], mask: [email, iban, card, dni]}
prices:
  "gpt-*": {input: 50000, output: 50000} # 0.65 USD for the 13 tokens of the fake
YAML
GATEWAY_ADDR=":${TM_PORT}" \
GATEWAY_LOG_LEVEL=error \
GATEWAY_API_KEYS="alice:gw_alicesmokekey,bob:gw_bobsmokekey,carol:gw_carolsmokekey,dora:gw_dorasmokekey" \
GATEWAY_POLICY_FILE="$POLICY" \
GATEWAY_AUDIT_LOG="$AUDIT" \
AZURE_OPENAI_ENDPOINT="http://127.0.0.1:${FAKE_PORT}" \
AZURE_OPENAI_API_KEY=smoke \
OPENAI_API_KEY=sk-smoke \
OPENAI_BASE_URL="http://127.0.0.1:${FAKE_PORT}/v1" \
  ./bin/gateway > /tmp/smoke-tm.log 2>&1 &
TM_PID=$!
TM="http://127.0.0.1:${TM_PORT}"
for _ in $(seq 40); do curl -sf "${TM}/healthz" >/dev/null 2>&1 && break; sleep 0.25; done
ALICE=(-H "Authorization: Bearer gw_alicesmokekey" -H "Content-Type: application/json")
BOB=(-H "Authorization: Bearer gw_bobsmokekey" -H "Content-Type: application/json")
GPT_REQ='{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}'
check "a model of the team -> 200"      200 "${ALICE[@]}" -d "$MOCK_REQ" "${TM}/v1/chat/completions"
check "a model of another team -> 403"  403 "${ALICE[@]}" -d "$GPT_REQ" "${TM}/v1/chat/completions"
check "the other team -> 200"           200 "${BOB[@]}" -d "$GPT_REQ" "${TM}/v1/chat/completions"
contains "the refusal is counted" 'llmgw_policy_refusals_total{reason="model",team="payments"} 1' "${TM}/metrics"
contains "a deployment of Azure" "openai" "${BOB[@]}" -d "${GPT_REQ/gpt-4o-mini/azure/gpt-4o}" "${TM}/v1/chat/completions"
check "that another team may not use" 403 "${ALICE[@]}" -d "${GPT_REQ/gpt-4o-mini/azure/gpt-4o}" "${TM}/v1/chat/completions"
CAROL=(-H "Authorization: Bearer gw_carolsmokekey" -H "Content-Type: application/json")
GPT_STREAM='{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}'
check "a model without a price -> 403"  403 "${CAROL[@]}" -d "$MOCK_REQ" "${TM}/v1/chat/completions"
check "within the budget -> 200"        200 "${CAROL[@]}" -d "$GPT_REQ" "${TM}/v1/chat/completions"
absent "a stream hides the token count" '"usage"' "${CAROL[@]}" -d "$GPT_STREAM" "${TM}/v1/chat/completions"
check "past the budget -> 429"          429 "${CAROL[@]}" -d "$GPT_REQ" "${TM}/v1/chat/completions"
contains "the cost, streamed or not" 'llmgw_budget_spent_usd{team="intern"} 1.3' "${TM}/metrics"
DORA=(-H "Authorization: Bearer gw_dorasmokekey" -H "Content-Type: application/json")
PERSONAL='"messages":[{"role":"user","content":"mail ana@example.com"}]}'
contains "the client reads its own data"  "mail ana@example.com" "${DORA[@]}" -d "{\"model\":\"gpt-4o-mini\",$PERSONAL" "${TM}/v1/chat/completions"
contains "also in a stream"               "ana@example.com" "${DORA[@]}" -d "{\"model\":\"gpt-4o-mini\",\"stream\":true,$PERSONAL" "${TM}/v1/chat/completions"
contains "and what was hidden is counted" 'llmgw_masked_values_total{kind="email",team="support"} 2' "${TM}/metrics"
contains "the cost by model" 'llmgw_cost_usd_total{model="gpt-4o-mini",team="intern"} 1.3' "${TM}/metrics"
kill "$TM_PID" 2>/dev/null; wait "$TM_PID" 2>/dev/null
contains "the audit log has who paid" '"caller":"carol","team":"intern","model":"gpt-4o-mini","status":200,"outcome":"ok"' "file://$AUDIT"
contains "and who was refused" '"caller":"alice","team":"payments","model":"gpt-4o-mini","refused":"model","status":403' "file://$AUDIT"
absent   "and not what was said" 'ana@example.com' "file://$AUDIT"
rm -f "$POLICY" "$AUDIT"

echo
if [ "$fail" -eq 0 ]; then
  echo "$(green "ALL GOOD")  ${pass} checks"
else
  echo "$(red "FAILURES")  ${pass} passed, ${fail} failed"
fi
echo "$(dim "logs: /tmp/smoke-gw.log  /tmp/smoke-fake.log")"
exit "$fail"
