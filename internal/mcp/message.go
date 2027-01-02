// Package mcp understands as much of the Model Context Protocol as a gateway
// needs: which method a message calls, which tool, and which tools a list has.
//
// A gateway and the server behind it must read a message in the same way. If
// one takes the first of two fields with the same name and the other takes the
// last, a caller can show an allowed tool to the gateway and run another. So a
// message is never forwarded as it came: it is written again from what was read.
package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The codes of JSON-RPC and of MCP that the gateway answers with.
const (
	CodeInvalidRequest = -32600
	CodeUnknownMethod  = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
	CodeHeaderMismatch = -32020
)

// The headers that repeat a part of the body.
const (
	HeaderVersion = "Mcp-Protocol-Version"
	HeaderMethod  = "Mcp-Method"
	HeaderName    = "Mcp-Name"
	HeaderSession = "Mcp-Session-Id"
	HeaderParam   = "Mcp-Param-"
)

// firstModern is the first version in which the headers are mandatory. The
// versions are dates, so they compare as text.
const firstModern = "2026-07-28"

const metaVersion = "io.modelcontextprotocol/protocolVersion"

// The methods that the gateway decides about.
const (
	MethodCall = "tools/call"
	MethodList = "tools/list"
)

// Message is one JSON-RPC message of a client.
type Message struct {
	// ID is nil in a notification.
	ID json.RawMessage

	// Method is empty in an answer to something that the server asked, which
	// clients send in the versions before 2026-07-28.
	Method string

	// Tool is what tools/call wants to run.
	Tool string

	version string // the one in the body, from 2026-07-28
	fields  map[string]json.RawMessage
}

// Parse reads a message. It rejects what two readers could understand in two
// ways.
func Parse(body []byte) (*Message, error) {
	if b := bytes.TrimLeft(body, " \t\r\n"); len(b) > 0 && b[0] == '[' {
		return nil, errors.New("a batch of messages is not accepted, send one in each request")
	}
	fields, err := object(body, "jsonrpc", "id", "method", "params", "result", "error")
	if err != nil {
		return nil, err
	}
	m := &Message{fields: fields}

	var version string
	if json.Unmarshal(fields["jsonrpc"], &version) != nil || version != "2.0" {
		return nil, errors.New(`want "jsonrpc": "2.0"`)
	}
	if id, ok := fields["id"]; ok {
		// A string or a number. Null is an error that nobody can answer to.
		if c := id[0]; c != '"' && c != '-' && (c < '0' || c > '9') {
			return nil, errors.New("the id has to be a string or a number")
		}
		m.ID = id
	}

	method, asks := fields["method"]
	if !asks {
		_, result := fields["result"]
		_, failure := fields["error"]
		if m.ID == nil || result == failure {
			return nil, errors.New("the message has no method")
		}
		return m, nil
	}
	if json.Unmarshal(method, &m.Method) != nil || m.Method == "" {
		return nil, errors.New("the method has to be a text")
	}

	raw, ok := fields["params"]
	if !ok {
		if m.Method == MethodCall {
			return nil, errors.New("tools/call needs the name of a tool")
		}
		return m, nil
	}
	params, err := object(raw, "name", "arguments", "_meta")
	if err != nil {
		return nil, fmt.Errorf("params: %w", err)
	}
	if meta, ok := params["_meta"]; ok {
		about, err := object(meta, metaVersion)
		if err != nil {
			return nil, fmt.Errorf("params._meta: %w", err)
		}
		if v, ok := about[metaVersion]; ok && json.Unmarshal(v, &m.version) != nil {
			return nil, errors.New("the protocol version has to be a text")
		}
		if params["_meta"], err = json.Marshal(about); err != nil {
			return nil, err
		}
	}
	if m.Method == MethodCall {
		if json.Unmarshal(params["name"], &m.Tool) != nil || m.Tool == "" {
			return nil, errors.New("tools/call needs the name of a tool")
		}
	}
	m.fields["params"], err = json.Marshal(params)
	return m, err
}

// Bytes is the message as the server gets it.
func (m *Message) Bytes() ([]byte, error) { return json.Marshal(m.fields) }

// object reads a JSON object. known are the fields that matter: another one that
// only differs in the case is an error, because some servers would take it.
func object(raw []byte, known ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&fields); err != nil {
		return nil, errors.New("want a JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is something after the JSON object")
	}
	if fields == nil {
		return nil, errors.New("want a JSON object")
	}
	for field := range fields {
		for _, k := range known {
			if field != k && strings.EqualFold(field, k) {
				return nil, fmt.Errorf("unknown field %q, want %q", field, k)
			}
		}
	}
	return fields, nil
}

// CheckHeaders compares the headers that repeat a part of the body with the
// body. From 2026-07-28 they are mandatory. Before that nobody had to send them,
// and one that is there still has to be true.
func (m *Message) CheckHeaders(h http.Header) error {
	for _, name := range []string{HeaderVersion, HeaderMethod, HeaderName, HeaderSession} {
		if len(h.Values(name)) > 1 {
			return fmt.Errorf("the header %s is there more than once", name)
		}
	}
	version := h.Get(HeaderVersion)
	if m.version != "" && version != m.version {
		return fmt.Errorf("the header %s is %q and the body says %q", HeaderVersion, version, m.version)
	}
	// It says nothing about the headers of a notification.
	modern := version >= firstModern && m.ID != nil
	if modern && m.version == "" {
		return fmt.Errorf("the body does not have the version that is in the header %s", HeaderVersion)
	}

	if got := h.Get(HeaderMethod); got != m.Method && (got != "" || modern) {
		return fmt.Errorf("the header %s is %q and the body says %q", HeaderMethod, got, m.Method)
	}
	name, err := decode(h.Get(HeaderName))
	if err != nil {
		return err
	}
	if name != m.Tool && (name != "" || modern) {
		return fmt.Errorf("the header %s is %q and the body says %q", HeaderName, name, m.Tool)
	}
	return nil
}

// decode reads a header value, which is in base64 when it has characters that a
// header cannot have.
func decode(value string) (string, error) {
	inner, ok := strings.CutPrefix(value, "=?base64?")
	if !ok {
		return value, nil
	}
	if inner, ok = strings.CutSuffix(inner, "?="); !ok {
		return value, nil
	}
	raw, err := base64.StdEncoding.DecodeString(inner)
	if err != nil {
		return "", fmt.Errorf("the header %s is not valid base64", HeaderName)
	}
	return string(raw), nil
}

// Error is an answer that says what went wrong. Without an id, when the message
// had none that could be read.
func Error(id json.RawMessage, code int, message string) []byte {
	answer := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{JSONRPC: "2.0", ID: id}
	answer.Error.Code, answer.Error.Message = code, message
	raw, _ := json.Marshal(answer) // the id was read from JSON, so it is JSON
	return raw
}
