package habridge

import (
	"net/http"
	"strings"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
)

func (s *Server) listMCPServers(w http.ResponseWriter, r *http.Request) {
	if s.deps.MCP == nil {
		writeJSON(w, http.StatusOK, map[string]any{"servers": []any{}})
		return
	}
	if r.URL.Query().Get("refresh") == "1" {
		if _, err := s.deps.MCP.Reload(r.Context(), false); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": s.deps.MCP.List()})
}

func (s *Server) upsertMCPServer(w http.ResponseWriter, r *http.Request) {
	if s.deps.MCP == nil {
		writeError(w, http.StatusServiceUnavailable, "MCP management is not enabled")
		return
	}
	var req struct {
		Name        string `json:"name"`
		Transport   string `json:"transport"`
		URL         string `json:"url"`
		BearerToken string `json:"bearer_token"`
		Optional    *bool  `json:"optional"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	optional := true
	if req.Optional != nil {
		optional = *req.Optional
	}
	status, err := s.deps.MCP.Upsert(r.Context(), config.MCPServerConfig{
		Name:        req.Name,
		Transport:   req.Transport,
		URL:         req.URL,
		BearerToken: req.BearerToken,
		Optional:    optional,
	})
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "probe failed") {
			code = http.StatusBadGateway
		}
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"server": status})
}

func (s *Server) deleteMCPServer(w http.ResponseWriter, r *http.Request) {
	if s.deps.MCP == nil {
		writeError(w, http.StatusServiceUnavailable, "MCP management is not enabled")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	deleted, err := s.deps.MCP.Delete(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "MCP server not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}
