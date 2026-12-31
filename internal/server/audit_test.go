package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Mampiz/llm-gateway/internal/audit"
	"github.com/Mampiz/llm-gateway/internal/auth"
	"github.com/Mampiz/llm-gateway/internal/cache"
	"github.com/Mampiz/llm-gateway/internal/metrics"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// auditedTeams is the gateway of withTeams with an audit log.
func auditedTeams(t *testing.T, p provider.Provider, out io.Writer) http.Handler {
	t.Helper()
	s := teamServer(t, p, map[string][]string{"small-1": {"small-2"}}, cache.NewMemory(10))
	return s.WithAudit(audit.New(out)).Handler()
}

// lines decodes what was written, and checks that it is one record per line.
func lines(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("%v in %q", err, line)
		}
		records = append(records, rec)
	}
	return records
}

func TestAudit_SaysWhoWhatAndHowMuch(t *testing.T) {
	var out bytes.Buffer
	h := auditedTeams(t, &asked{name: "vendor", broken: "small-1", usage: sixtyCents}, &out)
	ask(h, "carol", "small-1", false) // answered by the fallback
	ask(h, "carol", "small-1", false) // from the cache
	ask(h, "alice", "big-1", false)
	ask(h, "nobody", "small-2", false)
	ask(h, "carol", "small-2", false)
	ask(h, "carol", "small-3", false) // 1.20 of 1 USD spent

	want := []map[string]any{
		{
			"caller": "carol", "team": "intern", "model": "small-1", "served_model": "small-2", "provider": "vendor",
			"status": 200.0, "outcome": "ok", "prompt_tokens": 100.0, "completion_tokens": 50.0, "cost_usd": 0.6,
		},
		{"caller": "carol", "team": "intern", "model": "small-1", "status": 200.0, "outcome": "cache_hit", "provider": "cache"},
		{"caller": "alice", "team": "payments", "model": "big-1", "status": 403.0, "refused": "model"},
		{"status": 401.0, "refused": "key"},
		{
			"caller": "carol", "team": "intern", "model": "small-2", "served_model": "small-2", "provider": "vendor",
			"status": 200.0, "outcome": "ok", "prompt_tokens": 100.0, "completion_tokens": 50.0, "cost_usd": 0.6,
		},
		{"caller": "carol", "team": "intern", "model": "small-3", "status": 429.0, "refused": "budget"},
	}
	got := lines(t, &out)
	if len(got) != len(want) {
		t.Fatalf("%d records, want %d:\n%s", len(got), len(want), out.String())
	}
	for i := range want {
		// These are in all of them, and change every time.
		for _, field := range []string{"type", "time", "request_id", "remote", "duration_ms"} {
			if _, ok := got[i][field]; !ok {
				t.Errorf("record %d has no %s", i, field)
			}
			delete(got[i], field)
		}
		a, _ := json.Marshal(got[i])
		b, _ := json.Marshal(want[i])
		if !bytes.Equal(a, b) {
			t.Errorf("record %d\n got %s\nwant %s", i, a, b)
		}
	}
}

func TestAudit_NeverSaysWhatWasSaid(t *testing.T) {
	for _, stream := range []bool{false, true} {
		var out bytes.Buffer
		send(auditedTeams(t, &echo{cut: 5}, &out), stream, "The secret plan of ana@example.com ES9121000418450200051332")
		for _, word := range []string{"secret", "plan", "ana@", "ES91", "4111"} {
			if strings.Contains(out.String(), word) {
				t.Errorf("stream=%v: %q is in the log: %s", stream, word, out.String())
			}
		}
		rec := lines(t, &out)[0]
		masked, _ := json.Marshal(rec["masked"])
		if string(masked) != `{"card":1,"email":1,"iban":1}` {
			t.Errorf("stream=%v: masked = %s", stream, masked)
		}
		if stream && (rec["stream"] != true || rec["estimated"] != true) {
			t.Errorf("a stream without a token count: %v", rec)
		}
		if !stream && !strings.Contains(out.String(), `"tools":["f"]`) {
			t.Errorf("the tool is missing: %s", out.String())
		}
	}
}

func TestAudit_RecordsAPanic(t *testing.T) {
	var out bytes.Buffer
	keys, err := auth.NewStaticStore("alice:gw_alice_secret")
	if err != nil {
		t.Fatal(err)
	}
	reg := provider.NewRegistry()
	reg.Register(panics{})
	_ = reg.SetDefault("panics")
	h := New(reg, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, "test").
		WithAuth(keys).WithAudit(audit.New(&out)).Handler()
	if rec := ask(h, "alice", "x", false); rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d", rec.Code)
	}
	if rec := lines(t, &out)[0]; rec["status"] != 500.0 || rec["caller"] != "alice" {
		t.Errorf("record = %v", rec)
	}
}

type panics struct{}

func (panics) Name() string { return "panics" }
func (panics) Chat(context.Context, provider.ChatRequest) (*provider.ChatResponse, error) {
	panic("on purpose")
}
func (panics) ChatStream(context.Context, provider.ChatRequest) (provider.Stream, error) {
	panic("on purpose")
}

type brokenDisk struct{}

func (brokenDisk) Write([]byte) (int, error) { return 0, errors.New("no space left") }

// The log is there to help, so it does not take the service down with it. It has
// to be heard, though.
func TestAudit_AFullDiskIsCountedAndAnswersGoOn(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := teamServer(t, &asked{name: "vendor"}, nil, nil).
		WithAudit(audit.New(brokenDisk{})).
		WithMetrics(metrics.New(reg), promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	if rec := ask(s.Handler(), "alice", "small-1", false); rec.Code != http.StatusOK {
		t.Errorf("status = %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "llmgw_audit_failures_total 1") {
		t.Errorf("nobody would notice")
	}
}
