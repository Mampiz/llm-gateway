package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Mampiz/llm-gateway/internal/provider"
)

const scope = "https://ai.azure.com/.default"

var question = provider.ChatRequest{
	Model:    "azure/my-deployment",
	Messages: []provider.Message{{Role: "user", Content: "hi"}},
}

// resource answers as Azure does, with the fields that OpenAI does not have.
func resource(t *testing.T, check func(r *http.Request, body map[string]any)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/openai/v1/chat/completions" || r.URL.RawQuery != "" {
			t.Errorf("asked %s", r.URL)
		}
		check(r, body)
		if body["stream"] == true {
			_, _ = io.WriteString(w, `data: {"choices":[],"prompt_filter_results":[{"prompt_index":0,"content_filter_results":{}}]}

data: {"id":"x","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hello"},"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}}}]}

data: {"id":"x","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"x","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},
			"finish_reason":"stop","content_filter_results":{}}],"prompt_filter_results":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestClient(t *testing.T) {
	for _, suffix := range []string{"", "/", "/openai/v1/"} {
		url := resource(t, func(r *http.Request, body map[string]any) {
			if got := r.Header.Get("api-key"); got != "secret" {
				t.Errorf("api-key = %q", got)
			}
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("Authorization = %q", got)
			}
			if body["model"] != "my-deployment" {
				t.Errorf("model = %v", body["model"])
			}
		})
		c, err := New(url+suffix, Key("secret"), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Chat(context.Background(), question)
		if err != nil || resp.Choices[0].Message.Content != "hello" {
			t.Fatalf("%+v, %v", resp, err)
		}

		s, err := c.ChatStream(context.Background(), question)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for s.Next() {
			text.WriteString(s.Current().Content)
		}
		if s.Err() != nil || text.String() != "hello" {
			t.Errorf("stream = %q, %v", text.String(), s.Err())
		}
		_ = s.Close()
	}
}

func TestNew_RefusesWhatIsNotAnEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "my-resource", "my-resource.openai.azure.com", "ftp://x"} {
		if _, err := New(endpoint, Key("k"), nil); err == nil {
			t.Errorf("New(%q) did not fail", endpoint)
		}
	}
}

// entra is the token endpoint. It accepts one assertion, and its tokens last for
// the given seconds.
func entra(t *testing.T, seconds int) (*Identity, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := asked.Add(1)
		if r.URL.Path != "/tenant/oauth2/v2.0/token" {
			t.Errorf("asked %s", r.URL)
		}
		if r.FormValue("client_assertion") != "from-kubernetes" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"AADSTS700212: no matching federated identity"}`)
			return
		}
		for field, want := range map[string]string{
			"grant_type":            "client_credentials",
			"client_id":             "client",
			"scope":                 scope,
			"client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
		} {
			if got := r.FormValue(field); got != want {
				t.Errorf("%s = %q, want %q", field, got, want)
			}
		}
		_, _ = fmt.Fprintf(w, `{"token_type":"Bearer","expires_in":%d,"access_token":"token-%d"}`, seconds, n)
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("from-kubernetes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Identity{
		Authority: srv.URL + "/", Tenant: "tenant", ClientID: "client",
		TokenFile: file, Scope: scope, HTTP: srv.Client(),
	}, &asked
}

func TestIdentity_OneTokenForManyRequests(t *testing.T) {
	id, asked := entra(t, 3600)
	url := resource(t, func(r *http.Request, _ map[string]any) {
		if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Errorf("Authorization = %q", got)
		}
	})
	c, err := New(url, id.Authorize, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := c.Chat(context.Background(), question); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if asked.Load() != 1 {
		t.Errorf("asked for %d tokens, want 1", asked.Load())
	}
}

func TestIdentity_RenewsWhatExpires(t *testing.T) {
	id, _ := entra(t, 0)
	for _, want := range []string{"token-1", "token-2"} {
		if got, err := id.get(context.Background()); err != nil || got != want {
			t.Errorf("token = %q, %v, want %q", got, err, want)
		}
	}
}

// Without a token the provider is out of reach, which is what makes the gateway
// go to the next one.
func TestIdentity_AFailureCanFallBack(t *testing.T) {
	id, _ := entra(t, 3600)
	if err := os.WriteFile(id.TokenFile, []byte("of-another-pod"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(resource(t, func(*http.Request, map[string]any) { t.Error("asked without a token") }), id.Authorize, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Chat(context.Background(), question)
	var pErr *provider.Error
	if !errors.As(err, &pErr) || !pErr.Retryable() || !strings.Contains(err.Error(), "AADSTS700212") {
		t.Errorf("error = %v", err)
	}
	if strings.Contains(err.Error(), "of-another-pod") {
		t.Errorf("the error quotes the token of the pod: %v", err)
	}
}
