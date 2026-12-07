// Package llm defines the seam for stateless model requests and tool replay.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
)

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ResponseItem exposes common fields while retaining the original item for replay.
// When Raw is set, the typed fields are only a view; they do not change the wire item.
type ResponseItem struct {
	Type      string
	ID        string
	Role      string
	Content   string
	CallID    string
	Name      string
	Arguments string
	Output    string
	Raw       json.RawMessage
}

func NewUserMessage(text string) ResponseItem {
	return ResponseItem{Type: "message", Role: "user", Content: text}
}

func NewAssistantMessage(text string) ResponseItem {
	return ResponseItem{Type: "message", Role: "assistant", Content: text}
}

func NewFunctionCallOutput(callID, output string) ResponseItem {
	return ResponseItem{Type: "function_call_output", CallID: callID, Output: output}
}

func (r ResponseItem) MarshalJSON() ([]byte, error) {
	if len(r.Raw) != 0 {
		return r.Raw, nil
	}
	wire := struct {
		Type      string        `json:"type"`
		ID        string        `json:"id,omitempty"`
		Role      string        `json:"role,omitempty"`
		Content   []messagePart `json:"content,omitempty"`
		CallID    string        `json:"call_id,omitempty"`
		Name      string        `json:"name,omitempty"`
		Arguments *string       `json:"arguments,omitempty"`
		Output    *string       `json:"output,omitempty"`
	}{Type: r.Type, ID: r.ID, Role: r.Role, CallID: r.CallID, Name: r.Name}
	if r.Type == "message" {
		// Constructed history uses input messages, even for the assistant role.
		wire.Content = []messagePart{{Type: "input_text", Text: r.Content}}
	}
	if r.Type == "function_call" || r.Arguments != "" {
		wire.Arguments = &r.Arguments
	}
	if r.Type == "function_call_output" || r.Output != "" {
		wire.Output = &r.Output
	}
	return json.Marshal(wire)
}

func (r *ResponseItem) UnmarshalJSON(data []byte) error {
	var wire struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Role      string          `json:"role"`
		Content   responseContent `json:"content"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Arguments responseString  `json:"arguments"`
		Output    responseString  `json:"output"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = ResponseItem{
		Type: wire.Type, ID: wire.ID, Role: wire.Role, Content: string(wire.Content),
		CallID: wire.CallID, Name: wire.Name, Arguments: string(wire.Arguments), Output: string(wire.Output),
		Raw: bytes.Clone(data),
	}
	return nil
}

func (r ResponseItem) clone() ResponseItem {
	r.Raw = bytes.Clone(r.Raw)
	return r
}

type messagePart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Some item types use non-string arguments or output; their data lives in Raw.
type responseString string

func (s *responseString) UnmarshalJSON(data []byte) error {
	if data[0] == '"' {
		return json.Unmarshal(data, (*string)(s))
	}
	return nil
}

type responseContent string

func (c *responseContent) UnmarshalJSON(data []byte) error {
	switch data[0] {
	case '"':
		return json.Unmarshal(data, (*string)(c))
	case '[':
		var parts []struct {
			Type responseString `json:"type"`
			Text responseString `json:"text"`
		}
		if err := json.Unmarshal(data, &parts); err != nil {
			// An opaque item need not have message-shaped content.
			return nil
		}
		if len(parts) == 1 {
			if parts[0].Type == "input_text" || parts[0].Type == "output_text" {
				*c = responseContent(parts[0].Text)
			}
			return nil
		}
		var text strings.Builder
		for _, part := range parts {
			if part.Type == "input_text" || part.Type == "output_text" {
				text.WriteString(string(part.Text))
			}
		}
		*c = responseContent(text.String())
	}
	return nil
}

type Request struct {
	Model           string
	ReasoningEffort string
	Instructions    string
	Input           []ResponseItem
	Tools           []ToolSpec
	Store           bool
}

type StreamEventKind uint8

const (
	EventTextDelta StreamEventKind = iota + 1
	EventOutputItemDone
	EventCompleted
	EventError
)

type StreamEvent struct {
	Kind        StreamEventKind
	TextDelta   string
	Item        *ResponseItem
	OutputItems []ResponseItem
	Err         error
}

type Client interface {
	// StreamResponse delivers events in stream order. Callers must drain the
	// channel or cancel ctx. OutputItems on EventCompleted is the replay list.
	StreamResponse(ctx context.Context, req Request) (<-chan StreamEvent, error)
	CompleteJSON(ctx context.Context, instructions, prompt string) (string, error)
}

func sendStreamEvent(ctx context.Context, events chan<- StreamEvent, event StreamEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case events <- event:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
