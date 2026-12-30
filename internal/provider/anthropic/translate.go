package anthropic

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Mampiz/llm-gateway/internal/provider"
)

// This file is the anti-corruption layer: the only place where the canonical
// schema and Anthropic's wire format meet. Both functions are pure -- no
// network, no context, no state -- which is exactly why they are the easiest
// thing in the project to test and the hardest thing to get right.

// Roles as they arrive in the canonical schema. They overlap with Anthropic's
// for user and assistant, but the two vocabularies are distinct: "system" and
// "tool" exist on this side and have no equivalent on the other. Naming both
// keeps the translation explicit even where the strings happen to match.
const (
	canonRoleSystem    = "system"
	canonRoleUser      = "user"
	canonRoleAssistant = "assistant"
	canonRoleTool      = "tool"
)

// toAnthropic converts a canonical request into an Anthropic one.
//
// defaultMaxTokens is used when the caller did not ask for a limit, because
// Anthropic requires the field on every request and refusing the call would
// leak that vendor quirk to our clients.
func toAnthropic(req provider.ChatRequest, defaultMaxTokens int) (apiRequest, error) {

	out := apiRequest{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		MaxTokens:   defaultMaxTokens,
	}
	if req.MaxTokens != nil {
		out.MaxTokens = *req.MaxTokens
	}

	var systemParts []string

	for _, msg := range req.Messages {
		switch msg.Role {
		case canonRoleSystem:
			systemParts = append(systemParts, msg.Content)

		case canonRoleUser:
			out.Messages = append(out.Messages, apiMessage{Role: roleUser, Content: msg.Content})

		case canonRoleAssistant:
			content, err := assistantContent(msg)
			if err != nil {
				return apiRequest{}, err
			}
			out.Messages = append(out.Messages, apiMessage{Role: roleAssistant, Content: content})

		case canonRoleTool:
			if msg.ToolCallID == "" {
				return apiRequest{}, errors.New("a tool message needs a tool_call_id")
			}
			result := apiToolResult{Type: blockTypeToolResult, ToolUseID: msg.ToolCallID, Content: msg.Content}
			// The canonical schema has one message per result. Here all the
			// results of a turn must come together, in one user message.
			if last := len(out.Messages) - 1; last >= 0 {
				if results, ok := out.Messages[last].Content.([]apiToolResult); ok {
					out.Messages[last].Content = append(results, result)
					continue
				}
			}
			out.Messages = append(out.Messages, apiMessage{Role: roleUser, Content: []apiToolResult{result}})

		default:
			return apiRequest{}, fmt.Errorf("role %q has no equivalent in the Messages API", msg.Role)
		}
	}

	out.System = strings.Join(systemParts, "\n\n")

	if len(out.Messages) == 0 {
		return apiRequest{}, errors.New("request has no messages left once system turns are hoisted")
	}

	var err error
	if out.Tools, err = toAnthropicTools(req.Tools); err != nil {
		return apiRequest{}, err
	}
	if out.ToolChoice, err = toAnthropicToolChoice(req.ToolChoice); err != nil {
		return apiRequest{}, err
	}

	return out, nil
}

// assistantContent rebuilds what the assistant said. A plain answer stays a
// plain string, and a turn that came from this vendor goes back verbatim: its
// reasoning blocks are signed, and are refused when edited or out of order.
func assistantContent(msg provider.Message) (any, error) {
	if len(msg.ProviderContent) > 0 {
		var blocks []json.RawMessage
		if err := json.Unmarshal(msg.ProviderContent, &blocks); err != nil {
			return nil, fmt.Errorf("provider_content must be a list of blocks: %w", err)
		}
		return blocks, nil
	}
	if len(msg.ToolCalls) == 0 {
		return msg.Content, nil
	}

	var blocks []apiContentBlock
	if msg.Content != "" {
		blocks = append(blocks, apiContentBlock{Type: blockTypeText, Text: msg.Content})
	}
	for _, call := range msg.ToolCalls {
		input := json.RawMessage(call.Function.Arguments)
		if len(input) == 0 {
			input = json.RawMessage("{}")
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(input, &object); err != nil || object == nil {
			return nil, fmt.Errorf("the arguments of tool call %q are not a JSON object", call.ID)
		}
		blocks = append(blocks, apiContentBlock{
			Type: blockTypeToolUse, ID: call.ID, Name: call.Function.Name, Input: input,
		})
	}
	return blocks, nil
}

func toAnthropicTools(tools []provider.Tool) ([]apiTool, error) {
	var out []apiTool
	for _, tool := range tools {
		if tool.Type != toolTypeFunction {
			return nil, fmt.Errorf("tool type %q has no equivalent in the Messages API", tool.Type)
		}
		schema := tool.Function.Parameters
		if len(schema) == 0 {
			// Optional in the canonical schema for a function without
			// parameters, and required here.
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, apiTool{
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			InputSchema: schema,
			Strict:      tool.Function.Strict,
		})
	}
	return out, nil
}

// toolTypeFunction is the only kind of tool in the canonical schema.
const toolTypeFunction = "function"

func toAnthropicToolChoice(raw json.RawMessage) (*apiToolChoice, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil //nolint:nilnil // No choice is a valid choice.
	}

	var word string
	if json.Unmarshal(raw, &word) == nil {
		switch word {
		case "auto", "none":
			return &apiToolChoice{Type: word}, nil
		case "required":
			return &apiToolChoice{Type: "any"}, nil
		}
		return nil, fmt.Errorf("tool_choice %q is not one of auto, none, required", word)
	}

	var named struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &named); err != nil || named.Function.Name == "" {
		return nil, errors.New("tool_choice must be a word or name a function")
	}
	return &apiToolChoice{Type: "tool", Name: named.Function.Name}, nil
}

// fromAnthropic converts an Anthropic response into a canonical one.
func fromAnthropic(resp apiResponse) (*provider.ChatResponse, error) {

	var tmpChoice provider.Choice

	out := &provider.ChatResponse{
		ID:      resp.ID,
		Model:   resp.Model,
		Created: time.Now().Unix(),
		Object:  "chat.completion",
	}

	tmpChoice.Index = 0
	tmpChoice.Message.Role = canonRoleAssistant
	out.Usage.CompletionTokens = resp.Usage.OutputTokens
	out.Usage.PromptTokens = resp.Usage.InputTokens
	out.Usage.TotalTokens = resp.Usage.InputTokens + resp.Usage.OutputTokens

	for _, msg := range resp.Content {
		switch msg.Type {
		case blockTypeText:
			tmpChoice.Message.Content += msg.Text
		case blockTypeToolUse:
			// Without an id the caller could not answer it.
			if msg.ID == "" || msg.Name == "" {
				continue
			}
			tmpChoice.Message.ToolCalls = append(tmpChoice.Message.ToolCalls, provider.ToolCall{
				ID:       msg.ID,
				Type:     toolTypeFunction,
				Function: provider.FunctionCall{Name: msg.Name, Arguments: string(msg.Input)},
			})
		}
	}

	// Neither text nor a call covers both a missing content array and an array
	// of blocks that nobody downstream could use.
	if tmpChoice.Message.Content == "" && len(tmpChoice.Message.ToolCalls) == 0 {
		return nil, errors.New("response carries neither text nor tool calls")
	}
	if len(tmpChoice.Message.ToolCalls) > 0 {
		// The caller answers the calls and sends this turn back. See
		// provider.Message.ProviderContent.
		tmpChoice.Message.ProviderContent = resp.rawContent
	}

	tmpChoice.FinishReason = mapStopReason(resp.StopReason)

	out.Choices = append(out.Choices, tmpChoice)

	return out, nil

}

// mapStopReason translates this vendor's stop reason vocabulary into the
// canonical one. It is shared by the buffered and the streaming paths, which
// receive the same values through different events.
//
// Unknown values pass through untouched: a reason we do not recognise is more
// informative than an empty string, and claiming a truncated answer stopped
// normally would be a lie.
func mapStopReason(reason string) string {
	switch reason {
	case stopEndTurn, stopStopSequence:
		return "stop"
	case stopMaxTokens:
		return "length"
	case stopToolUse:
		return "tool_calls"
	default:
		return reason
	}
}
