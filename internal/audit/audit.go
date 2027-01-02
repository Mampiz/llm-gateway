// Package audit writes who asked what, whether they could, and what it cost.
//
// It says which models and tools were used and never what was said: a log that
// many people can read is a bad place for the content of a conversation.
package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Record is one request. Each one is a line of JSON, so the names of the fields
// are a format that others read.
type Record struct {
	Type      string    `json:"type"` // always "audit", to tell it apart in a shared output
	Time      time.Time `json:"time"`
	RequestID string    `json:"request_id"`
	Remote    string    `json:"remote"`
	Caller    string    `json:"caller,omitempty"`
	Team      string    `json:"team,omitempty"`

	Model  string `json:"model,omitempty"` // the one that the caller asked for
	Stream bool   `json:"stream,omitempty"`

	// Refused says why the gateway did not let the request through: key, rate,
	// model, price, budget, server, method or tool.
	Refused string `json:"refused,omitempty"`
	Status  int    `json:"status"`
	// Outcome is how the answer ended. A stream has the status 200 from its first
	// word, so the status alone does not say it.
	Outcome    string `json:"outcome,omitempty"`
	DurationMS int64  `json:"duration_ms"`

	Provider    string   `json:"provider,omitempty"`
	ServedModel string   `json:"served_model,omitempty"` // the one that answered
	Tools       []string `json:"tools,omitempty"`        // the ones that the model asked to run

	// What a client asked of an MCP server. Tool is the one that it wanted to run,
	// and Tools above are the ones that a model wanted.
	MCPServer string `json:"mcp_server,omitempty"`
	MCPMethod string `json:"mcp_method,omitempty"`
	Tool      string `json:"tool,omitempty"`

	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	// Estimated says that the vendor never gave the token count.
	Estimated bool     `json:"estimated,omitempty"`
	CostUSD   *float64 `json:"cost_usd,omitempty"` // nothing when the model has no price

	// Masked is how many values were hidden from the vendor, by kind.
	Masked map[string]int `json:"masked,omitempty"`
}

// Log writes records, one per line.
type Log struct {
	mu    sync.Mutex
	out   io.Writer
	close func() error
}

// New returns a log that writes to out.
func New(out io.Writer) *Log { return &Log{out: out, close: func() error { return nil }} }

// Open returns a log for a file, or for the standard output with "stdout". It
// adds to a file that exists.
func Open(path string) (*Log, error) {
	if path == "stdout" {
		return New(os.Stdout), nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // the operator chooses the path
	if err != nil {
		return nil, err
	}
	return &Log{out: f, close: f.Close}, nil
}

// Write adds a record.
func (l *Log) Write(r *Record) error {
	r.Type = "audit"
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encoding the audit record: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.out.Write(append(line, '\n'))
	if err == nil && n <= len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return errors.Join(errors.New("writing the audit record"), err)
	}
	return nil
}

// Close closes the file.
func (l *Log) Close() error { return l.close() }
