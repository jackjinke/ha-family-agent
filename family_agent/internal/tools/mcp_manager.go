package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

// MCPServerStatus summarizes one configured MCP server and its live discovered tools.
type MCPServerStatus struct {
	Name      string   `json:"name"`
	Source    string   `json:"source"` // "config" or "integration"
	Transport string   `json:"transport"`
	URL       string   `json:"url"`
	Optional  bool     `json:"optional"`
	HasToken  bool     `json:"has_token"`
	Connected bool     `json:"connected"`
	Tools     []string `json:"tools"`
	Error     string   `json:"error,omitempty"`
}

// MCPManager merges static hub.yaml MCP servers with dynamic SQLite MCP servers
// configured via the Home Assistant integration or REST API, refreshing DefaultRegistry live.
type MCPManager struct {
	db       *store.DB
	reg      *DefaultRegistry
	static   []config.MCPServerConfig
	http     *http.Client
	mu       sync.Mutex
	statuses []MCPServerStatus
}

func NewMCPManager(db *store.DB, reg *DefaultRegistry, static []config.MCPServerConfig, httpClient *http.Client) *MCPManager {
	return &MCPManager{
		db:     db,
		reg:    reg,
		static: slices.Clone(static),
		http:   httpClient,
	}
}

// Reload discovers tools across all static + SQLite MCP servers and atomically swaps
// the active client list on DefaultRegistry. Required static servers fail startup if unreachable.
func (m *MCPManager) Reload(ctx context.Context, failOnRequiredStatic bool) ([]MCPServerStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloadLocked(ctx, failOnRequiredStatic)
}

func (m *MCPManager) reloadLocked(ctx context.Context, failOnRequiredStatic bool) ([]MCPServerStatus, error) {
	var dynamic []store.MCPServerRecord
	if m.db != nil {
		var err error
		dynamic, err = m.db.ListMCPServers(ctx)
		if err != nil {
			return nil, err
		}
	}

	type entry struct {
		cfg      config.MCPServerConfig
		source   string
		hasToken bool
	}
	seen := make(map[string]struct{}, len(m.static)+len(dynamic))
	entries := make([]entry, 0, len(m.static)+len(dynamic))
	for _, s := range m.static {
		if s.Transport == "" {
			s.Transport = "http"
		}
		seen[s.Name] = struct{}{}
		entries = append(entries, entry{
			cfg:      s,
			source:   "config",
			hasToken: s.BearerToken != "" || s.BearerTokenEnv != "",
		})
	}
	for _, rec := range dynamic {
		if _, dup := seen[rec.Name]; dup {
			continue
		}
		seen[rec.Name] = struct{}{}
		entries = append(entries, entry{
			cfg: config.MCPServerConfig{
				Name:        rec.Name,
				Transport:   rec.Transport,
				URL:         rec.URL,
				Optional:    rec.Optional,
				BearerToken: rec.BearerToken,
			},
			source:   "integration",
			hasToken: rec.BearerToken != "",
		})
	}

	clients := make([]*MCPClient, 0, len(entries))
	statuses := make([]MCPServerStatus, 0, len(entries))
	for _, e := range entries {
		cfg := e.cfg
		// Probe with Optional=false so we capture the concrete error for diagnostics.
		probeCfg := cfg
		probeCfg.Optional = false
		client := NewMCPClient(probeCfg, m.http)
		defs, err := client.ListTools(ctx)
		st := MCPServerStatus{
			Name:      cfg.Name,
			Source:    e.source,
			Transport: cfg.Transport,
			URL:       cfg.URL,
			Optional:  cfg.Optional,
			HasToken:  e.hasToken,
			Tools:     []string{},
		}
		if err != nil {
			if failOnRequiredStatic && e.source == "config" && !cfg.Optional {
				return nil, fmt.Errorf("discover required MCP server %q: %w", cfg.Name, err)
			}
			slog.WarnContext(ctx, "MCP server unavailable", "server", cfg.Name, "source", e.source, "error", err)
			st.Error = err.Error()
		} else {
			st.Connected = true
			for _, d := range defs {
				st.Tools = append(st.Tools, d.Name)
			}
			clients = append(clients, client)
		}
		statuses = append(statuses, st)
	}
	if m.reg != nil {
		m.reg.SetMCPClients(clients)
	}
	m.statuses = statuses
	return slices.Clone(statuses), nil
}

// List returns the latest known status of every static + dynamic MCP server.
func (m *MCPManager) List() []MCPServerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statuses == nil {
		return []MCPServerStatus{}
	}
	out := make([]MCPServerStatus, len(m.statuses))
	for i, st := range m.statuses {
		st.Tools = slices.Clone(st.Tools)
		out[i] = st
	}
	return out
}

// Upsert validates, probes, persists, and live-reloads a dynamic MCP server.
func (m *MCPManager) Upsert(ctx context.Context, cfg config.MCPServerConfig) (MCPServerStatus, error) {
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.URL = strings.TrimSpace(cfg.URL)
	cfg.BearerToken = strings.TrimSpace(cfg.BearerToken)
	if cfg.Transport == "" {
		cfg.Transport = "http"
	}
	if !validMCPToolName(cfg.Name) {
		return MCPServerStatus{}, errors.New("MCP server name must be 1-64 characters of [A-Za-z0-9_-]")
	}
	if cfg.Transport != "http" {
		return MCPServerStatus{}, fmt.Errorf("unsupported MCP transport %q (only http is supported)", cfg.Transport)
	}
	parsed, err := url.Parse(cfg.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return MCPServerStatus{}, errors.New("MCP server url must be a valid http:// or https:// URL")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.static {
		if s.Name == cfg.Name {
			return MCPServerStatus{}, fmt.Errorf("MCP server %q is defined statically in hub.yaml", cfg.Name)
		}
	}
	if m.db == nil {
		return MCPServerStatus{}, errors.New("MCP dynamic persistence unavailable")
	}

	// Probe immediately so bad endpoints fail fast when optional=false (and still inform caller when optional=true).
	probeCfg := cfg
	probeCfg.Optional = false
	probeClient := NewMCPClient(probeCfg, m.http)
	if _, err := probeClient.ListTools(ctx); err != nil && !cfg.Optional {
		return MCPServerStatus{}, fmt.Errorf("MCP server probe failed: %w", err)
	}

	if err := m.db.UpsertMCPServer(ctx, store.MCPServerRecord{
		Name:        cfg.Name,
		Transport:   cfg.Transport,
		URL:         cfg.URL,
		BearerToken: cfg.BearerToken,
		Optional:    cfg.Optional,
		UpdatedAt:   time.Now(),
	}); err != nil {
		return MCPServerStatus{}, err
	}
	statuses, err := m.reloadLocked(ctx, false)
	if err != nil {
		return MCPServerStatus{}, err
	}
	for _, st := range statuses {
		if st.Name == cfg.Name {
			return st, nil
		}
	}
	return MCPServerStatus{Name: cfg.Name, URL: cfg.URL, Transport: cfg.Transport, Source: "integration", Tools: []string{}}, nil
}

// Delete removes a dynamically configured MCP server and live-reloads DefaultRegistry.
func (m *MCPManager) Delete(ctx context.Context, name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, errors.New("MCP server name is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.static {
		if s.Name == name {
			return false, fmt.Errorf("MCP server %q is defined statically in hub.yaml and cannot be removed via API", name)
		}
	}
	if m.db == nil {
		return false, errors.New("MCP dynamic persistence unavailable")
	}
	deleted, err := m.db.DeleteMCPServer(ctx, name)
	if err != nil {
		return false, err
	}
	if deleted {
		_, _ = m.reloadLocked(ctx, false)
	}
	return deleted, nil
}
