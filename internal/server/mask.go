package server

import (
	"slices"

	"github.com/Mampiz/llm-gateway/internal/mask"
	"github.com/Mampiz/llm-gateway/internal/provider"
)

// hide returns a request without the personal data that the mask looks for.
//
// It happens before anything else sees the request, so the cache has no personal
// data either. ProviderContent is the exception: the vendor signs it, and one
// that came through here only has placeholders.
func hide(req provider.ChatRequest, m *mask.Mask) provider.ChatRequest {
	if !m.Active() {
		return req
	}
	req.Messages = slices.Clone(req.Messages)
	for i := range req.Messages {
		msg := &req.Messages[i]
		msg.Content = m.Hide(msg.Content)
		msg.ToolCalls = slices.Clone(msg.ToolCalls)
		for j := range msg.ToolCalls {
			call := &msg.ToolCalls[j].Function
			call.Arguments = m.HideJSON(call.Arguments)
		}
	}
	if req.Extra != nil {
		req.Extra, _ = m.HideAll(req.Extra).(map[string]any)
	}
	return req
}

// restore returns an answer with the personal data back in its place. It is a
// copy, because the cache and other requests may hold the same answer.
func restore(resp *provider.ChatResponse, m *mask.Mask) *provider.ChatResponse {
	if !m.Active() {
		return resp
	}
	out := *resp
	out.Choices = slices.Clone(resp.Choices)
	for i := range out.Choices {
		msg := &out.Choices[i].Message
		msg.Content = m.Restore(msg.Content)
		msg.ToolCalls = slices.Clone(msg.ToolCalls)
		for j := range msg.ToolCalls {
			call := &msg.ToolCalls[j].Function
			call.Arguments = m.Restore(call.Arguments)
		}
	}
	return &out
}

// restorer puts the personal data back in a streamed answer. The text and the
// arguments of each tool call are separate texts, and they come mixed.
type restorer struct {
	mask  *mask.Mask
	text  *mask.Stream
	calls []*mask.Stream // by index
}

func newRestorer(m *mask.Mask) *restorer { return &restorer{mask: m, text: m.Stream()} }

// chunk returns the chunk that the client must see.
func (r *restorer) chunk(c provider.Chunk) provider.Chunk {
	if !r.mask.Active() {
		return c
	}
	c.Content = r.text.Next(c.Content)
	c.ToolCalls = slices.Clone(c.ToolCalls)
	for i := range c.ToolCalls {
		call := &c.ToolCalls[i]
		if call.Index < 0 || call.Index > 1000 {
			continue // nobody makes that many
		}
		for len(r.calls) <= call.Index {
			r.calls = append(r.calls, r.mask.Stream())
		}
		call.Function.Arguments = r.calls[call.Index].Next(call.Function.Arguments)
	}
	if c.FinishReason != "" {
		c = r.rest(c)
	}
	return c
}

// rest adds what was waiting for the end of a placeholder that never came.
func (r *restorer) rest(c provider.Chunk) provider.Chunk {
	c.Content += r.text.Rest()
	for i, call := range r.calls {
		if rest := call.Rest(); rest != "" {
			c.ToolCalls = append(c.ToolCalls, provider.ToolCallDelta{
				Index:    i,
				Function: provider.FunctionCallDelta{Arguments: rest},
			})
		}
	}
	return c
}
