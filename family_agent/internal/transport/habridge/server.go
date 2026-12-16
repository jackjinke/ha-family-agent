// Package habridge serves the Home Assistant integration and Ingress management API.
package habridge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
)

const (
	maxJSONBytes = 1 << 20
	maxSTTBytes  = 10 << 20
)

type Deps struct {
	DB                   *store.DB
	Nodes                node.Manager
	Identity             identity.Resolver
	Memory               memory.Store
	Scheduler            scheduler.Engine
	Brain                brain.Engine
	Speech               speech.Provider
	Bus                  homebus.Bus
	MCP                  *tools.MCPManager
	DeniedDomains        []string
	APIToken             string
	IngressUI            http.Handler
	DirectCollector      http.Handler
	IsTrustedIngressPeer func(remoteAddr string) bool
}
type Server struct {
	deps    Deps
	handler http.Handler
}

func NewServer(deps Deps) *Server {
	if deps.IsTrustedIngressPeer == nil {
		deps.IsTrustedIngressPeer = (&supervisorPeers{}).trusted
	}
	s := &Server{deps: deps}
	api := http.NewServeMux()
	api.HandleFunc("GET /api/v1/health", s.health)
	api.HandleFunc("POST /api/v1/turn/stream", s.turnStream)
	if deps.DirectCollector != nil {
		api.Handle("GET /api/v1/collector/direct", deps.DirectCollector)
	}
	api.HandleFunc("POST /api/v1/stt", s.stt)
	api.HandleFunc("POST /api/v1/tts", s.tts)
	api.HandleFunc("POST /api/v1/wake/claim", s.claimWake)
	api.HandleFunc("POST /api/v1/wake/release", s.releaseWake)
	api.HandleFunc("GET /api/v1/nodes", s.listNodes)
	api.HandleFunc("GET /api/v1/members", s.listMembers)
	api.HandleFunc("POST /api/v1/members", s.upsertMember)
	api.HandleFunc("GET /api/v1/voiceprints", s.listVoiceprints)
	api.HandleFunc("POST /api/v1/members/{member_id}/voiceprints", s.enrollVoiceprint)
	api.HandleFunc("DELETE /api/v1/voiceprints/{id}", s.deleteVoiceprint)
	api.HandleFunc("GET /api/v1/memories", s.listMemories)
	api.HandleFunc("GET /api/v1/schedules", s.listSchedules)
	api.HandleFunc("GET /api/v1/audit", s.listAudit)
	api.HandleFunc("GET /api/v1/mcp/servers", s.listMCPServers)
	api.HandleFunc("POST /api/v1/mcp/servers", s.upsertMCPServer)
	api.HandleFunc("DELETE /api/v1/mcp/servers/{name}", s.deleteMCPServer)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "bearer token required")
			return
		}
		api.ServeHTTP(w, r)
	})
	if deps.IngressUI != nil {
		mux.Handle("/", deps.IngressUI)
	}
	s.handler = mux
	return s
}

func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) authorized(r *http.Request) bool {
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if read && r.URL.Path == "/api/v1/health" {
		return true
	}
	if s.deps.APIToken != "" {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare([]byte(token), []byte(s.deps.APIToken)) == 1 {
			return true
		}
	}
	if r.Header.Get("X-Ingress-Path") == "" {
		return false
	}
	// Ingress may manage the hub, but cannot submit turns that assert HA user IDs.
	switch {
	case r.URL.Path == "/api/v1/members":
		if !read && r.Method != http.MethodPost {
			return false
		}
	case r.URL.Path == "/api/v1/voiceprints":
		if !read {
			return false
		}
	case strings.HasPrefix(r.URL.Path, "/api/v1/voiceprints/"):
		if r.Method != http.MethodDelete {
			return false
		}
	case strings.HasPrefix(r.URL.Path, "/api/v1/members/") && strings.HasSuffix(r.URL.Path, "/voiceprints"):
		if r.Method != http.MethodPost {
			return false
		}
	case r.URL.Path == "/api/v1/mcp/servers":
		if !read && r.Method != http.MethodPost {
			return false
		}
	case strings.HasPrefix(r.URL.Path, "/api/v1/mcp/servers/"):
		if r.Method != http.MethodDelete {
			return false
		}
	case r.URL.Path == "/api/v1/nodes", r.URL.Path == "/api/v1/memories", r.URL.Path == "/api/v1/schedules", r.URL.Path == "/api/v1/audit":
		if !read {
			return false
		}
	default:
		return false
	}
	return s.deps.IsTrustedIngressPeer(r.RemoteAddr)
}

// Requests on the published API port can forge headers but not the TCP peer.
type supervisorPeers struct {
	mu           sync.Mutex
	addresses    []netip.Addr
	refreshAfter time.Time
}

func (p *supervisorPeers) trusted(remoteAddr string) bool {
	peer, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !time.Now().Before(p.refreshAfter) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", "supervisor")
		cancel()
		if err != nil {
			p.addresses = nil
			p.refreshAfter = time.Now().Add(5 * time.Second)
			return false
		}
		for i := range addrs {
			addrs[i] = addrs[i].Unmap()
		}
		p.addresses = addrs
		p.refreshAfter = time.Now().Add(30 * time.Second)
	}
	return slices.Contains(p.addresses, peer.Addr().Unmap())
}

type pipelineSafetyResponse struct {
	Healthy               bool                   `json:"healthy"`
	Warnings              []string               `json:"warnings"`
	ExposedDeniedEntities []string               `json:"exposed_denied_entities"`
	Pipelines             []homebus.PipelineInfo `json:"pipelines"`
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	report, err := s.deps.Bus.CheckPipelineSafety(r.Context(), s.deps.DeniedDomains)
	if err != nil {
		slog.WarnContext(r.Context(), "checking Assist pipeline safety", "error", err)
		report.Healthy = false
		report.Warnings = append(report.Warnings, "Unable to verify Assist pipeline safety.")
	}
	writeJSON(w, http.StatusOK, struct {
		Status         string                 `json:"status"`
		PipelineSafety pipelineSafetyResponse `json:"pipeline_safety"`
	}{
		Status: "ok",
		PipelineSafety: pipelineSafetyResponse{
			Healthy:               report.Healthy,
			Warnings:              jsonList(report.Warnings),
			ExposedDeniedEntities: jsonList(report.ExposedDeniedEntities),
			Pipelines:             jsonList(report.Pipelines),
		},
	})
}

type TurnRequest struct {
	TurnID               string `json:"turn_id"`
	HAConversationID     string `json:"ha_conversation_id"`
	HAUserID             string `json:"ha_user_id"`
	SatelliteID          string `json:"satellite_id"`
	NodeID               string `json:"node_id"`
	DeviceID             string `json:"device_id"`
	LeaseID              string `json:"lease_id"`
	ContinuationVerified bool   `json:"continuation_verified"`
	Transcript           string `json:"transcript"`
}

func (s *Server) turnStream(w http.ResponseWriter, r *http.Request) {
	receivedAt := time.Now()
	var req TurnRequest
	if !readJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Transcript) == "" {
		writeError(w, http.StatusBadRequest, "transcript must not be empty")
		return
	}
	req.SatelliteID = strings.TrimSpace(req.SatelliteID)
	req.NodeID = strings.TrimSpace(req.NodeID)
	isSatellite := req.SatelliteID != "" || req.NodeID != ""
	profile, ok := s.turnNode(req)
	if !ok {
		writeError(w, http.StatusNotFound, "node or satellite is not configured")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	turnID := req.TurnID
	if turnID == "" {
		turnID = domain.NewULID(receivedAt)
	}

	turnCtx, cancelTurn := context.WithCancel(r.Context())
	defer cancelTurn()
	var heartbeatDone <-chan struct{}
	if req.LeaseID != "" {
		ttl, ok := s.deps.Nodes.RenewLeaseWithTTL(req.LeaseID)
		if !ok {
			writeError(w, http.StatusConflict, "wake lease expired or inactive")
			return
		}
		heartbeatDone = s.heartbeat(turnCtx, cancelTurn, req.LeaseID, max(10*time.Millisecond, ttl/3))
	}
	// Stock satellites reuse an HA entity context that does not identify the speaker.
	var haUserID string
	var continuationVerified bool
	if !isSatellite {
		haUserID = strings.TrimSpace(req.HAUserID)
		continuationVerified = req.ContinuationVerified && haUserID != ""
	}
	speaker := s.deps.Identity.Resolve(turnCtx, identity.IdentityInput{Node: profile, HAUserID: haUserID, TurnID: turnID})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	events := s.deps.Brain.RunTurn(turnCtx, brain.TurnInput{
		TurnID:               turnID,
		HAConversationID:     req.HAConversationID,
		HAUserID:             haUserID,
		ContinuationVerified: continuationVerified,
		LeaseID:              req.LeaseID,
		Node:                 profile,
		Speaker:              speaker,
		Transcript:           req.Transcript,
		ReceivedAt:           receivedAt,
		TransportMode:        "ha_bridge",
	})
	outcome := streamEvents(turnCtx, w, events, haUserID != "")
	cancelTurn()
	if heartbeatDone != nil {
		<-heartbeatDone
	}
	s.deps.Brain.AcknowledgePlayback(turnID, outcome)
}

func (s *Server) turnNode(req TurnRequest) (domain.NodeProfile, bool) {
	if req.NodeID != "" {
		if profile, ok := s.deps.Nodes.Profile(req.NodeID); ok {
			return profile, true
		}
	}
	if req.SatelliteID != "" {
		return s.deps.Nodes.ProfileByAssistEntity(req.SatelliteID)
	}
	if req.NodeID != "" {
		return domain.NodeProfile{}, false
	}
	// An HA UI chat has no physical room and cannot establish member presence.
	return domain.NodeProfile{PrivacyLevel: domain.PrivacyPublic, DefaultSpeechPace: "normal"}, true
}

func (s *Server) heartbeat(ctx context.Context, cancelTurn context.CancelFunc, leaseID string, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	ticker := time.NewTicker(interval)
	go func() {
		defer close(done)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				if !s.deps.Nodes.RenewLease(leaseID) {
					cancelTurn()
					return
				}
			}
		}
	}()
	return done
}

func streamEvents(ctx context.Context, w http.ResponseWriter, events <-chan brain.TurnEvent, supportsContinuation bool) brain.PlaybackOutcome {
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return playbackOutcome(ctx, err)
	}
	var eventErr error
	for {
		select {
		case <-ctx.Done():
			return playbackOutcome(ctx, eventErr)
		case event, ok := <-events:
			if !ok || ctx.Err() != nil {
				return playbackOutcome(ctx, eventErr)
			}
			if event.Kind == brain.EventError {
				eventErr = event.Err
				if eventErr == nil {
					eventErr = errors.New("turn generation failed")
				}
				event.Err = eventErr
			}
			if err := writeEvent(w, event, supportsContinuation); err != nil {
				return playbackOutcome(ctx, err)
			}
			if err := controller.Flush(); err != nil {
				return playbackOutcome(ctx, err)
			}
		}
	}
}

func playbackOutcome(ctx context.Context, err error) brain.PlaybackOutcome {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return brain.PlaybackOutcome{Status: brain.PlaybackCancelled, Err: ctxErr}
	}
	if err != nil {
		return brain.PlaybackOutcome{Status: brain.PlaybackFailed, Err: err}
	}
	return brain.PlaybackOutcome{Status: brain.PlaybackUnobserved}
}

func writeEvent(w http.ResponseWriter, event brain.TurnEvent, supportsContinuation bool) error {
	var data any
	switch event.Kind {
	case brain.EventPlaceholder:
		data = map[string]string{"key": event.PlaceholderKey, "text": event.Text}
	case brain.EventTextClause:
		data = map[string]string{"text": event.Text}
	case brain.EventToolStarted:
		data = map[string]string{"tool_name": event.ToolName}
	case brain.EventContinueConversation:
		data = map[string]bool{"continue": supportsContinuation && event.Continue}
	case brain.EventGenerationDone:
		if event.Audit == nil {
			return errors.New("generation_done is missing its audit")
		}
		data = map[string]string{
			"turn_id":             event.Audit.TurnID,
			"hub_conversation_id": event.Audit.HubConversationID,
			"status":              string(event.Audit.GenerationStatus),
			"node_id":             event.Audit.NodeID,
			"room_id":             event.Audit.RoomID,
			"speaker_kind":        string(event.Audit.SpeakerKind),
		}
	case brain.EventError:
		data = map[string]string{"error": event.Err.Error()}
	default:
		return fmt.Errorf("invalid turn event %q", event.Kind)
	}
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Kind, body)
	return err
}

func (s *Server) stt(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSTTBytes))
	if err != nil {
		writeBodyError(w, err, "could not read audio")
		return
	}
	if speech.IsWAV(body) {
		body, err = speech.StripWAVHeader(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "WAV audio must be 16 kHz mono PCM16")
			return
		}
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "audio must not be empty")
		return
	}
	text, err := s.deps.Speech.Transcribe(r.Context(), body, r.URL.Query().Get("language"))
	if err != nil {
		requestFailure(w, r, http.StatusBadGateway, "transcribe audio", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

func (s *Server) tts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
		Pace string `json:"pace"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeError(w, http.StatusBadRequest, "text must not be empty")
		return
	}
	if req.Pace == "" {
		req.Pace = "normal"
	}
	if req.Pace != "normal" && req.Pace != "clear_slow" {
		writeError(w, http.StatusBadRequest, "invalid speech pace")
		return
	}
	wav, hit, err := synthesize(r.Context(), s.deps.Speech, req.Text, req.Pace)
	if err != nil {
		requestFailure(w, r, http.StatusBadGateway, "synthesize speech", err)
		return
	}
	cache := "miss"
	if hit {
		cache = "hit"
	}
	w.Header().Set("X-Placeholder-Cache", cache)
	w.Header().Set("Content-Type", "audio/wav")
	if _, err := w.Write(wav); err != nil {
		slog.DebugContext(r.Context(), "writing synthesized audio", "error", err)
	}
}

func synthesize(ctx context.Context, provider speech.Provider, text, pace string) ([]byte, bool, error) {
	if reporting, ok := provider.(interface {
		SynthesizeWithCacheStatus(context.Context, string, string) ([]byte, bool, error)
	}); ok {
		return reporting.SynthesizeWithCacheStatus(ctx, text, pace)
	}
	// A provider without cache status can still expose the built-in placeholders by key.
	for _, key := range [...]string{"checking_info", "checking_device", "thinking"} {
		if phrase, ok := provider.PlaceholderText(key); ok && phrase == text {
			if wav, _, hit := provider.CachedPlaceholder(key); hit {
				return wav, true, ctx.Err()
			}
		}
	}
	wav, err := provider.Synthesize(ctx, text, pace)
	return wav, false, err
}

func (s *Server) claimWake(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID          string  `json:"node_id"`
		AcousticGroupID string  `json:"acoustic_group_id"`
		SpeechRMSdB     float64 `json:"speech_rms_db"`
		NoiseFloordB    float64 `json:"noise_floor_db"`
	}
	receivedAt := time.Now()
	if !readJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.NodeID) == "" {
		writeError(w, http.StatusBadRequest, "node_id must not be empty")
		return
	}
	result, err := s.deps.Nodes.ClaimWake(r.Context(), node.WakeClaim{
		NodeID: req.NodeID, AcousticGroupID: req.AcousticGroupID,
		SpeechRMSdB: req.SpeechRMSdB, NoiseFloordB: req.NoiseFloordB, ReceivedAt: receivedAt,
	})
	if err != nil {
		requestFailure(w, r, http.StatusBadRequest, "claim wake lease", err)
		return
	}
	if r.Context().Err() != nil {
		if result.Won {
			s.deps.Nodes.ReleaseLease(result.LeaseID)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		if result.Won {
			s.deps.Nodes.ReleaseLease(result.LeaseID)
		}
		slog.DebugContext(r.Context(), "writing wake lease", "error", err)
	}
}

func (s *Server) releaseWake(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LeaseID string `json:"lease_id"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.LeaseID) == "" {
		writeError(w, http.StatusBadRequest, "lease_id must not be empty")
		return
	}
	s.deps.Nodes.ReleaseLease(req.LeaseID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request) {
	profiles := s.deps.Nodes.ListProfiles()
	type snapshotBus interface {
		HomeSnapshot(context.Context, time.Duration) (*homebus.HomeSnapshot, error)
	}
	if sb, ok := s.deps.Bus.(snapshotBus); ok {
		if snap, err := sb.HomeSnapshot(r.Context(), 15*time.Second); err == nil && snap != nil {
			for i := range profiles {
				if area := snap.ResolveNodeArea(profiles[i].NodeID, profiles[i].AssistEntityID, profiles[i].HAAreaID); area.AreaID != "" {
					profiles[i].HAAreaID = area.AreaID
					profiles[i].RoomID = area.AreaID
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, jsonList(profiles))
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request) {
	members, err := s.deps.Identity.ListMembers(r.Context())
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "list members", err)
		return
	}
	writeJSON(w, http.StatusOK, jsonList(members))
}

func (s *Server) upsertMember(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MemberID              string      `json:"member_id"`
		DisplayName           string      `json:"display_name"`
		Role                  domain.Role `json:"role"`
		HAUserID              string      `json:"ha_user_id"`
		RoomPresenceEntity    string      `json:"room_presence_entity"`
		FallbackNotifyService string      `json:"fallback_notify_service"`
		SpeechPace            string      `json:"speech_pace"`
		VADSilenceMS          int         `json:"vad_silence_ms"`
		Active                *bool       `json:"active"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.MemberID) == "" || !req.Role.Valid() || req.Role == domain.RoleUnenrolled {
		writeError(w, http.StatusBadRequest, "member_id and an enrolled member role are required")
		return
	}
	member := identity.MemberRecord{
		MemberID: req.MemberID, DisplayName: req.DisplayName, Role: req.Role, HAUserID: req.HAUserID,
		RoomPresenceEntity: req.RoomPresenceEntity, FallbackNotifyService: req.FallbackNotifyService,
		SpeechPace: req.SpeechPace, VADSilenceMS: req.VADSilenceMS, Active: req.Active == nil || *req.Active,
	}
	if err := s.deps.Identity.UpsertMember(r.Context(), member); err != nil {
		requestFailure(w, r, http.StatusBadRequest, "save member", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type voiceprintManager interface {
	EnrollSampleWithSource(ctx context.Context, memberID string, pcm16k []byte, sourceArtifact string) (identity.VoiceprintRecord, error)
	ListVoiceprints(ctx context.Context) ([]identity.VoiceprintRecord, error)
	DeleteVoiceprint(ctx context.Context, id int64) (bool, error)
}

func (s *Server) listVoiceprints(w http.ResponseWriter, r *http.Request) {
	vp, ok := s.deps.Identity.(voiceprintManager)
	if !ok {
		writeJSON(w, http.StatusOK, []identity.VoiceprintRecord{})
		return
	}
	records, err := vp.ListVoiceprints(r.Context())
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "list voiceprints", err)
		return
	}
	writeJSON(w, http.StatusOK, jsonList(records))
}

func (s *Server) enrollVoiceprint(w http.ResponseWriter, r *http.Request) {
	vp, ok := s.deps.Identity.(voiceprintManager)
	if !ok {
		writeError(w, http.StatusNotImplemented, "voiceprint enrollment unavailable")
		return
	}
	memberID := r.PathValue("member_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSTTBytes+1))
	if err != nil {
		requestFailure(w, r, http.StatusBadRequest, "read voiceprint sample", err)
		return
	}
	if len(raw) > maxSTTBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "voiceprint sample exceeds maximum size")
		return
	}
	pcm := raw
	if strings.HasPrefix(r.Header.Get("Content-Type"), "audio/wav") && !speech.IsWAV(raw) {
		writeError(w, http.StatusBadRequest, "invalid WAV sample")
		return
	}
	if speech.IsWAV(raw) {
		normalized, nerr := speech.NormalizeWAVTo16kMonoPCM16(raw)
		if nerr != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid WAV sample: %v", nerr))
			return
		}
		pcm, err = speech.StripWAVHeader(normalized)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("strip WAV header: %v", err))
			return
		}
	}
	rec, err := vp.EnrollSampleWithSource(r.Context(), memberID, pcm, r.Header.Get("X-Source-Artifact"))
	if err != nil {
		requestFailure(w, r, http.StatusBadRequest, "enroll voiceprint", err)
		return
	}
	writeJSON(w, http.StatusCreated, rec)
}

func (s *Server) deleteVoiceprint(w http.ResponseWriter, r *http.Request) {
	vp, ok := s.deps.Identity.(voiceprintManager)
	if !ok {
		writeError(w, http.StatusNotImplemented, "voiceprint management unavailable")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid voiceprint id")
		return
	}
	deleted, err := vp.DeleteVoiceprint(r.Context(), id)
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "delete voiceprint", err)
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "voiceprint not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) listMemories(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	scope := domain.MemoryScope(query.Get("scope"))
	if scope == "" {
		scope = domain.ScopeHousehold
	}
	owner := query.Get("owner_id")
	if owner == "" && scope == domain.ScopeHousehold {
		owner = "household"
	}
	if !scope.Valid() || owner == "" {
		writeError(w, http.StatusBadRequest, "a valid scope and owner_id are required")
		return
	}
	var includePrivate bool
	if raw := query.Get("include_private"); raw != "" {
		var err error
		includePrivate, err = strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_private must be a boolean")
			return
		}
	}
	memories, err := s.deps.Memory.ListActive(r.Context(), scope, owner, includePrivate, 100)
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "list memories", err)
		return
	}
	writeJSON(w, http.StatusOK, jsonList(memories))
}

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	schedules, err := s.deps.Scheduler.List(r.Context(), scheduler.ListFilter{
		IncludeInactive: true, Visibility: scheduler.ScheduleVisibility{ExcludePrivate: true},
	})
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "list schedules", err)
		return
	}
	writeJSON(w, http.StatusOK, jsonList(schedules))
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 500 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 500")
			return
		}
	}
	turns, err := s.deps.DB.ListTurnAudits(r.Context(), limit)
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "list turn audits", err)
		return
	}
	tools, err := s.deps.DB.ListRecentToolAudits(r.Context(), limit)
	if err != nil {
		requestFailure(w, r, http.StatusInternalServerError, "list tool audits", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Turns []store.TurnAuditRecord `json:"turns"`
		Tools []store.ToolAuditRecord `json:"tools"`
	}{Turns: jsonList(turns), Tools: jsonList(tools)})
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBytes))
	if err := decoder.Decode(dst); err != nil {
		writeBodyError(w, err, "invalid JSON request")
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		writeBodyError(w, err, "request must contain exactly one JSON value")
		return false
	}
	return true
}

func writeBodyError(w http.ResponseWriter, err error, message string) {
	var sizeErr *http.MaxBytesError
	if errors.As(err, &sizeErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body is too large")
		return
	}
	writeError(w, http.StatusBadRequest, message)
}

func requestFailure(w http.ResponseWriter, r *http.Request, status int, action string, err error) {
	if r.Context().Err() == nil {
		slog.WarnContext(r.Context(), "bridge request failed", "action", action, "error", err)
		writeError(w, status, "could not "+action)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Debug("writing bridge response", "error", err)
	}
}

func jsonList[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}
