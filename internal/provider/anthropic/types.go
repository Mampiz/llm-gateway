package anthropic

import "encoding/json"

// The types in this file mirror the Anthropic Messages API wire format. They
// are all unexported on purpose: Anthropic's vocabulary must never escape this
// package. Everything that leaves goes through translate.go and speaks the
// canonical provider schema instead.

// apiRequest is the body of POST /v1/messages.
//
// Two differences from the canonical schema are visible right here: System is
// a top-level field rather than a message in the list, and MaxTokens has no
// omitempty because Anthropic requires it on every call.
type apiRequest struct {
	Model       string       `json:"model"`
	MaxTokens   int          `json:"max_tokens"`
	Messages    []apiMessage `json:"messages"`
	System      string       `json:"system,omitempty"`
	Temperature *float64     `json:"temperature,omitempty"`
	Stream      bool         `json:"stream,omitempty"`

	Tools      []apiTool      `json:"tools,omitempty"`
	ToolChoice *apiToolChoice `json:"tool_choice,omitempty"`
}

// apiTool is a function definition. The schema has another name here and there
// is no "function" wrapper around it.
type apiTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
	Strict      *bool           `json:"strict,omitempty"`
}

// apiToolChoice is always an object, where the canonical schema also uses words.
type apiToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// apiMessage is one turn. Content is a string for plain text, and an array of
// blocks for the turns that a string cannot express: tool calls, tool results.
type apiMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// Roles accepted by the Messages API. Note the absence of "system" and "tool".
const (
	roleUser      = "user"
	roleAssistant = "assistant"
)

// apiResponse is the body of a successful POST /v1/messages.
//
// Content is always an array, even for a plain text answer, and its blocks are
// not necessarily all text. There is no "created" timestamp and no total token
// count: both have to be supplied by the translation.
type apiResponse struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	Role       string            `json:"role"`
	Model      string            `json:"model"`
	Content    []apiContentBlock `json:"content"`
	StopReason string            `json:"stop_reason"`
	Usage      apiUsage          `json:"usage"`

	// rawContent is Content as it came, with the fields and the kinds of block
	// that this package does not know.
	rawContent json.RawMessage
}

func (r *apiResponse) UnmarshalJSON(raw []byte) error {
	type plain apiResponse // Without this method, or it would call itself.
	if err := json.Unmarshal(raw, (*plain)(r)); err != nil {
		return err
	}
	var verbatim struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &verbatim); err != nil {
		return err
	}
	r.rawContent = verbatim.Content
	return nil
}

// apiContentBlock is one piece of the answer. Type is "text" for prose, but
// other kinds exist ("tool_use", "thinking", ...) and may be interleaved.
type apiContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`

	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// apiToolResult is the block that answers a tool_use. It is apart from
// apiContentBlock because in other kinds "content" is not a string.
type apiToolResult struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
}

// Block kinds the gateway understands. The others only travel inside
// provider.Message.ProviderContent.
const (
	blockTypeText       = "text"
	blockTypeToolUse    = "tool_use"
	blockTypeToolResult = "tool_result"
)

// apiUsage is Anthropic's token accounting. The field names differ from the
// canonical ones and there is no total.
type apiUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Stop reasons reported by the Messages API.
const (
	stopEndTurn      = "end_turn"
	stopMaxTokens    = "max_tokens"
	stopStopSequence = "stop_sequence"
	stopToolUse      = "tool_use"
)

// apiError is Anthropic's failure envelope. Note the shape differs from
// OpenAI's: there is a discriminator at the top level as well as inside.
type apiError struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}
