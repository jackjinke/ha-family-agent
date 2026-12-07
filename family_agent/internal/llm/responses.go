package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type ResponsesClient struct {
	endpoint     string
	apiKey       string
	defaultModel string
	timeout      time.Duration
	httpClient   *http.Client
}

var _ Client = (*ResponsesClient)(nil)

func NewResponsesClient(baseURL, apiKey, defaultModel string, timeout time.Duration, httpClient *http.Client) *ResponsesClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &ResponsesClient{
		endpoint: strings.TrimRight(baseURL, "/") + "/responses",
		apiKey:   apiKey, defaultModel: defaultModel, timeout: timeout, httpClient: httpClient,
	}
}

func (c *ResponsesClient) StreamResponse(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	requestCtx, cancel := c.requestContext(ctx)
	body, err := c.post(requestCtx, req, true)
	if err != nil {
		cancel()
		return nil, err
	}

	events := make(chan StreamEvent)
	go func() {
		defer close(events)
		defer cancel()
		closeBody := sync.OnceFunc(func() { _ = body.Close() })
		stopClosing := context.AfterFunc(requestCtx, closeBody)
		stream := responseStream{ctx: requestCtx, events: events}
		err := stream.read(body)
		stopClosing()
		closeBody()
		if err != nil {
			// The request deadline can elapse while the caller is still listening.
			_ = sendStreamEvent(ctx, events, StreamEvent{Kind: EventError, Err: fmt.Errorf("responses stream: %w", err)})
		}
	}()
	return events, nil
}

func (c *ResponsesClient) CompleteJSON(ctx context.Context, instructions, prompt string) (string, error) {
	ctx, cancel := c.requestContext(ctx)
	defer cancel()
	body, err := c.post(ctx, Request{Instructions: instructions, Input: []ResponseItem{NewUserMessage(prompt)}}, false)
	if err != nil {
		return "", err
	}
	defer body.Close()

	var result struct {
		responseStatus
		Output []struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content responseContent `json:"content"`
		} `json:"output"`
	}
	if err := json.NewDecoder(body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode responses completion: %w", err)
	}
	if result.Error != nil || (result.Status != "" && result.Status != "completed") {
		return "", result.failure("completion")
	}
	var text strings.Builder
	for _, item := range result.Output {
		if item.Type == "message" && item.Role == "assistant" {
			text.WriteString(string(item.Content))
		}
	}
	return text.String(), nil
}

func (c *ResponsesClient) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.timeout > 0 {
		return context.WithTimeout(ctx, c.timeout)
	}
	return context.WithCancel(ctx)
}

func (c *ResponsesClient) post(ctx context.Context, req Request, stream bool) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Model == "" {
		req.Model = c.defaultModel
	}
	body, err := encodeRequest(req, stream)
	if err != nil {
		return nil, fmt.Errorf("encode responses request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create responses request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	res, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send responses request: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		defer res.Body.Close()
		var payload responseStatus
		_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&payload)
		return nil, payload.failure(fmt.Sprintf("HTTP %d", res.StatusCode))
	}
	return res.Body, nil
}

func encodeRequest(req Request, stream bool) ([]byte, error) {
	type functionTool struct {
		Type string `json:"type"`
		ToolSpec
	}
	type reasoningOpt struct {
		Effort string `json:"effort"`
	}
	wire := struct {
		Model        string         `json:"model"`
		Reasoning    *reasoningOpt  `json:"reasoning,omitempty"`
		Instructions string         `json:"instructions"`
		Tools        []functionTool `json:"tools"`
		Stream       bool           `json:"stream"`
		Store        bool           `json:"store"`
		Include      []string       `json:"include,omitempty"`
	}{Model: req.Model, Instructions: req.Instructions, Stream: stream, Tools: make([]functionTool, len(req.Tools))}
	if req.ReasoningEffort != "" {
		wire.Reasoning = &reasoningOpt{Effort: req.ReasoningEffort}
	}
	for i, tool := range req.Tools {
		wire.Tools[i] = functionTool{Type: "function", ToolSpec: tool}
	}
	if stream && req.ReasoningEffort != "none" {
		// Stateless replay needs the encrypted reasoning the provider would otherwise store.
		wire.Include = []string{"reasoning.encrypted_content"}
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}

	// encoding/json normalizes even MarshalJSON output when embedding it. Write
	// the input array directly to preserve provider items byte for byte.
	body = append(body[:len(body)-1], `,"input":[`...)
	for i, item := range req.Input {
		if len(item.Raw) != 0 && !json.Valid(item.Raw) {
			return nil, fmt.Errorf("input item %d has invalid raw JSON", i)
		}
		raw, err := item.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("input item %d: %w", i, err)
		}
		if i != 0 {
			body = append(body, ',')
		}
		body = append(body, raw...)
	}
	return append(body, ']', '}'), nil
}

type providerError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e providerError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

type responseStatus struct {
	Status            string         `json:"status"`
	Error             *providerError `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

func (r responseStatus) failure(operation string) error {
	if r.Error != nil && *r.Error != (providerError{}) {
		return fmt.Errorf("responses API %s: %w", operation, r.Error)
	}
	if r.IncompleteDetails != nil && r.IncompleteDetails.Reason != "" {
		return fmt.Errorf("responses API %s: %s", operation, r.IncompleteDetails.Reason)
	}
	if r.Status != "" {
		return fmt.Errorf("responses API %s: %s", operation, r.Status)
	}
	return fmt.Errorf("responses API %s", operation)
}

type indexedItem struct {
	index int
	item  ResponseItem
}

type callArguments struct {
	ItemID      string `json:"item_id"`
	CallID      string `json:"call_id"`
	OutputIndex *int   `json:"output_index"`
	Arguments   string `json:"arguments"`
}

type responseStream struct {
	ctx       context.Context
	events    chan<- StreamEvent
	output    []indexedItem
	arguments []callArguments
}

func (s *responseStream) read(body io.Reader) error {
	const maxEventSize = 4 << 20
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 16<<10), maxEventSize)
	var name string
	var data bytes.Buffer
	hasData := false
	dispatch := func() (bool, error) {
		if !hasData || data.Len() == 0 {
			return false, nil
		}
		return s.dispatch(name, data.Bytes())
	}
	for scanner.Scan() {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			done, err := dispatch()
			if done || err != nil {
				return err
			}
			name, hasData = "", false
			data.Reset()
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			if data.Len()+len(value) > maxEventSize {
				return fmt.Errorf("SSE event exceeds %d bytes", maxEventSize)
			}
			data.Write(value)
			hasData = true
		}
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if done, err := dispatch(); done || err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (s *responseStream) dispatch(name string, data []byte) (bool, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return false, io.ErrUnexpectedEOF
	}
	if name == "" || name == "message" {
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return false, fmt.Errorf("decode SSE envelope: %w", err)
		}
		name = envelope.Type
	}
	decode := func(dst any) error {
		if err := json.Unmarshal(data, dst); err != nil {
			return fmt.Errorf("decode %s: %w", name, err)
		}
		return nil
	}
	switch name {
	case "response.output_text.delta":
		var payload struct {
			Delta string `json:"delta"`
		}
		if err := decode(&payload); err != nil {
			return false, err
		}
		return false, sendStreamEvent(s.ctx, s.events, StreamEvent{Kind: EventTextDelta, TextDelta: payload.Delta})
	case "response.output_item.done":
		var payload struct {
			OutputIndex *int          `json:"output_index"`
			Item        *ResponseItem `json:"item"`
		}
		if err := decode(&payload); err != nil {
			return false, err
		}
		if payload.Item == nil {
			return false, fmt.Errorf("%s missing item", name)
		}
		index := len(s.output)
		if payload.OutputIndex != nil {
			index = *payload.OutputIndex
		}
		s.output = append(s.output, indexedItem{index: index, item: *payload.Item})
		item := payload.Item.clone()
		s.fillArguments(&item, index)
		return false, sendStreamEvent(s.ctx, s.events, StreamEvent{Kind: EventOutputItemDone, Item: &item})
	case "response.function_call_arguments.done":
		var payload callArguments
		if err := decode(&payload); err != nil {
			return false, err
		}
		s.arguments = append(s.arguments, payload)
	case "response.completed":
		var payload struct {
			Response struct {
				Output []ResponseItem `json:"output"`
			} `json:"response"`
		}
		if err := decode(&payload); err != nil {
			return false, err
		}
		output := payload.Response.Output
		if output == nil {
			output = s.fallbackOutput()
		} else {
			for i := range output {
				s.fillArguments(&output[i], i)
			}
		}
		return true, sendStreamEvent(s.ctx, s.events, StreamEvent{Kind: EventCompleted, OutputItems: output})
	case "error", "response.failed", "response.incomplete":
		var payload struct {
			providerError
			Error    *providerError `json:"error"`
			Response responseStatus `json:"response"`
		}
		if err := decode(&payload); err != nil {
			return false, err
		}
		if payload.Response.Error == nil {
			payload.Response.Error = payload.Error
			if payload.Response.Error == nil {
				payload.Response.Error = &payload.providerError
			}
		}
		return false, payload.Response.failure(name)
	}
	return false, nil
}

func (s *responseStream) fallbackOutput() []ResponseItem {
	if len(s.output) == 0 {
		return nil
	}
	sort.SliceStable(s.output, func(i, j int) bool { return s.output[i].index < s.output[j].index })
	output := make([]ResponseItem, len(s.output))
	for i, done := range s.output {
		output[i] = done.item
		s.fillArguments(&output[i], done.index)
	}
	return output
}

func (s *responseStream) fillArguments(item *ResponseItem, index int) {
	if item.Type != "function_call" || item.Arguments != "" {
		return
	}
	for i := len(s.arguments) - 1; i >= 0; i-- {
		args := s.arguments[i]
		if args.matches(*item, index) {
			item.Arguments = args.Arguments
			return
		}
	}
}

func (a callArguments) matches(item ResponseItem, index int) bool {
	if a.ItemID != "" && item.ID != "" {
		return a.ItemID == item.ID
	}
	if a.CallID != "" && item.CallID != "" {
		return a.CallID == item.CallID
	}
	return a.OutputIndex != nil && *a.OutputIndex == index
}
