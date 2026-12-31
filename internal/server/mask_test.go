package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mampiz/llm-gateway/internal/cache"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// echo is a vendor that repeats what it reads and calls a tool with it. It keeps
// all that it was sent.
type echo struct {
	saw   []string
	cut   int  // the size of the pieces of a stream
	quiet bool // ends a stream without a reason
}

func (*echo) Name() string { return "vendor" }

func (e *echo) read(req provider.ChatRequest) string {
	raw, _ := json.Marshal(req)
	extra, _ := json.Marshal(req.Extra)
	e.saw = append(e.saw, string(raw)+string(extra))
	return req.Messages[len(req.Messages)-1].Content
}

func arguments(text string) string { return fmt.Sprintf(`{"text":%q}`, text) }

func (e *echo) Chat(_ context.Context, req provider.ChatRequest) (*provider.ChatResponse, error) {
	text := e.read(req)
	return &provider.ChatResponse{Choices: []provider.Choice{{Message: provider.Message{
		Content:   text,
		ToolCalls: []provider.ToolCall{{ID: "1", Function: provider.FunctionCall{Name: "f", Arguments: arguments(text)}}},
	}}}}, nil
}

func (e *echo) ChatStream(_ context.Context, req provider.ChatRequest) (provider.Stream, error) {
	text := e.read(req)
	args := arguments(text)
	var chunks []provider.Chunk
	for text != "" || args != "" {
		n, m := min(e.cut, len(text)), min(e.cut, len(args))
		chunks = append(chunks, provider.Chunk{
			Content:   text[:n],
			ToolCalls: []provider.ToolCallDelta{{Function: provider.FunctionCallDelta{Arguments: args[:m]}}},
		})
		text, args = text[n:], args[m:]
	}
	if !e.quiet {
		chunks = append(chunks, provider.Chunk{FinishReason: "stop"})
	}
	return &listStream{chunks: chunks}, nil
}

const personal = "Write to ana@example.com about ES91 2100 0418 4502 0005 1332, not [EMAIL_"

func send(h http.Handler, stream bool, content string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{
		"model": "small-1", "stream": stream, "user": "ana@example.com",
		"messages": []map[string]any{
			{"role": "assistant", "content": "", "tool_calls": []map[string]any{
				{"id": "0", "type": "function", "function": map[string]any{"name": "f", "arguments": `{"card":4111111111111111}`}},
			}},
			{"role": "user", "content": content},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer gw_dora_secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func (e *echo) check(t *testing.T) {
	t.Helper()
	for _, saw := range e.saw {
		for _, value := range []string{"ana@", "ES91", "4111"} {
			if strings.Contains(saw, value) {
				t.Errorf("the vendor saw %q in %s", value, saw)
			}
		}
		if !strings.Contains(saw, "[EMAIL_1]") || !strings.Contains(saw, "[IBAN_1]") || !strings.Contains(saw, "[CARD_1]") {
			t.Errorf("the vendor saw no placeholders: %s", saw)
		}
	}
}

func TestMask_TheVendorNeverSeesIt(t *testing.T) {
	vendor := &echo{}
	rec := send(withTeams(t, vendor, nil, nil), false, personal)
	vendor.check(t)

	var resp provider.ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if got := resp.Choices[0].Message.Content; got != personal {
		t.Errorf("the client reads %q", got)
	}
	if got := resp.Choices[0].Message.ToolCalls[0].Function.Arguments; got != arguments(personal) {
		t.Errorf("the tool gets %s", got)
	}
}

func TestMask_Streamed(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		for _, cut := range []int{1, 3, 7, 1000} {
			vendor := &echo{cut: cut, quiet: quiet}
			rec := send(withTeams(t, vendor, nil, nil), true, personal)
			vendor.check(t)

			var text, args strings.Builder
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				var frame streamFrame
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &frame) != nil || len(frame.Choices) == 0 {
					continue
				}
				text.WriteString(frame.Choices[0].Delta.Content)
				for _, call := range frame.Choices[0].Delta.ToolCalls {
					args.WriteString(call.Function.Arguments)
				}
			}
			if text.String() != personal {
				t.Errorf("cut=%d quiet=%v: the client reads %q", cut, quiet, text.String())
			}
			if args.String() != arguments(personal) {
				t.Errorf("cut=%d quiet=%v: the tool gets %s", cut, quiet, args.String())
			}
		}
	}
}

// Two people ask the same about themselves. The vendor answers once, and each of
// them reads their own data.
func TestMask_ACachedAnswerFitsWhoeverAsks(t *testing.T) {
	vendor := &echo{}
	h := withTeams(t, vendor, nil, cache.NewMemory(10))
	for _, who := range []string{"ana@example.com", "luis@example.com", "ana@example.com"} {
		rec := send(h, false, "I am "+who+" ES9121000418450200051332")
		if !strings.Contains(rec.Body.String(), "I am "+who) {
			t.Errorf("%s reads %s", who, rec.Body)
		}
	}
	// The field "user" says ana every time, so luis is a different question.
	if len(vendor.saw) != 2 {
		t.Errorf("the vendor was asked %d times, want 2", len(vendor.saw))
	}
}
