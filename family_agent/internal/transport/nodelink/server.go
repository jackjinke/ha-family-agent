// Package nodelink implements the LAN WebSocket transport for ESP32-S3 voice nodes.
package nodelink

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
)

const (
	maxTurnAudioBytes     = 10 << 20
	maxWSFrameBytes       = 256 << 10
	maxAudioChunkPCMBytes = 8000 // 0.25 s at 16 kHz mono PCM16 (~10.7 KiB base64 WAV) for low-jitter ESP32 decoding.
	wsWriteWait           = 10 * time.Second
	defaultWSReadTimeout  = 60 * time.Second
)

type Deps struct {
	Collector             *Collector
	Nodes                 node.Manager
	Identity              identity.Resolver
	WakeVerifier          WakeVerifier
	Endpointer            EndpointDetector
	EndpointSoftSilenceMS int
	EndpointHardSilenceMS int
	Brain                 brain.Engine
	Speech                speech.Provider
	Language     string
	NodeTokens   map[string]string // Per-node Bearer tokens keyed by node_id.
	RequireMTLS  bool              // When true, only verified mTLS client certs are accepted.
	ReadTimeout  time.Duration     // Peer liveness read deadline; defaults to 60s.
	Clock        func() time.Time
}

type Server struct {
	deps     Deps
	upgrader websocket.Upgrader

	mu           sync.Mutex
	conns        map[string]*nodeConn // node_id -> active connection
	connWatchers map[string][]chan struct{}
}

func NewServer(deps Deps) *Server {
	if deps.Clock == nil {
		deps.Clock = time.Now
	}
	if deps.Language == "" {
		deps.Language = "zh-CN"
	}
	if deps.ReadTimeout <= 0 {
		deps.ReadTimeout = defaultWSReadTimeout
	}
	return &Server{
		deps: deps,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  8192,
			WriteBufferSize: 16384,
			CheckOrigin:     func(*http.Request) bool { return true },
		},
		conns:        make(map[string]*nodeConn),
		connWatchers: make(map[string][]chan struct{}),
	}
}

// IsConnected reports whether nodeID currently holds an active nodelink WebSocket.
func (s *Server) IsConnected(nodeID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.conns[nodeID]
	return c != nil
}

// SubscribeConnChanges returns a buffered channel notified whenever nodeID connects or disconnects.
func (s *Server) SubscribeConnChanges(nodeID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.connWatchers[nodeID] = append(s.connWatchers[nodeID], ch)
	s.mu.Unlock()
	unsubscribe := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		list := s.connWatchers[nodeID]
		for i, w := range list {
			if w == ch {
				s.connWatchers[nodeID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(s.connWatchers[nodeID]) == 0 {
			delete(s.connWatchers, nodeID)
		}
	}
	return ch, unsubscribe
}

func (s *Server) notifyConnWatchersLocked(nodeID string) {
	for _, ch := range s.connWatchers[nodeID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/node", s.handleNodeWS)
	mux.HandleFunc("POST /upload/wake", s.handleWakeUpload)
	return mux
}

func (s *Server) handleWakeUpload(w http.ResponseWriter, r *http.Request) {
	nodeID, ok := s.authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, `{"error":"node authentication required"}`, http.StatusUnauthorized)
		return
	}
	if _, exists := s.deps.Nodes.Profile(nodeID); !exists {
		http.Error(w, `{"error":"unknown node"}`, http.StatusForbidden)
		return
	}
	s.deps.Collector.HandleWakeUpload(w, r, nodeID)
}

func (s *Server) handleNodeWS(w http.ResponseWriter, r *http.Request) {

	nodeID, ok := s.authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, `{"error":"node authentication required"}`, http.StatusUnauthorized)
		return
	}
	profile, exists := s.deps.Nodes.Profile(nodeID)
	if !exists {
		http.Error(w, `{"error":"unknown node"}`, http.StatusForbidden)
		return
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.WarnContext(r.Context(), "nodelink upgrade failed", "node_id", nodeID, "error", err)
		return
	}

	conn := newNodeConn(s, ws, profile)
	s.registerConn(conn)
	mtlsAuth := r.TLS != nil && len(r.TLS.VerifiedChains) > 0
	slog.InfoContext(r.Context(), "nodelink node connected", "node_id", nodeID, "mtls", mtlsAuth, "remote", r.RemoteAddr)
	defer func() {
		conn.shutdown()
		s.unregisterConn(conn)
		_ = ws.Close()
		slog.InfoContext(r.Context(), "nodelink node disconnected", "node_id", nodeID)

	}()
	conn.readLoop(r.Context())
}

func (s *Server) authenticate(r *http.Request) (string, bool) {
	queryNodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))

	// 1. If a verified mTLS client certificate was presented, bind strictly to its CN.
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 0 {
		cn := strings.TrimSpace(r.TLS.VerifiedChains[0][0].Subject.CommonName)
		if cn != "" && (queryNodeID == "" || queryNodeID == cn) {
			if _, ok := s.deps.Nodes.Profile(cn); ok {
				return cn, true
			}
		}
		return "", false
	}
	if s.deps.RequireMTLS {
		return "", false
	}

	// 2. Per-node Bearer token authentication (fail closed unless bound in NodeTokens).
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" || len(s.deps.NodeTokens) == 0 {
		return "", false
	}
	if queryNodeID != "" {
		expected := s.deps.NodeTokens[queryNodeID]
		if expected != "" && subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1 {
			return queryNodeID, true
		}
		return "", false
	}
	var matched string
	for nid, expected := range s.deps.NodeTokens {
		if expected != "" && subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1 {
			if matched != "" {
				return "", false // ambiguous token without ?node_id
			}
			matched = nid
		}
	}
	return matched, matched != ""
}

// registerConn atomically updates connection ownership and node online state under s.mu
// so an expiring predecessor can never knock a freshly reconnected node offline.
func (s *Server) registerConn(c *nodeConn) {
	s.mu.Lock()
	prev := s.conns[c.profile.NodeID]
	s.conns[c.profile.NodeID] = c
	s.deps.Nodes.SetNodeOnline(c.profile.NodeID, true)
	s.notifyConnWatchersLocked(c.profile.NodeID)
	s.mu.Unlock()
	if prev != nil {
		prev.shutdown()
		_ = prev.ws.Close()
	}
}

func (s *Server) unregisterConn(c *nodeConn) {
	var wentOffline bool
	var groupID string
	var groupGen uint64
	s.mu.Lock()
	if s.conns[c.profile.NodeID] == c {
		delete(s.conns, c.profile.NodeID)
		s.deps.Nodes.SetNodeOnline(c.profile.NodeID, false)
		wentOffline = true
		groupID = c.profile.AcousticGroupID
		groupGen = s.deps.Nodes.GroupGeneration(groupID)
		s.notifyConnWatchersLocked(c.profile.NodeID)
	}
	s.mu.Unlock()
	if wentOffline && groupGen > 0 {
		s.broadcastGeneration(groupID, groupGen, "")
	}
}

func (s *Server) broadcastGeneration(groupID string, generation uint64, winnerNodeID string) {
	s.mu.Lock()
	var targets []*nodeConn
	for _, c := range s.conns {
		if c.profile.AcousticGroupID == groupID && (winnerNodeID == "" || c.profile.NodeID != winnerNodeID) {
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()
	for _, target := range targets {
		target.enqueueGeneration(generation, winnerNodeID)
	}
}
