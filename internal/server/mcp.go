package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Mampiz/llm-gateway/internal/auth"
	"github.com/Mampiz/llm-gateway/internal/mcp"
	"github.com/Mampiz/llm-gateway/internal/policy"
)

// maxMCPAnswer caps one message of an MCP server that the gateway has to keep in
// memory: a list of tools, or an answer that is not a stream.
const maxMCPAnswer = 8 << 20 // 8 MiB

// mcpMethods are the ones that go through. What is not here could reach data
// that no rule speaks about, such as the resources of a server.
var mcpMethods = []string{
	"initialize", "notifications/initialized", "notifications/cancelled", "notifications/progress",
	"ping", "server/discover", "logging/setLevel", mcp.MethodList, mcp.MethodCall,
}

func newMCPClient() *http.Client {
	return &http.Client{
		// A redirect would take the token of the gateway, or its place in the
		// network, to wherever the server says.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// handleMCP passes a message to an MCP server if the team may send it. The client
// never gets the address of the server or the token for it.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	name, rec := r.PathValue("server"), auditOf(r)
	var target *policy.MCPServer
	if s.policy != nil {
		target = s.policy.MCP[name]
	}
	team := s.teamOf(r)
	if target == nil || !team.AllowsServer(name) {
		// The same answer for both: which servers exist is nobody's business.
		if target != nil {
			rec.MCPServer = name
			s.refuseMCP(r, team, "server")
		}
		writeMCPError(w, http.StatusNotFound, nil, mcp.CodeInvalidRequest, "there is no MCP server with that name")
		return
	}
	rec.MCPServer = name
	if r.Header.Get("Origin") != "" {
		// Nothing in a browser has a reason to come here.
		writeMCPError(w, http.StatusForbidden, nil, mcp.CodeInvalidRequest, "requests from a web page are not accepted")
		return
	}

	key, _ := r.Context().Value(authKey).(auth.Key)
	header := http.Header{}
	if sealed := r.Header.Get(mcp.HeaderSession); sealed != "" {
		session, ok := key.Open(name, sealed)
		if !ok {
			// What a server answers for a session that ended. The client starts
			// another one, which is also right when its key is new.
			s.refuseMCP(r, team, "session")
			writeMCPError(w, http.StatusNotFound, nil, mcp.CodeInvalidRequest, "there is no such session")
			return
		}
		header.Set(mcp.HeaderSession, session)
	}

	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete: // the end of a session, before 2026-07-28
		if header.Get(mcp.HeaderSession) == "" {
			writeMCPError(w, http.StatusBadRequest, nil, mcp.CodeInvalidRequest, "there is no session to end")
			return
		}
		if v := r.Header.Get(mcp.HeaderVersion); v != "" {
			header.Set(mcp.HeaderVersion, v)
		}
		s.forwardMCP(w, r, exchange{server: name, target: target, team: team, key: key, header: header, message: &mcp.Message{}})
		return
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeMCPError(w, http.StatusMethodNotAllowed, nil, mcp.CodeInvalidRequest, "use POST")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	raw, err := readBody(r)
	if err != nil {
		status := http.StatusBadRequest
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			status = http.StatusRequestEntityTooLarge
		}
		writeMCPError(w, status, nil, mcp.CodeInvalidRequest, err.Error())
		return
	}
	message, err := mcp.Parse(raw)
	if err != nil {
		writeMCPError(w, http.StatusBadRequest, nil, mcp.CodeInvalidRequest, err.Error())
		return
	}
	rec.MCPMethod, rec.Tool = clip(message.Method), clip(message.Tool)

	if message.Method != "" && !slices.Contains(mcpMethods, message.Method) {
		s.refuseMCP(r, team, "method")
		writeMCPError(w, http.StatusNotFound, message.ID, mcp.CodeUnknownMethod,
			fmt.Sprintf("the gateway does not pass %q", message.Method))
		return
	}
	if err := message.CheckHeaders(r.Header); err != nil {
		writeMCPError(w, http.StatusBadRequest, message.ID, mcp.CodeHeaderMismatch, err.Error())
		return
	}
	if message.Method == mcp.MethodCall && !team.AllowsTool(name, message.Tool) {
		s.refuseMCP(r, team, "tool")
		// An answer, and not an error of HTTP: the agent can read it and go on
		// with another tool, while many clients give up after a 403.
		writeMCPError(w, http.StatusOK, message.ID, mcp.CodeInvalidParams,
			fmt.Sprintf("team %q may not use the tool %q", team.Name, message.Tool))
		return
	}

	for field, values := range r.Header {
		switch {
		case field == mcp.HeaderVersion, field == mcp.HeaderMethod, field == mcp.HeaderName,
			strings.HasPrefix(field, mcp.HeaderParam), field == "Traceparent", field == "Tracestate":
			header[field] = values
		}
	}
	s.forwardMCP(w, r, exchange{server: name, target: target, team: team, key: key, header: header, message: message})
}

// exchange is one message that the team may send, and where it goes.
type exchange struct {
	server  string
	target  *policy.MCPServer
	team    *policy.Team
	key     auth.Key
	header  http.Header
	message *mcp.Message
}

// forwardMCP sends a message and brings the answer back.
func (s *Server) forwardMCP(out http.ResponseWriter, r *http.Request, x exchange) {
	started := time.Now()
	w := &statusRecorder{ResponseWriter: out, status: http.StatusOK}
	label := x.message.Method
	switch {
	case r.Method == http.MethodDelete:
		label = "end"
	case label == "":
		label = "answer"
	}
	outcome := "ok"
	defer func() {
		auditOf(r).Outcome = outcome
		s.metrics.MCP(x.server, label, outcome, time.Since(started).Seconds())
	}()

	// A tool can work for minutes. Nothing else has a reason to.
	limit := s.requestTimeout
	if x.message.Method == mcp.MethodCall {
		limit = s.streamMaxDuration
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()

	resp, err := s.sendMCP(ctx, r.Method, x)
	if err != nil {
		outcome = s.mcpFailure(w, r, x, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	switch code := resp.StatusCode; {
	case code >= 200 && code < 300, code == http.StatusBadRequest, code == http.StatusNotFound, code == http.StatusMethodNotAllowed:
		// The client can do something about these.
	default:
		// A 401 is about the token of the gateway. The client would think that
		// it is about its own.
		outcome = s.mcpFailure(w, r, x, fmt.Errorf("it answered %s", resp.Status))
		return
	}

	if session := resp.Header.Get(mcp.HeaderSession); session != "" {
		w.Header().Set(mcp.HeaderSession, x.key.Seal(x.server, session))
	}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if kind == "text/event-stream" {
		err = s.streamMCP(w, resp, x)
	} else {
		err = answerMCP(w, resp, x, kind)
	}
	if err != nil {
		outcome = s.mcpFailure(w, r, x, err)
	}
}

func (s *Server) sendMCP(ctx context.Context, method string, x exchange) (*http.Response, error) {
	var body io.Reader
	if method == http.MethodPost {
		raw, err := x.message.Bytes()
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, x.target.URL, body)
	if err != nil {
		return nil, err
	}
	req.Header = x.header
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "llm-gateway/"+s.version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The key of the client stays here. The server gets the one of the gateway.
	if x.target.Token != "" {
		req.Header.Set("Authorization", "Bearer "+x.target.Token)
	}
	return s.mcp.Do(req) //nolint:gosec // the operator chooses the address
}

// answerMCP passes an answer that is one message, or nothing.
func answerMCP(w http.ResponseWriter, resp *http.Response, x exchange, kind string) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPAnswer+1))
	if err != nil {
		return err
	}
	if len(raw) > maxMCPAnswer {
		return errors.New("its answer is too big")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		w.WriteHeader(resp.StatusCode)
		return nil
	}
	if kind != "application/json" {
		// Such as the page of a proxy on the way. What it says is for the log.
		return fmt.Errorf("it answered %s with %q", resp.Status, kind)
	}
	if x.message.Method == mcp.MethodList {
		if raw, err = mcp.FilterList(raw, x.allowed); err != nil {
			return err
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw) // whoever asked is gone, and the server did its work
	return nil
}

// streamMCP passes an answer that comes in events, each one as soon as it is here.
func (s *Server) streamMCP(w http.ResponseWriter, resp *http.Response, x exchange) error {
	// A shutdown does not wait for a tool that works for minutes.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-s.draining:
			_ = resp.Body.Close()
		case <-stop:
		}
	}()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	control := http.NewResponseController(w)
	flush := func() { _ = control.Flush() }

	if x.message.Method == mcp.MethodList {
		// The status waits for the first event, so that a list that cannot be
		// read is still an error.
		return mcp.FilterStream(w, resp.Body, maxMCPAnswer, x.allowed, flush)
	}
	w.WriteHeader(resp.StatusCode)
	flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return nil //nolint:nilerr // whoever asked is gone
			}
			flush()
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (x exchange) allowed(tool string) bool { return x.team.AllowsTool(x.server, tool) }

// mcpFailure answers for a server that did not, and returns the outcome. What
// went wrong goes to the log: it can have the address of the server.
func (s *Server) mcpFailure(w *statusRecorder, r *http.Request, x exchange, err error) string {
	if r.Context().Err() != nil {
		return "canceled"
	}
	outcome, status, text := "error", http.StatusBadGateway, "the MCP server %q failed"
	if errors.Is(err, context.DeadlineExceeded) {
		outcome, status, text = outcomeTimeout, http.StatusGatewayTimeout, "the MCP server %q took too long"
	}
	s.logger.Error("an MCP server failed", "server", x.server, "error", err, "request_id", RequestIDFrom(r.Context()))

	failure := mcp.Error(x.message.ID, mcp.CodeInternal, fmt.Sprintf(text, x.server))
	if w.committed {
		// The stream began, and this is its last event. The empty lines end the
		// one that was cut, if any.
		_, _ = fmt.Fprintf(w, "\n\ndata: %s\n\n", failure)
		_ = http.NewResponseController(w).Flush()
		return outcome
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(failure)
	return outcome
}

func (s *Server) refuseMCP(r *http.Request, team *policy.Team, reason string) {
	auditOf(r).Refused = reason
	s.metrics.Refused(team.Name, reason)
}

// writeMCPError answers in the format that the clients of MCP read.
func writeMCPError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(mcp.Error(id, code, message))
}

// clip keeps what a caller writes from filling the audit log.
func clip(s string) string {
	const most = 128
	if len(s) <= most {
		return s
	}
	return strings.ToValidUTF8(s[:most], "") + "..."
}
