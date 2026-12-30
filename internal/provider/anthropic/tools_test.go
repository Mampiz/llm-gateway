package anthropic

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/Mampiz/llm-gateway/internal/provider"
)

func jsonEqual(t *testing.T, got any, want string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("got  %s\nwant %s", raw, want)
	}
}

func canonical(t *testing.T, body string) provider.ChatRequest {
	t.Helper()
	var req provider.ChatRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestToAnthropic_ToolLoop(t *testing.T) {
	got, err := toAnthropic(canonical(t, `{
		"model": "m",
		"messages": [
			{"role": "user", "content": "why is it down?"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "a", "type": "function", "function": {"name": "logs", "arguments": "{\"pod\":\"web\"}"}},
				{"id": "b", "type": "function", "function": {"name": "events", "arguments": ""}}
			]},
			{"role": "tool", "tool_call_id": "a", "content": "fatal"},
			{"role": "tool", "tool_call_id": "b", "content": ""},
			{"role": "user", "content": "and?"}
		],
		"tools": [
			{"type": "function", "function": {"name": "logs", "description": "d", "strict": true, "parameters": {"type": "object", "properties": {"pod": {"type": "string"}}}}},
			{"type": "function", "function": {"name": "events"}}
		],
		"tool_choice": {"type": "function", "function": {"name": "logs"}}
	}`), 100)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, got, `{
		"model": "m",
		"max_tokens": 100,
		"messages": [
			{"role": "user", "content": "why is it down?"},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "a", "name": "logs", "input": {"pod": "web"}},
				{"type": "tool_use", "id": "b", "name": "events", "input": {}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "a", "content": "fatal"},
				{"type": "tool_result", "tool_use_id": "b", "content": ""}
			]},
			{"role": "user", "content": "and?"}
		],
		"tools": [
			{"name": "logs", "description": "d", "strict": true, "input_schema": {"type": "object", "properties": {"pod": {"type": "string"}}}},
			{"name": "events", "input_schema": {"type": "object"}}
		],
		"tool_choice": {"type": "tool", "name": "logs"}
	}`)
}

func TestToAnthropic_ToolChoiceWords(t *testing.T) {
	for word, want := range map[string]string{"auto": "auto", "none": "none", "required": "any"} {
		got, err := toAnthropicToolChoice(json.RawMessage(`"` + word + `"`))
		if err != nil || got.Type != want {
			t.Errorf("tool_choice %q = %+v, %v; want %q", word, got, err, want)
		}
	}
}

// The reasoning is signed and refused when it is edited, dropped in part or out
// of order. The caller only has to send back the message it received.
func TestToolTurnGoesBackVerbatim(t *testing.T) {
	const content = `[
		{"type": "thinking", "thinking": "", "signature": "c2ln"},
		{"type": "text", "text": "Let me look."},
		{"type": "tool_use", "id": "a", "name": "logs", "input": {"pod": "web"}, "from_the_future": 1},
		{"type": "thinking", "thinking": "", "signature": "bW9yZQ=="},
		{"type": "tool_use", "id": "b", "name": "events", "input": {}}
	]`
	var resp apiResponse
	if err := json.Unmarshal([]byte(`{"id": "x", "model": "m", "stop_reason": "tool_use", "content": `+content+`}`), &resp); err != nil {
		t.Fatal(err)
	}
	answer, err := fromAnthropic(resp)
	if err != nil {
		t.Fatal(err)
	}
	choice := answer.Choices[0]
	if choice.FinishReason != "tool_calls" || choice.Message.Content != "Let me look." {
		t.Errorf("choice = %+v", choice)
	}
	jsonEqual(t, choice.Message.ToolCalls, `[
		{"id": "a", "type": "function", "function": {"name": "logs", "arguments": "{\"pod\": \"web\"}"}},
		{"id": "b", "type": "function", "function": {"name": "events", "arguments": "{}"}}
	]`)

	// Through the caller and back, as JSON.
	raw, err := json.Marshal(choice.Message)
	if err != nil {
		t.Fatal(err)
	}
	var returned provider.Message
	if err := json.Unmarshal(raw, &returned); err != nil {
		t.Fatal(err)
	}
	next, err := toAnthropic(provider.ChatRequest{Messages: []provider.Message{returned}}, 1)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, next.Messages[0].Content, content)
}

func TestFromAnthropic_PlainTextHasNoProviderContent(t *testing.T) {
	var resp apiResponse
	if err := json.Unmarshal([]byte(`{"content": [{"type": "text", "text": "hi"}]}`), &resp); err != nil {
		t.Fatal(err)
	}
	got, err := fromAnthropic(resp)
	if err != nil {
		t.Fatal(err)
	}
	if got.Choices[0].Message.ProviderContent != nil {
		t.Error("a plain answer grew a field that OpenAI clients do not expect")
	}
}

func TestStream_ToolCalls(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"x","model":"m"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"s"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"logs","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"pod\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"web\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"b","name":"events","input":{}}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`,
	}
	wire := "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
	s := &stream{
		ctx: context.Background(), body: io.NopCloser(strings.NewReader("")),
		scanner: bufio.NewScanner(strings.NewReader(wire)),
	}

	// Put together the way a client does it.
	calls := map[int]*provider.ToolCall{}
	finish := ""
	for s.Next() {
		chunk := s.Current()
		for _, d := range chunk.ToolCalls {
			if d.ID != "" {
				calls[d.Index] = &provider.ToolCall{ID: d.ID, Type: d.Type}
			}
			calls[d.Index].Function.Name += d.Function.Name
			calls[d.Index].Function.Arguments += d.Function.Arguments
		}
		finish += chunk.FinishReason
	}
	if s.Err() != nil {
		t.Fatal(s.Err())
	}
	jsonEqual(t, []any{calls[0], calls[1]}, `[
		{"id": "a", "type": "function", "function": {"name": "logs", "arguments": "{\"pod\":\"web\"}"}},
		{"id": "b", "type": "function", "function": {"name": "events", "arguments": "{}"}}
	]`)
	if len(calls) != 2 || finish != "tool_calls" {
		t.Errorf("calls = %d, finish = %q", len(calls), finish)
	}
}
