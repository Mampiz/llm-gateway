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
}

func (a *asked) Name() string { return a.name }

func (a *asked) Chat(_ context.Context, req provider.ChatRequest) (*provider.ChatResponse, error) {
	a.models = append(a.models, req.Model)
	if req.Model == a.broken {
		return nil, &provider.Error{Provider: a.name, StatusCode: 503, Message: "down"}
	}
	return &provider.ChatResponse{Model: req.Model}, nil
}

func (a *asked) ChatStream(_ context.Context, req provider.ChatRequest) (provider.Stream, error) {
	a.models = append(a.models, req.Model)
	return nil, &provider.Error{Provider: a.name, StatusCode: 503, Message: "down"}
}

// withTeams is a gateway where alice is in a team that may use small-*, and bob
// in one that may use everything.
func withTeams(t *testing.T, p provider.Provider, fallbacks map[string][]string, c cache.Cache) http.Handler {
	t.Helper()
	keys, err := auth.NewStaticStore("alice:gw_alice_secret,bob:gw_bob_secret")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "policy.yaml")
	rules := `
teams:
  payments: {keys: [alice], models: ["small-*"]}
  research: {keys: [bob], models: ["*"]}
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
		WithPolicy(teams).
		WithCache(c, time.Minute, "shared").
		WithFallback(fallbacks, provider.RetryPolicy{Attempts: 1}, provider.BreakerConfig{}).
		Handler()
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
