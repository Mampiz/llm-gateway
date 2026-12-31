package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Mampiz/llm-gateway/internal/mask"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// streamFrame is one `chat.completion.chunk` in the shape OpenAI clients
// expect. No translation happens here: the canonical schema already is this
// format, so the mapping is field for field.
type streamFrame struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []streamChoice  `json:"choices"`
	Usage   *provider.Usage `json:"usage,omitempty"`
}

type streamChoice struct {
	Index int         `json:"index"`
	Delta streamDelta `json:"delta"`
	// A pointer so an absent reason serializes as null rather than "", which
	// is what real OpenAI sends and what clients check against.
	FinishReason *string `json:"finish_reason"`
}

type streamDelta struct {
	Content   string                   `json:"content,omitempty"`
	ToolCalls []provider.ToolCallDelta `json:"tool_calls,omitempty"`
}

const streamObject = "chat.completion.chunk"

// errDraining is what a client is told when the gateway is shutting down
// underneath a streamed answer.
var errDraining = errors.New("gateway is shutting down, the answer is incomplete")

// streamChatCompletions answers a streaming request by tunnelling the
// provider's chunks to the client as Server-Sent Events.
func (s *Server) streamChatCompletions(w http.ResponseWriter, r *http.Request, req provider.ChatRequest, hidden *mask.Mask) {
	// Open the stream before touching the response. Until the first byte goes
	// out the status is still ours to choose, so a provider that refuses to
	// start can be reported as a proper HTTP error instead of an empty stream.
	//
	// No deadline is layered on r.Context() here, unlike the non-streaming
	// path: a total timeout would cut a long generation short. What this
	// wants instead is an idle timeout, which a sequential loop cannot
	// express.
	// A cap on the whole answer, on top of the per-chunk idle timeout further
	// down. The idle timer catches an upstream that goes quiet; this catches
	// one that never stops talking, which would otherwise hold a connection,
	// a goroutine and a call we are paying for until the provider tires.
	streamCtx, cancel := context.WithTimeout(r.Context(), s.streamMaxDuration)
	defer cancel()

	// Only the failure to *start* can fail over. Once frames have reached the
	// client the response is committed, and switching vendors mid-answer
	// would splice two different completions together.
	started := time.Now()

	stream, served, err := s.router.ChatStream(streamCtx, req)
	if err != nil {
		s.metrics.RequestFinished(served.Provider, req.Model, outcomeFor(err), true, time.Since(started).Seconds())
		s.recordUpstreamError(served.Provider, err)
		if errors.Is(err, provider.ErrStreamingNotSupported) {
			writeError(w, http.StatusNotImplemented, "not_implemented",
				"no configured provider for this model supports streaming")
			return
		}
		s.writeProviderError(w, r, served.Provider, err)
		return
	}
	if stream == nil {
		// Same contract violation as on the buffered path, and the same
		// reasoning: a clear 502 beats a panic recovered into an opaque 500.
		s.logger.Error("provider returned neither a stream nor an error",
			"provider", served.Provider, "request_id", RequestIDFrom(r.Context()))
		s.metrics.RequestFinished(served.Provider, req.Model, "error", true, time.Since(started).Seconds())
		writeError(w, http.StatusBadGateway, "upstream_error", "provider returned an empty stream")
		return
	}

	// Past this point the status is committed and cannot be revised.
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Tell nginx and friends not to buffer, which would defeat the whole
	// exercise without any error to show for it.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	// Push the headers out now so the client sees an open connection
	// immediately, before the model has produced anything.
	_ = rc.Flush()

	created := time.Now().Unix()

	done := s.metrics.RequestStarted()
	defer done()
	var firstTokenSeen bool

	// However the stream ends, somebody pays for what came out of it.
	var usage *provider.Usage
	var answered int
	defer func() {
		if usage == nil {
			guess := estimate(req, answered)
			usage = &guess
		}
		s.charge(r, served.Model, *usage)
	}()
	wantsUsage := asksForUsage(req)
	real := newRestorer(hidden)

	ch := make(chan provider.Chunk, 8)
	errCh := make(chan error, 1)

	go func() {
		defer close(ch)
		// The stream is owned by this goroutine alone. Next, Current and
		// Close all run here, so there is nothing to synchronise: the handler
		// stops it by cancelling the context, never by touching it directly.
		// The response belongs to the handler in the same way: this goroutine
		// never writes to it, not even to say that the process is draining.
		defer func() { _ = stream.Close() }()

		for stream.Next() {
			select {
			case ch <- stream.Current():
			case <-streamCtx.Done():
				errCh <- streamCtx.Err()
				return
			}
		}
		errCh <- stream.Err()
	}()

	idleTimer := time.NewTimer(s.streamIdle)
	defer idleTimer.Stop()
	heartbeat := time.NewTicker(s.streamHeartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case chunk, ok := <-ch:
			if !ok {
				if err := <-errCh; err != nil {
					s.metrics.RequestFinished(served.Provider, req.Model, outcomeFor(err), true, time.Since(started).Seconds())
					s.recordUpstreamError(served.Provider, err)
					writeSSEError(w, rc, err)
					return
				}
				// Vendors close an answer with a reason. One that does not
				// may still leave the end of the text waiting.
				if frame := toStreamFrame(real.rest(provider.Chunk{Model: served.Model}), created); len(frame.Choices) > 0 {
					if payload, err := json.Marshal(frame); err == nil {
						writeSSE(w, rc, payload)
					}
				}
				s.metrics.RequestFinished(served.Provider, req.Model, "ok", true, time.Since(started).Seconds())
				s.metrics.CircuitStates(s.router.Breakers())
				writeSSEDone(w, rc)
				return
			}

			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(s.streamIdle)

			answered += len(chunk.Content)
			for _, call := range chunk.ToolCalls {
				answered += len(call.Function.Name) + len(call.Function.Arguments)
			}
			if chunk.Usage != nil {
				usage = chunk.Usage
				s.metrics.Tokens(served.Provider, served.Model, usage.PromptTokens, usage.CompletionTokens)
			}

			// The gateway always asks for the token count. A client that did
			// not ask does not expect a frame with nothing else in it.
			frame := toStreamFrame(real.chunk(chunk), created)
			if len(frame.Choices) == 0 && (chunk.Usage == nil || !wantsUsage) {
				continue
			}

			payload, err := json.Marshal(frame)
			if err != nil {
				s.logger.Error("encoding stream frame", "error", err,
					"request_id", RequestIDFrom(r.Context()))
				return
			}
			if !writeSSE(w, rc, payload) {
				// The client is gone. Returning cancels the context, which is
				// what tears down the upstream call and stops the meter.
				s.metrics.RequestFinished(served.Provider, req.Model, "cancelled", true, time.Since(started).Seconds())
				return
			}

			// The latency a user actually perceives is the wait for the first
			// word, not the total.
			if !firstTokenSeen && (chunk.Content != "" || len(chunk.ToolCalls) > 0) {
				firstTokenSeen = true
				s.metrics.FirstToken(served.Provider, req.Model, time.Since(started).Seconds())
			}

		case <-idleTimer.C:
			cancel()
			s.metrics.RequestFinished(served.Provider, req.Model, "timeout", true, time.Since(started).Seconds())
			writeSSEError(w, rc, context.DeadlineExceeded)
			return

		case <-heartbeat.C:
			if !writeSSEComment(w, rc) {
				s.metrics.RequestFinished(served.Provider, req.Model, "cancelled", true, time.Since(started).Seconds())
				return
			}

		case <-s.draining:
			// The process is going away. Ending the answer with an
			// explanation beats having the connection cut from under the
			// client when the shutdown deadline passes, and no [DONE],
			// because the answer is not complete.
			s.metrics.RequestFinished(served.Provider, req.Model, "draining", true, time.Since(started).Seconds())
			writeSSEError(w, rc, errDraining)
			return

		case <-streamCtx.Done():
			// Without this case the end of a stream is only noticed at the
			// next chunk or heartbeat, so a client that walked away keeps
			// paying for tokens until then.
			//
			// The two causes need opposite handling. A cancelled context is
			// the client leaving: there is nobody left to tell. A deadline is
			// our own cap firing, and the client is still there waiting for
			// an explanation.
			outcome := "cancelled"
			if errors.Is(streamCtx.Err(), context.DeadlineExceeded) {
				outcome = "timeout"
				writeSSEError(w, rc, streamCtx.Err())
			}
			s.metrics.RequestFinished(served.Provider, req.Model, outcome, true, time.Since(started).Seconds())
			return
		}
	}

}

// asksForUsage reports whether the client asked for the token count of a stream.
func asksForUsage(req provider.ChatRequest) bool {
	options, _ := req.Extra["stream_options"].(map[string]any)
	return options["include_usage"] == true
}

// toStreamFrame maps a canonical chunk onto the wire frame.
func toStreamFrame(chunk provider.Chunk, created int64) streamFrame {
	choice := streamChoice{
		Index: 0,
		Delta: streamDelta{Content: chunk.Content, ToolCalls: chunk.ToolCalls},
	}
	if chunk.FinishReason != "" {
		reason := chunk.FinishReason
		choice.FinishReason = &reason
	}

	choices := []streamChoice{choice}
	if chunk.Content == "" && len(chunk.ToolCalls) == 0 && chunk.FinishReason == "" {
		choices = []streamChoice{} // only the token count, as OpenAI sends it
	}

	return streamFrame{
		ID:      chunk.ID,
		Object:  streamObject,
		Created: created,
		Model:   chunk.Model,
		Choices: choices,
		Usage:   chunk.Usage,
	}
}

// writeSSE emits one event and pushes it out. The two newlines matter: the
// first ends the line, the second ends the event. With only one the client
// waits forever for an event that never completes.
//
// It reports false once writing fails, which is how a client that walked away
// makes itself known.
func writeSSE(w io.Writer, rc *http.ResponseController, payload []byte) bool {
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return false
	}
	// A failed flush is not worth acting on: the next write will fail too.
	_ = rc.Flush()
	return true
}

// writeSSEError reports a mid-stream failure in the same envelope the
// non-streaming path uses, so clients need only one error parser.
func writeSSEError(w io.Writer, rc *http.ResponseController, err error) {
	var env errorEnvelope
	env.Error.Type = "upstream_error"
	env.Error.Message = err.Error()

	var pErr *provider.Error
	if errors.As(err, &pErr) && pErr.Message != "" {
		env.Error.Message = pErr.Message
	}

	payload, mErr := json.Marshal(env)
	if mErr != nil {
		return
	}
	writeSSE(w, rc, payload)
}

func writeSSEDone(w io.Writer, rc *http.ResponseController) {
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		return
	}
	_ = rc.Flush()
}

// writeSSEComment emits an SSE comment, the standard keep-alive. Clients
// ignore it by specification, so it never reaches the application: its only
// job is to prove the connection is alive to whatever sits in between.
func writeSSEComment(w io.Writer, rc *http.ResponseController) bool {
	if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
		return false
	}
	// A failed flush is not worth acting on: the next write will fail too.
	_ = rc.Flush()
	return true
}
