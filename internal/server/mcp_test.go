package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mampiz/llm-gateway/internal/audit"
	"github.com/Mampiz/llm-gateway/internal/auth"
	"github.com/Mampiz/llm-gateway/internal/budget"
	"github.com/Mampiz/llm-gateway/internal/policy"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// toolServer is an MCP server that remembers what it got.
type toolServer struct {
	mu     sync.Mutex
	got    []*http.Request
	bodies []string
	answer http.HandlerFunc
}

func (f *toolServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.got, f.bodies = append(f.got, r), append(f.bodies, string(raw))
	f.mu.Unlock()
	if f.answer != nil {
		f.answer(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(string(raw), `"tools/list"`) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"get_order"},{"name":"refund"}]}}`)
		return
	}
	w.Header().Set("Mcp-Session-Id", "s-1")
	w.Header().Set("X-Internal", "secret")
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
}

// requests is how many it got.
func (f *toolServer) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got)
}

// withTools is a gateway where alice may only use shop/get_*, bob every tool of
// every server, and carol none.
func withTools(t *testing.T, f *toolServer) (*Server, *bytes.Buffer) {
	t.Helper()
	upstream := httptest.NewServer(f)
	t.Cleanup(upstream.Close)
	t.Setenv("SHOP_TOKEN", "the-token-of-the-gateway")
	keys, err := auth.NewStaticStore("alice:gw_alice_secret,bob:gw_bob_secret,carol:gw_carol_secret")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "policy.yaml")
	rules := fmt.Sprintf(`
teams:
  support: {keys: [alice], tools: ["shop/get_*"]}
  admins: {keys: [bob], tools: ["*/*"]}
  writers: {keys: [carol], models: ["*"]}
mcp:
  shop: {url: %q, token_env: SHOP_TOKEN}
  bank: {url: %q}
`, upstream.URL+"/mcp", upstream.URL+"/bank")
	if err := os.WriteFile(file, []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := policy.Load(file, keys.Names())
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := New(provider.NewRegistry(), slog.New(slog.DiscardHandler), 2*time.Second, "test").WithAuth(keys).WithPolicy(p, budget.NewMemory()).WithAudit(audit.New(&log))
	return s, &log
}

func sendMCP(s *Server, method, who, server, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/mcp/"+server, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer gw_"+who+"_secret")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func callTool(tool string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":{"card":"4111"}}}`
}

func TestMCPTools(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for name, tc := range map[string]struct {
		who, server, body string
		headers           []string
		status            int
		says              string
		passes            bool
	}{
		"an allowed tool":            {"alice", "shop", callTool("get_order"), nil, 200, `"result"`, true},
		"another tool":               {"alice", "shop", callTool("refund"), nil, 200, `-32602`, false},
		"everything for an admin":    {"bob", "bank", callTool("refund"), nil, 200, `"result"`, true},
		"a server of others":         {"alice", "bank", callTool("get_order"), nil, 404, "no MCP server", false},
		"no tools":                   {"carol", "shop", ping, nil, 404, "no MCP server", false},
		"a server that is not there": {"bob", "nope", ping, nil, 404, "no MCP server", false},
		"a wrong key":                {"eve", "shop", ping, nil, 401, "", false},
		"resources":                  {"bob", "shop", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"file:///etc/passwd"}}`, nil, 404, `-32601`, false},
		"a batch":                    {"bob", "shop", "[" + ping + "]", nil, 400, "batch", false},
		"two names, the last counts": {"alice", "shop", strings.Replace(callTool("get_order"), `"name"`, `"name":"refund","name"`, 1), nil, 200, `"result"`, true},
		"two names, the other way":   {"alice", "shop", strings.Replace(callTool("get_order"), `"arguments"`, `"name":"refund","arguments"`, 1), nil, 200, `-32602`, false},
		"a name in capitals":         {"alice", "shop", strings.Replace(callTool("get_order"), `"arguments"`, `"Name":"refund","arguments"`, 1), nil, 400, "Name", false},
		"a header that lies":         {"bob", "shop", callTool("get_order"), []string{"Mcp-Name", "refund"}, 400, "-32020", false},
		"a web page":                 {"bob", "shop", ping, []string{"Origin", "https://evil.example"}, 403, "", false},
		"too big":                    {"bob", "shop", callTool(strings.Repeat("x", maxRequestBody)), nil, 413, "", false},
	} {
		f := &toolServer{}
		s, _ := withTools(t, f)
		w := sendMCP(s, "POST", tc.who, tc.server, tc.body, tc.headers...)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.says) || (len(f.got) == 1) != tc.passes {
			t.Errorf("%s: %d %s, and the server got %d", name, w.Code, w.Body, len(f.got))
		}
		if len(f.bodies) == 1 && strings.Contains(f.bodies[0], "refund") && tc.who == "alice" {
			t.Errorf("%s: the server reads %s", name, f.bodies[0])
		}
		if name != "a wrong key" && !json.Valid(w.Body.Bytes()) {
			t.Errorf("%s: %q is not JSON", name, w.Body)
		}
	}
}

// Each side only learns what it needs of the other.
func TestMCPKeepsSecretsApart(t *testing.T) {
	f := &toolServer{}
	s, log := withTools(t, f)
	w := sendMCP(s, "POST", "alice", "shop", callTool("get_order"), "Cookie", "c=1", "Mcp-Param-Region", "eu", "X-Forwarded-For", "10.0.0.1")
	got := f.got[0].Header
	if got.Get("Authorization") != "Bearer the-token-of-the-gateway" || got.Get("Cookie") != "" || got.Get("X-Forwarded-For") != "" || got.Get("Mcp-Param-Region") != "eu" {
		t.Errorf("the server got %v", got)
	}
	if w.Header().Get("X-Internal") != "" {
		t.Errorf("the client got %v", w.Header())
	}
	var rec audit.Record
	if err := json.Unmarshal(log.Bytes(), &rec); err != nil || rec.MCPServer != "shop" || rec.MCPMethod != "tools/call" || rec.Tool != "get_order" || rec.Team != "support" || rec.Outcome != "ok" {
		t.Errorf("%s %v", log, err)
	}
	if strings.Contains(log.String(), "4111") {
		t.Errorf("the arguments are in the audit log: %s", log)
	}
	log.Reset()
	sendMCP(s, "POST", "alice", "shop", callTool("refund"))
	if !strings.Contains(log.String(), `"refused":"tool"`) {
		t.Errorf("%s", log)
	}
}

func TestMCPList(t *testing.T) {
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	f := &toolServer{}
	s, _ := withTools(t, f)
	if got := sendMCP(s, "POST", "alice", "shop", list).Body.String(); !strings.Contains(got, "get_order") || strings.Contains(got, "refund") {
		t.Errorf("alice sees %s", got)
	}
	if got := sendMCP(s, "POST", "bob", "shop", list).Body.String(); !strings.Contains(got, "refund") {
		t.Errorf("bob sees %s", got)
	}
	f.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":1,\"result\":{\"tools\":[{\"name\":\"get_order\"},{\"name\":\"refund\"}]}}\n\n")
	}
	w := sendMCP(s, "POST", "alice", "shop", list)
	if got := w.Body.String(); w.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(got, "get_order") || strings.Contains(got, "refund") {
		t.Errorf("alice sees %s", got)
	}
	// A list that nobody can read could have anything in it.
	for _, kind := range []string{"application/json", "text/event-stream"} {
		f.answer = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", kind)
			_, _ = io.WriteString(w, "data: {\"result\":{\"tools\":\"refund\"}}\n\n")
		}
		if w := sendMCP(s, "POST", "alice", "shop", list); w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "refund") {
			t.Errorf("%s: %d %s", kind, w.Code, w.Body)
		}
	}
}

// The id of a session is only good for the key that got it, and for its server.
func TestMCPSession(t *testing.T) {
	f := &toolServer{}
	s, _ := withTools(t, f)
	start := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	session := sendMCP(s, "POST", "alice", "shop", start).Header().Get("Mcp-Session-Id")
	if session == "" || session == "s-1" {
		t.Fatalf("the session is %q", session)
	}
	for name, tc := range map[string]struct {
		method, who, server, session string
		status                       int
	}{
		"its owner":         {"POST", "alice", "shop", session, 200},
		"somebody else":     {"POST", "bob", "shop", session, 404},
		"another server":    {"POST", "bob", "bank", session, 404},
		"the one inside":    {"POST", "alice", "shop", "s-1", 404},
		"the end":           {"DELETE", "alice", "shop", session, 200},
		"the end of others": {"DELETE", "bob", "shop", session, 404},
		"the end of none":   {"DELETE", "alice", "shop", "", 400},
		"listening":         {"GET", "alice", "shop", "", 405},
	} {
		f.got = nil
		var headers []string
		if tc.session != "" {
			headers = []string{"Mcp-Session-Id", tc.session}
		}
		w := sendMCP(s, tc.method, tc.who, tc.server, ping, headers...)
		if w.Code != tc.status || (len(f.got) == 1) != (tc.status == 200) {
			t.Errorf("%s: %d, and the server got %d", name, w.Code, len(f.got))
		} else if len(f.got) == 1 && (f.got[0].Header.Get("Mcp-Session-Id") != "s-1" || f.got[0].Method != tc.method) {
			t.Errorf("%s: the server got %s %v", name, f.got[0].Method, f.got[0].Header)
		}
	}
}

func TestMCPServerThatFails(t *testing.T) {
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		status int
		says   string
	}{
		"its token is wrong": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(401)
		}, 502, "failed"},
		"it sends away": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		}, 502, "failed"},
		"a page":   {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>10.0.0.7</html>") }, 502, "failed"},
		"it hangs": {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, 504, "too long"},
		"it has an error": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"code":-32022}}`)
		}, 400, "-32022"},
		"it accepts": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202) }, 202, ""},
		"it stops halfway": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"method\":\"notifications/progress\"}\n\ndata: {")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, 200, "failed"},
	} {
		f := &toolServer{answer: tc.answer}
		s, _ := withTools(t, f)
		s.requestTimeout = 100 * time.Millisecond
		w := sendMCP(s, "POST", "bob", "shop", `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.says) || f.requests() != 1 {
			t.Errorf("%s: %d %s, %d requests", name, w.Code, w.Body, f.requests())
		}
		if strings.Contains(w.Body.String(), "10.0.0.7") || w.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("%s: the client learns too much: %v %s", name, w.Header(), w.Body)
		}
		if tc.says == "failed" && !strings.Contains(w.Body.String(), `"id":7`) {
			t.Errorf("%s: the client cannot tell what failed: %s", name, w.Body)
		}
	}
}

// An event gets to the client when it happens, and a shutdown does not wait for
// the rest.
func TestMCPStreamIsNotHeldBack(t *testing.T) {
	f := &toolServer{answer: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"method\":\"notifications/progress\"}\n\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}}
	s, _ := withTools(t, f)
	gateway := httptest.NewServer(s.Handler())
	defer gateway.Close()
	req, _ := http.NewRequest("POST", gateway.URL+"/mcp/shop", strings.NewReader(callTool("get_order")))
	req.Header.Set("Authorization", "Bearer gw_alice_secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, 20)
	if _, err := io.ReadFull(resp.Body, first); err != nil || !strings.HasPrefix(string(first), "data:") {
		t.Fatalf("%q %v", first, err)
	}
	s.Drain()
	done := make(chan string)
	go func() { rest, _ := io.ReadAll(resp.Body); done <- string(rest) }()
	select {
	case rest := <-done:
		if !strings.Contains(rest, `"error"`) {
			t.Errorf("the stream ends without saying why: %q", rest)
		}
	case <-time.After(5 * time.Second):
		t.Error("the shutdown waits for the tool")
	}
}
