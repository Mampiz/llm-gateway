package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mampiz/llm-gateway/internal/auth"
	"github.com/Mampiz/llm-gateway/internal/budget"
	"github.com/Mampiz/llm-gateway/internal/cache"
	"github.com/Mampiz/llm-gateway/internal/policy"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// asked is a provider that remembers the models it was asked for. It fails for
// the models in broken, the way an outage would.
type asked struct {
	name   string
	broken string
	models []string

	usage  provider.Usage
	chunks []provider.Chunk // what a stream brings, if any
}

func (a *asked) Name() string { return a.name }

func (a *asked) Chat(_ context.Context, req provider.ChatRequest) (*provider.ChatResponse, error) {
	a.models = append(a.models, req.Model)
	if req.Model == a.broken {
		return nil, &provider.Error{Provider: a.name, StatusCode: 503, Message: "down"}
	}
	return &provider.ChatResponse{Model: req.Model, Usage: a.usage}, nil
}

func (a *asked) ChatStream(_ context.Context, req provider.ChatRequest) (provider.Stream, error) {
	a.models = append(a.models, req.Model)
	if a.chunks != nil {
		return &listStream{chunks: a.chunks}, nil
	}
	return nil, &provider.Error{Provider: a.name, StatusCode: 503, Message: "down"}
}

// withTeams is a gateway where alice is in a team that may use small-*, and bob
// in one that may use everything.
func withTeams(t *testing.T, p provider.Provider, fallbacks map[string][]string, c cache.Cache) http.Handler {
	t.Helper()
	return teamServer(t, p, fallbacks, c).Handler()
}

func teamServer(t *testing.T, p provider.Provider, fallbacks map[string][]string, c cache.Cache) *Server {
	t.Helper()
	keys, err := auth.NewStaticStore("alice:gw_alice_secret,bob:gw_bob_secret,carol:gw_carol_secret,dora:gw_dora_secret")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "policy.yaml")
	rules := `
teams:
  payments: {keys: [alice], models: ["small-*"]}
  research: {keys: [bob], models: ["*"]}
  intern: {keys: [carol], models: ["*"], budget: {usd: 1, per: day}}
  support: {keys: [dora], models: ["*"], mask: [email, iban, card, dni]}
prices:
  "small-*": {input: 1000, output: 10000}
`
	if err := os.WriteFile(file, []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	teams, err := policy.Load(file, keys.Names())
	if err != nil {
		t.Fatal(err)
	}
	reg := provider.NewRegistry()
	reg.Register(p)
	if err := reg.SetDefault(p.Name()); err != nil {
		t.Fatal(err)
	}
	return New(reg, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, "test").
		WithAuth(keys).
		WithPolicy(teams, budget.NewMemory()).
		WithCache(c, time.Minute, "shared").
		WithFallback(fallbacks, provider.RetryPolicy{Attempts: 1}, provider.BreakerConfig{})
}

func ask(h http.Handler, who, model string, stream bool) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{
		"model": model, "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer gw_"+who+"_secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPolicy_RefusesAModelTheTeamMayNotUse(t *testing.T) {
	for _, stream := range []bool{false, true} {
		p := &asked{name: "vendor"}
		rec := ask(withTeams(t, p, nil, nil), "alice", "big-1", stream)
		if rec.Code != http.StatusForbidden {
			t.Errorf("stream=%v: status = %d, want 403", stream, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "payments") || !strings.Contains(rec.Body.String(), "big-1") {
			t.Errorf("the refusal does not say who and what: %s", rec.Body)
		}
		if len(p.models) != 0 {
			t.Errorf("the vendor was asked for %v", p.models)
		}
	}
}

func TestPolicy_AllowsTheRest(t *testing.T) {
	h := withTeams(t, &asked{name: "vendor"}, nil, nil)
	for who, model := range map[string]string{"alice": "small-1", "bob": "big-1"} {
		if rec := ask(h, who, model, false); rec.Code != http.StatusOK {
			t.Errorf("%s with %s: status = %d (%s)", who, model, rec.Code, rec.Body)
		}
	}
}

// A model that a team may not ask for must not reach it through a fallback.
func TestPolicy_HoldsForFallbacks(t *testing.T) {
	chain := map[string][]string{"small-1": {"big-1"}}
	for _, stream := range []bool{false, true} {
		p := &asked{name: "vendor", broken: "small-1"}
		h := withTeams(t, p, chain, nil)

		if rec := ask(h, "alice", "small-1", stream); rec.Code == http.StatusOK {
			t.Errorf("stream=%v: alice got an answer from a model that is not allowed", stream)
		}
		if got := strings.Join(p.models, " "); got != "small-1" {
			t.Errorf("stream=%v: models asked for alice = %q, want only small-1", stream, got)
		}
	}

	p := &asked{name: "vendor", broken: "small-1"}
	if rec := ask(withTeams(t, p, chain, nil), "bob", "small-1", false); rec.Code != http.StatusOK {
		t.Errorf("bob may use both models and got %d (%s)", rec.Code, rec.Body)
	}
}

// Nor through the cache, where a fallback of another team may have left it.
func TestPolicy_KeepsTheCacheOfEachTeam(t *testing.T) {
	p := &asked{name: "vendor", broken: "small-1"}
	h := withTeams(t, p, map[string][]string{"small-1": {"big-1"}}, cache.NewMemory(10))

	if rec := ask(h, "bob", "small-1", false); rec.Code != http.StatusOK {
		t.Fatalf("bob got %d", rec.Code)
	}
	if rec := ask(h, "bob", "small-1", false); rec.Header().Get(cacheHeader) != cacheHit {
		t.Errorf("the second answer for bob was not cached")
	}
	if rec := ask(h, "alice", "small-1", false); rec.Code == http.StatusOK {
		t.Errorf("alice got the answer of bob: %s", rec.Body)
	}
}

// listStream brings the chunks it was given.
type listStream struct {
	chunks []provider.Chunk
	next   int
}

func (l *listStream) Next() bool              { l.next++; return l.next <= len(l.chunks) }
func (l *listStream) Current() provider.Chunk { return l.chunks[l.next-1] }
func (l *listStream) Err() error              { return nil }
func (l *listStream) Close() error            { return nil }

// The budget of carol is 1 USD. With the prices of the test, 100 tokens in and
// 50 out cost 0.60.
var sixtyCents = provider.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}

func TestBudget_StopsTheTeamWhenItIsSpent(t *testing.T) {
	for name, tc := range map[string]struct {
		stream bool
		vendor asked
	}{
		"buffered": {false, asked{usage: sixtyCents}},
		"streamed": {true, asked{chunks: []provider.Chunk{{Content: "hi"}, {FinishReason: "stop"}, {Usage: &sixtyCents}}}},
		// 0.60 USD at a token every three bytes of the answer.
		"streamed, and the vendor never says what it cost": {true, asked{chunks: []provider.Chunk{{Content: strings.Repeat("a", 180)}}}},
	} {
		t.Run(name, func(t *testing.T) {
			vendor := tc.vendor
			vendor.name = "vendor"
			h := withTeams(t, &vendor, nil, nil)
			for i := range 2 {
				if rec := ask(h, "carol", "small-1", tc.stream); rec.Code != http.StatusOK {
					t.Fatalf("request %d: status = %d (%s)", i+1, rec.Code, rec.Body)
				}
			}
			rec := ask(h, "carol", "small-1", tc.stream)
			if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "insufficient_quota") {
				t.Errorf("with 1.20 of 1 USD spent: status = %d (%s)", rec.Code, rec.Body)
			}
			if got := rec.Header().Get("X-Should-Retry"); got != "false" {
				t.Errorf("X-Should-Retry = %q, and clients would insist", got)
			}
			if len(vendor.models) != 2 {
				t.Errorf("the vendor was asked %d times, want 2", len(vendor.models))
			}
			if rec := ask(h, "alice", "small-1", tc.stream); rec.Code != http.StatusOK {
				t.Errorf("another team pays for it: status = %d", rec.Code)
			}
		})
	}
}

func TestBudget_NeedsAPrice(t *testing.T) {
	p := &asked{name: "vendor", broken: "small-1"}
	h := withTeams(t, p, map[string][]string{"small-1": {"big-1"}}, nil)
	if rec := ask(h, "carol", "big-1", false); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no price") {
		t.Errorf("status = %d (%s)", rec.Code, rec.Body)
	}
	if rec := ask(h, "carol", "small-1", false); rec.Code == http.StatusOK {
		t.Error("a fallback reached a model without a price")
	}
	if rec := ask(h, "bob", "big-1", false); rec.Code != http.StatusOK {
		t.Errorf("a team without a budget does not need prices: status = %d", rec.Code)
	}
}

// The cost is the one of the model that answered.
func TestBudget_CountsTheModelOfTheFallback(t *testing.T) {
	p := &asked{name: "vendor", broken: "small-1", usage: sixtyCents}
	h := withTeams(t, p, map[string][]string{"small-1": {"small-2"}}, cache.NewMemory(10))
	for range 5 {
		// Only the first one costs money: the others come from the cache.
		if rec := ask(h, "carol", "small-1", false); rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s)", rec.Code, rec.Body)
		}
	}
	if got := strings.Join(p.models, " "); got != "small-1 small-2" {
		t.Errorf("models asked = %q", got)
	}
}

func TestStream_OnlyShowsTheUsageToWhoAsks(t *testing.T) {
	for _, asks := range []bool{false, true} {
		p := &asked{name: "vendor", chunks: []provider.Chunk{{Content: "hi"}, {FinishReason: "stop"}, {Usage: &sixtyCents}}}
		body := `{"model":"small-1","stream":true,"messages":[{"role":"user","content":"hi"}]`
		if asks {
			body += `,"stream_options":{"include_usage":true}`
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body+"}"))
		req.Header.Set("Authorization", "Bearer gw_bob_secret")
		rec := httptest.NewRecorder()
		withTeams(t, p, nil, nil).ServeHTTP(rec, req)
		if got := strings.Contains(rec.Body.String(), `"choices":[],"usage":{"prompt_tokens":100`); got != asks {
			t.Errorf("asks=%v, and the frame with the usage is there: %v\n%s", asks, got, rec.Body)
		}
	}
}
