package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mampiz/llm-gateway/internal/provider"
)

func TestMarshal_KeepsAnotherVendorsWordsOut(t *testing.T) {
	req := sampleRequest()
	req.Tools = []provider.Tool{{Type: "function", Function: provider.ToolDefinition{Name: "logs"}}}
	req.Messages = append(req.Messages, provider.Message{
		Role:            "assistant",
		ToolCalls:       []provider.ToolCall{{ID: "a", Type: "function"}},
		ProviderContent: json.RawMessage(`[{"type":"thinking"}]`),
	})

	raw, err := marshalWithExtra(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "provider_content") {
		t.Errorf("sent a field that this vendor rejects: %s", raw)
	}
	for _, want := range []string{`"tools":[{"type":"function","function":{"name":"logs"}}]`, `"tool_calls":[{"id":"a"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s is missing in %s", want, raw)
		}
	}
	// A fallback to Anthropic would still need it.
	if req.Messages[1].ProviderContent == nil {
		t.Error("the caller's request was changed")
	}
}

func TestChatStream_ToolCallDeltas(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		streamHeaders(w)
		sse(t, w, `{"id":"x","choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"logs","arguments":""}}]}}]}`)
		sse(t, w, `{"id":"x","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`)
		sse(t, w, chunkJSON("", "tool_calls"))
		sse(t, w, "[DONE]")
	}))
	t.Cleanup(srv.Close)

	s, err := New("sk-test-key", srv.URL, srv.Client()).ChatStream(context.Background(), sampleRequest())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	var name, arguments, finish string
	for s.Next() {
		for _, d := range s.Current().ToolCalls {
			name += d.Function.Name
			arguments += d.Function.Arguments
		}
		finish += s.Current().FinishReason
	}
	if s.Err() != nil || name != "logs" || arguments != "{}" || finish != "tool_calls" {
		t.Errorf("name %q, arguments %q, finish %q, err %v", name, arguments, finish, s.Err())
	}
}
