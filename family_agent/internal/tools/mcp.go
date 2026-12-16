package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
)

const (
	mcpTimeout          = 5 * time.Second
	mcpMaxResponseBytes = 4 << 20
)

// MCPClient discovers and invokes tools exposed by one HTTP JSON-RPC endpoint.
// Only successfully discovered tools are available to a registry.
type MCPClient struct {
	cfg       config.MCPServerConfig
	http      *http.Client
	requestID atomic.Uint64
	mu        sync.RWMutex
	catalog   []ToolDef
}

func NewMCPClient(cfg config.MCPServerConfig, httpClient *http.Client) *MCPClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: mcpTimeout}
	}
	return &MCPClient{cfg: cfg, http: httpClient}
}

// Config returns this client's configured MCP server metadata (without exposing secrets).
func (c *MCPClient) Config() config.MCPServerConfig {
	cfg := c.cfg
	cfg.BearerToken = ""
	return cfg
}

// ToolNames returns the currently discovered tool names on this MCP server.
func (c *MCPClient) ToolNames() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	names := make([]string, len(c.catalog))
	for i, d := range c.catalog {
		names[i] = d.Name
	}
	return names
}

// ListTools refreshes the catalog. An unavailable optional server publishes no tools.
func (c *MCPClient) ListTools(ctx context.Context) ([]ToolDef, error) {
	if c.cfg.Transport != "" && c.cfg.Transport != "http" {
		return nil, fmt.Errorf("MCP server %q: unsupported transport %q", c.cfg.Name, c.cfg.Transport)
	}
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	catalog, err := c.listTools(ctx)
	c.mu.Lock()
	c.catalog = catalog
	c.mu.Unlock()
	if err != nil {
		if c.cfg.Optional {
			return nil, nil
		}
		return nil, err
	}
	return cloneToolDefs(catalog), nil
}

func (c *MCPClient) listTools(ctx context.Context) ([]ToolDef, error) {
	var catalog []ToolDef
	var cursor string
	seenCursors := make(map[string]struct{})
	seenNames := make(map[string]struct{})
	for {
		params := struct {
			Cursor string `json:"cursor,omitempty"`
		}{cursor}
		var page struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.rpc(ctx, "tools/list", params, &page); err != nil {
			return nil, err
		}
		if page.Tools == nil {
			return nil, fmt.Errorf("MCP server %q: tools/list result has no tools array", c.cfg.Name)
		}
		for _, tool := range page.Tools {
			if !validMCPToolName(tool.Name) {
				return nil, fmt.Errorf("MCP server %q: invalid tool name %q", c.cfg.Name, tool.Name)
			}
			if _, exists := seenNames[tool.Name]; exists {
				return nil, fmt.Errorf("MCP server %q: duplicate tool name %q", c.cfg.Name, tool.Name)
			}
			var schema map[string]any
			if err := decodeObject(tool.InputSchema, &schema); err != nil || schema["type"] != "object" {
				return nil, fmt.Errorf("MCP server %q: tool %q must declare an object input schema", c.cfg.Name, tool.Name)
			}
			seenNames[tool.Name] = struct{}{}
			catalog = append(catalog, ToolDef{Name: tool.Name, Description: tool.Description, Parameters: tool.InputSchema, Placeholder: "checking_info", LatencyClass: LatencySlow})
		}
		cursor = page.NextCursor
		if cursor == "" {
			return catalog, nil
		}
		if _, exists := seenCursors[cursor]; exists {
			return nil, fmt.Errorf("MCP server %q: tools/list repeated a pagination cursor", c.cfg.Name)
		}
		seenCursors[cursor] = struct{}{}
	}
}

func validMCPToolName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func (c *MCPClient) findTool(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, tool := range c.catalog {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func (c *MCPClient) definitions() []ToolDef {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneToolDefs(c.catalog)
}

func cloneToolDefs(defs []ToolDef) []ToolDef {
	if len(defs) == 0 {
		return nil
	}
	cloned := make([]ToolDef, len(defs))
	for i, def := range defs {
		def.Parameters = bytes.Clone(def.Parameters)
		cloned[i] = def
	}
	return cloned
}

// CallTool invokes an advertised tool and separates a remote tool error from a
// transport or JSON-RPC error.
func (c *MCPClient) CallTool(ctx context.Context, name string, arguments json.RawMessage) (output string, isError bool, err error) {
	if !c.findTool(name) {
		return "", false, fmt.Errorf("MCP server %q: tool %q is not advertised", c.cfg.Name, name)
	}
	return c.callTool(ctx, name, arguments)
}

func (c *MCPClient) callTool(ctx context.Context, name string, arguments json.RawMessage) (output string, isError bool, err error) {
	var object map[string]json.RawMessage
	if err := decodeObject(arguments, &object); err != nil {
		return "", false, fmt.Errorf("MCP tool arguments: %w", err)
	}
	params := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{name, arguments}
	var raw json.RawMessage
	if err := c.rpc(ctx, "tools/call", params, &raw); err != nil {
		return "", false, err
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Content == nil && len(result.StructuredContent) == 0 {
		return "", false, fmt.Errorf("MCP server %q: invalid tools/call result", c.cfg.Name)
	}
	if len(result.StructuredContent) == 0 && len(result.Content) != 0 {
		var text strings.Builder
		for i, block := range result.Content {
			if block.Type != "text" {
				return string(raw), result.IsError, nil
			}
			if i != 0 {
				text.WriteByte('\n')
			}
			text.WriteString(block.Text)
		}
		return text.String(), result.IsError, nil
	}
	return string(raw), result.IsError, nil
}

type mcpRPCResponse struct {
	Version string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *MCPClient) rpc(ctx context.Context, method string, params, result any) error {
	if err := c.exchange(ctx, method, params, result); err != nil {
		return fmt.Errorf("MCP server %q %s: %w", c.cfg.Name, method, err)
	}
	return nil
}

func (c *MCPClient) exchange(ctx context.Context, method string, params, result any) error {
	id := c.requestID.Add(1)
	payload, err := json.Marshal(struct {
		Version string `json:"jsonrpc"`
		ID      uint64 `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", id, method, params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if tok := strings.TrimSpace(c.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if c.cfg.BearerTokenEnv != "" {
		if envTok := strings.TrimSpace(config.ResolveEnvSecret(c.cfg.BearerTokenEnv, "")); envTok != "" {
			req.Header.Set("Authorization", "Bearer "+envTok)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var envelope mcpRPCResponse
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		envelope, err = readMCPEvent(resp.Body, id)
	} else {
		var raw []byte
		raw, err = io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes+1))
		if err == nil && len(raw) > mcpMaxResponseBytes {
			err = errors.New("response is too large")
		}
		if err == nil {
			err = json.Unmarshal(raw, &envelope)
		}
	}
	if err != nil {
		return err
	}
	if envelope.Version != "2.0" || envelope.ID != id {
		return errors.New("invalid JSON-RPC response version or request ID")
	}
	if envelope.Error != nil {
		return fmt.Errorf("JSON-RPC error %d: %s", envelope.Error.Code, envelope.Error.Message)
	}
	if len(envelope.Result) == 0 {
		return errors.New("JSON-RPC response has no result")
	}
	return json.Unmarshal(envelope.Result, result)
}

func readMCPEvent(body io.Reader, requestID uint64) (mcpRPCResponse, error) {
	scanner := bufio.NewScanner(io.LimitReader(body, mcpMaxResponseBytes))
	scanner.Buffer(make([]byte, 4096), mcpMaxResponseBytes)
	var data bytes.Buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) != 0 {
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				value, _ = bytes.CutPrefix(value, []byte(" "))
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.Write(value)
			}
			continue
		}
		if data.Len() == 0 {
			continue
		}
		var message mcpRPCResponse
		if err := json.Unmarshal(data.Bytes(), &message); err != nil {
			return message, err
		}
		if message.ID == requestID {
			return message, nil
		}
		data.Reset()
	}
	if err := scanner.Err(); err != nil {
		return mcpRPCResponse{}, err
	}
	return mcpRPCResponse{}, errors.New("event stream ended without the JSON-RPC response")
}
