package nodelink

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
)

type inboundMessage struct {
	Type                string   `json:"type"`
	NodeID              string   `json:"node_id"`
	Board               string   `json:"board"`
	FirmwareVersion     string   `json:"firmware_version"`
	LocalCues           []string `json:"local_cues"`
	ClaimID             uint32   `json:"claim_id"`
	ReqID               uint32   `json:"req_id"`
	WakeWord            string   `json:"wake_word"`
	Confidence          string   `json:"confidence"`
	PCM16               string   `json:"pcm16_b64"`
	ProbeUnavailable    bool     `json:"probe_unavailable"`
	SpeechRMSdB         *float64 `json:"speech_rms_db"`
	RMSdBFS             *float64 `json:"rms_dbfs"`
	NoiseFloordB        *float64 `json:"noise_floor_db"`
	SNRdB               *float64 `json:"snr_db"`
	ClientTSMS          int64    `json:"client_ts_ms"`
	HubConversationID   string   `json:"hub_conversation_id"`
	LeaseID             string   `json:"lease_id"`
	Generation          uint64   `json:"generation"`
	LeaseGeneration     uint64   `json:"lease_generation"`
	TurnID              string   `json:"turn_id"`
	AnnounceID          string   `json:"announce_id"`
	Language            string   `json:"language"`
	WakeOnly            bool     `json:"wake_only"`
	LocalAckPlayed      bool     `json:"local_ack_played"`
	LocalThinkingPlayed bool     `json:"local_thinking_played"`
	SilentAck           bool     `json:"silent_ack"`
	Status              string   `json:"status"`
	Reason              string   `json:"reason"`
}

type nodeConn struct {
	server  *Server
	ws      *websocket.Conn
	profile domain.NodeProfile

	writeMu sync.Mutex

	mu            sync.Mutex
	closed        bool
	board         string
	localCues     map[string]bool
	claimCancel      context.CancelFunc
	turnCancel       context.CancelFunc
	hbCancel         context.CancelFunc
	expiryCancel     context.CancelFunc
	endpointCancel   context.CancelFunc
	activeLeaseID    string
	activeGen        uint64
	activeTurnID     string
	activeConvID     string
	activeFollow     bool
	activeSoftFollow bool
	awaitingAudio    bool
	audioOverflow    bool
	audioBuf         []byte
	capture          *interaction // protected by mu until transferred to the collector
	speaker          speakerCheck

	pendingAckTurnID    string
	pendingAckLeaseID   string
	pendingAckGen       uint64
	pendingAckConvID    string
	pendingContinue     bool
	pendingSoftFollow   bool
	pendingFollowWaitMS int
	pendingAckWakeOnly  bool
	armedTurnID         string
	armedConvID         string
	armedLeaseID        string
	armedGen            uint64
	armedSoftFollow     bool
	armedFollowWaitMS   int
	priorFollowUpTurnID string
	activeAnnounceID    string
	announceAckCh       chan announceResult

	genMu         sync.Mutex
	pendingGen    uint64
	pendingWinner string
	genNotifyCh   chan struct{}
}

func newNodeConn(server *Server, ws *websocket.Conn, profile domain.NodeProfile) *nodeConn {
	return &nodeConn{
		server:      server,
		ws:          ws,
		profile:     profile,
		genNotifyCh: make(chan struct{}, 1),
	}
}

func (c *nodeConn) enqueueGeneration(generation uint64, winnerNodeID string) {
	c.genMu.Lock()
	if generation <= c.pendingGen {
		c.genMu.Unlock()
		return
	}
	c.pendingGen = generation
	c.pendingWinner = winnerNodeID
	c.genMu.Unlock()
	select {
	case c.genNotifyCh <- struct{}{}:
	default:
	}
}
func (c *nodeConn) writeJSON(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return c.ws.WriteJSON(v)
}

func (c *nodeConn) writePing() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait))
}

func (c *nodeConn) sendError(code, message string) {
	_ = c.writeJSON(map[string]any{"type": "error", "code": code, "message": message})
}

func (c *nodeConn) sendTurnError(turnID string, gen uint64, code, message string) {
	payload := map[string]any{
		"type":    "error",
		"code":    code,
		"message": message,
	}
	if turnID != "" {
		payload["turn_id"] = turnID
	}
	if gen > 0 {
		payload["generation"] = gen
	}
	_ = c.writeJSON(payload)
}

func (c *nodeConn) readLoop(ctx context.Context) {
	readTimeout := c.server.deps.ReadTimeout
	c.ws.SetReadLimit(maxWSFrameBytes)
	_ = c.ws.SetReadDeadline(time.Now().Add(readTimeout))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(readTimeout))
	})

	pingCtx, cancelPing := context.WithCancel(ctx)
	defer cancelPing()
	go func() {
		interval := max(50*time.Millisecond, readTimeout/2)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-ticker.C:
				if err := c.writePing(); err != nil {
					_ = c.ws.Close()
					return
				}
			}
		}
	}()
	go func() {
		var sentGen uint64
		for {
			select {
			case <-pingCtx.Done():
				return
			case <-c.genNotifyCh:
				c.genMu.Lock()
				gen := c.pendingGen
				winner := c.pendingWinner
				c.genMu.Unlock()
				if gen <= sentGen {
					continue
				}
				sentGen = gen
				_ = c.writeJSON(map[string]any{
					"type":           "generation_update",
					"group_id":       c.profile.AcousticGroupID,
					"generation":     gen,
					"winner_node_id": winner,
				})
			}
		}
	}()

	for {
		_ = c.ws.SetReadDeadline(time.Now().Add(readTimeout))
		msgType, payload, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if msgType == websocket.BinaryMessage {
			c.appendAudio(payload)
			continue
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var msg inboundMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			c.sendError("invalid_json", "malformed JSON frame")
			continue
		}
		switch msg.Type {
		case "hello":
			c.handleHello(msg)
		case "wake_claim":
			c.handleWakeClaim(ctx, msg)
		case "wake_probe":
			c.handleWakeProbe(ctx, msg)
		case "follow_up_start":
			c.handleFollowUpStart(ctx, msg)
		case "audio_end":
			c.handleAudioEnd(ctx, msg)
		case "turn_cancel":
			c.handleTurnCancel(msg)
		case "playback_ack":
			c.handlePlaybackAck(msg)
		case "announce_ack":
			c.handleAnnounceAck(msg)
		case "heartbeat":
			c.handleHeartbeat(msg)
		default:
			c.sendError("unknown_type", "unsupported message type")
		}
	}
}

func (c *nodeConn) handleHello(msg inboundMessage) {
	if msg.NodeID != "" && msg.NodeID != c.profile.NodeID {
		c.sendError("node_mismatch", "hello node_id does not match authenticated node")
		return
	}
	board := strings.TrimSpace(msg.Board)
	if !deviceIDPattern.MatchString(board) {
		board = ""
	}
	var cues map[string]bool
	if len(msg.LocalCues) > 0 {
		cues = make(map[string]bool, len(msg.LocalCues))
		for _, k := range msg.LocalCues {
			if k = strings.TrimSpace(k); k != "" {
				cues[k] = true
			}
		}
	}
	if board != "" || cues != nil {
		c.mu.Lock()
		if board != "" {
			c.board = board
		}
		if cues != nil {
			c.localCues = cues
		}
		c.mu.Unlock()
	}
	_ = c.writeJSON(map[string]any{
		"type":       "hello_ack",
		"node_id":    c.profile.NodeID,
		"group_id":   c.profile.AcousticGroupID,
		"generation": c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID),
	})
}

func (c *nodeConn) hasLocalCue(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.localCues[key]
}

func (c *nodeConn) handleWakeClaim(parentCtx context.Context, msg inboundMessage) {
	if msg.NodeID != "" && msg.NodeID != c.profile.NodeID {
		c.sendError("node_mismatch", "wake_claim node_id does not match authenticated node")
		return
	}
	// Fresh wake ALWAYS disarms prior follow-up context and cancels any in-flight claim/turn without self-cooldown.
	c.cancelInFlightWithCooldown(true, false)

	msg.Confidence = cmp.Or(msg.Confidence, "confident")
	var probePCM []byte
	if msg.PCM16 != "" {
		var err error
		probePCM, err = decodeWakeProbePCM(msg.PCM16)
		if err != nil {
			if msg.Confidence == "candidate" {
				_ = c.writeJSON(map[string]any{
					"type":     "wake_yield",
					"reason":   "invalid_probe",
					"claim_id": msg.ClaimID,
				})
				return
			}
			slog.DebugContext(parentCtx, "nodelink ignored invalid wake claim probe", "node_id", c.profile.NodeID, "error", err)
		}
	}

	claimCtx, cancel := context.WithCancel(parentCtx)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return
	}
	c.claimCancel = cancel
	c.mu.Unlock()

	var speechRMS, noiseFloor float64
	switch {
	case msg.SpeechRMSdB != nil && msg.NoiseFloordB != nil:
		speechRMS, noiseFloor = *msg.SpeechRMSdB, *msg.NoiseFloordB
	case msg.RMSdBFS != nil && msg.NoiseFloordB != nil:
		speechRMS, noiseFloor = *msg.RMSdBFS, *msg.NoiseFloordB
	case msg.SNRdB != nil:
		speechRMS, noiseFloor = *msg.SNRdB, 0
	case msg.SpeechRMSdB != nil:
		speechRMS, noiseFloor = *msg.SpeechRMSdB, 0
	case msg.RMSdBFS != nil:
		speechRMS, noiseFloor = *msg.RMSdBFS, 0
	}

	claim := node.WakeClaim{
		NodeID:          c.profile.NodeID,
		AcousticGroupID: c.profile.AcousticGroupID,
		SpeechRMSdB:     speechRMS,
		NoiseFloordB:    noiseFloor,
		ReceivedAt:      c.server.deps.Clock(),
	}

	go func() {
		defer cancel()
		yield := func(reason string) {
			resp := map[string]any{
				"type":           "wake_yield",
				"node_id":        c.profile.NodeID,
				"group_id":       c.profile.AcousticGroupID,
				"winner_node_id": "",
				"generation":     c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID),
				"reason":         reason,
			}
			if msg.ClaimID != 0 {
				resp["claim_id"] = msg.ClaimID
			}
			_ = c.writeJSON(resp)
		}
		var verifyReason string
		if verifier := c.server.deps.WakeVerifier; verifier != nil {
			if msg.Confidence != "candidate" && len(probePCM) == 0 && !msg.ProbeUnavailable {
				if planner, ok := verifier.(interface {
					NeedsProbe(context.Context, domain.NodeProfile, string) bool
				}); ok && planner.NeedsProbe(claimCtx, c.profile, msg.Confidence) {
					if claimCtx.Err() != nil {
						return
					}
					resp := map[string]any{"type": "wake_need_probe"}
					if msg.ClaimID != 0 {
						resp["claim_id"] = msg.ClaimID
					}
					if c.writeJSON(resp) == nil {
						slog.InfoContext(claimCtx, "nodelink wake probe requested",
							"node_id", c.profile.NodeID, "claim_id", msg.ClaimID)
					}
					return
				}
			}
			var ok bool
			ok, verifyReason = verifier.VerifyWake(claimCtx, c.profile, msg.Confidence, probePCM)
			if !ok {
				slog.InfoContext(claimCtx, "nodelink wake claim rejected", "node_id", c.profile.NodeID,
					"confidence", msg.Confidence, "claim_id", msg.ClaimID, "reason", verifyReason, "probe_bytes", len(probePCM))
				yield(verifyReason)
				return
			}
		}
		res, err := c.server.deps.Nodes.ClaimWake(claimCtx, claim)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				yield("cancelled")
				return
			}
			c.sendError("wake_claim_failed", err.Error())
			return
		}
		if !res.Won {
			resp := map[string]any{
				"type":           "wake_yield",
				"node_id":        c.profile.NodeID,
				"group_id":       res.GroupID,
				"winner_node_id": res.WinnerNodeID,
				"generation":     res.Generation,
				"reason":         res.Reason,
			}
			if msg.ClaimID != 0 {
				resp["claim_id"] = msg.ClaimID
			}
			_ = c.writeJSON(resp)
			return
		}

		// Notify peers asynchronously so slow peer writes never stall the winner's grant.
		c.server.broadcastGeneration(res.GroupID, res.Generation, res.WinnerNodeID)

		// Validate and refresh the awarded lease right before granting; never invent a fallback TTL.
		if !c.isLeaseValidForGeneration(res.LeaseID, res.Generation) {
			resp := map[string]any{
				"type":           "wake_yield",
				"node_id":        c.profile.NodeID,
				"group_id":       res.GroupID,
				"winner_node_id": "",
				"generation":     c.server.deps.Nodes.GroupGeneration(res.GroupID),
				"reason":         "lease_expired",
			}
			if msg.ClaimID != 0 {
				resp["claim_id"] = msg.ClaimID
			}
			_ = c.writeJSON(resp)
			return
		}
		ttl, ok := c.server.deps.Nodes.RenewLeaseWithTTL(res.LeaseID)
		if !ok || !c.isLeaseValidForGeneration(res.LeaseID, res.Generation) {
			resp := map[string]any{
				"type":           "wake_yield",
				"node_id":        c.profile.NodeID,
				"group_id":       res.GroupID,
				"winner_node_id": "",
				"generation":     c.server.deps.Nodes.GroupGeneration(res.GroupID),
				"reason":         "lease_expired",
			}
			if msg.ClaimID != 0 {
				resp["claim_id"] = msg.ClaimID
			}
			_ = c.writeJSON(resp)
			return
		}

		turnID := domain.NewID("turn")
		c.mu.Lock()
		if c.closed || claimCtx.Err() != nil {
			c.mu.Unlock()
			c.releaseLeaseAndBroadcast(res.LeaseID)
			return
		}
		c.activeLeaseID = res.LeaseID
		c.activeGen = res.Generation
		c.activeTurnID = turnID
		c.activeConvID = ""
		c.activeFollow = false
		c.activeSoftFollow = false
		c.awaitingAudio = true
		c.capture = c.server.deps.Collector.begin(c.profile, turnID, "", c.board)
		c.audioOverflow = false
		c.audioBuf = c.audioBuf[:0]
		c.priorFollowUpTurnID = ""
		vadMS := cmp.Or(c.profile.DefaultVADSilenceMS, 1100)
		c.startEndpointWatcherLocked(parentCtx, turnID, res.Generation, vadMS, false)
		c.mu.Unlock()

		if preloader, ok := c.server.deps.Brain.(interface{ PreloadHomeSnapshot(context.Context) }); ok {
			preloader.PreloadHomeSnapshot(parentCtx)
		}
		resp := map[string]any{
			"type":           "wake_grant",
			"node_id":        c.profile.NodeID,
			"group_id":       res.GroupID,
			"lease_id":       res.LeaseID,
			"generation":     res.Generation,
			"ttl_ms":         ttl.Milliseconds(),
			"turn_id":        turnID,
			"vad_silence_ms": cmp.Or(c.profile.DefaultVADSilenceMS, 1100),
		}
		hadProbe := len(probePCM) > 0
		askProbe := c.profile.VerifyWakeSpeaker && !hadProbe
		if askProbe {
			resp["wake_probe"] = true
		} else if c.profile.VerifyWakeSpeaker {
			c.startWakeProbeCheck(parentCtx, turnID, res.Generation, probePCM)
		}
		if verifyReason == "stage2_accepted" {
			resp["verified"] = true
		}
		if msg.ClaimID != 0 {
			resp["claim_id"] = msg.ClaimID
		}
		if c.writeJSON(resp) == nil {
			slog.InfoContext(claimCtx, "nodelink wake granted", "node_id", c.profile.NodeID,
				"confidence", msg.Confidence, "claim_id", msg.ClaimID, "turn_id", turnID,
				"had_probe", hadProbe, "verify_reason", verifyReason, "ask_probe", askProbe)
		}
	}()
}

func (c *nodeConn) handleFollowUpStart(_ context.Context, msg inboundMessage) {
	if msg.NodeID != "" && msg.NodeID != c.profile.NodeID {
		c.sendError("node_mismatch", "follow_up_start node_id does not match authenticated node")
		return
	}
	c.mu.Lock()
	if c.armedConvID == "" || c.armedLeaseID == "" || c.pendingAckTurnID != "" || c.activeTurnID != "" {
		c.mu.Unlock()
		c.sendError("follow_up_not_armed", "no armed follow-up conversation on this node")
		return
	}
	if msg.HubConversationID != "" && msg.HubConversationID != c.armedConvID {
		c.mu.Unlock()
		c.sendError("follow_up_not_armed", "follow_up_start conversation does not match armed session")
		return
	}
	if msg.LeaseID != "" && msg.LeaseID != c.armedLeaseID {
		c.mu.Unlock()
		c.sendError("lease_mismatch", "follow_up_start lease_id does not match armed lease")
		return
	}
	leaseID := c.armedLeaseID
	convID := c.armedConvID
	expectedGen := c.armedGen
	c.mu.Unlock()

	gen, ok := c.server.deps.Nodes.LeaseGeneration(leaseID)
	if !ok || (expectedGen != 0 && gen != expectedGen) || (msg.Generation != 0 && msg.Generation != gen) {
		c.sendError("lease_inactive", "wake lease is no longer active for follow-up")
		return
	}
	ttl, ok := c.server.deps.Nodes.RenewLeaseWithTTL(leaseID)
	if !ok {
		c.sendError("lease_inactive", "wake lease could not be renewed")
		return
	}

	turnID := domain.NewID("turn")
	c.mu.Lock()
	if c.closed || c.armedLeaseID != leaseID || c.armedConvID != convID {
		c.mu.Unlock()
		c.sendError("follow_up_not_armed", "follow-up state changed before activation")
		return
	}
	c.stopHeartbeatLocked()
	c.stopExpiryWatchLocked()
	c.activeLeaseID = leaseID
	c.activeGen = gen
	c.activeTurnID = turnID
	c.activeConvID = convID
	c.activeFollow = true
	c.activeSoftFollow = c.armedSoftFollow
	followWaitMS := c.armedFollowWaitMS
	c.awaitingAudio = true
	c.audioOverflow = false
	c.audioBuf = c.audioBuf[:0]
	// Keep the completed source turn_id accepted for Key1 turn_cancel until audio_end arrives,
	// because the satellite still holds that turn_id until it processes follow_up_ack.
	c.priorFollowUpTurnID = c.armedTurnID
	c.capture = c.server.deps.Collector.begin(c.profile, turnID, c.armedTurnID, c.board)
	vadMS := cmp.Or(c.speaker.vadMS, c.profile.DefaultVADSilenceMS, 1100)
	gentle := vadMS >= 1400
	c.armedTurnID = ""
	c.armedConvID = ""
	c.armedLeaseID = ""
	c.armedGen = 0
	c.armedSoftFollow = false
	c.armedFollowWaitMS = 0
	c.startEndpointWatcherLocked(context.Background(), turnID, gen, vadMS, gentle)
	c.mu.Unlock()

	if preloader, ok := c.server.deps.Brain.(interface{ PreloadHomeSnapshot(context.Context) }); ok {
		preloader.PreloadHomeSnapshot(context.Background())
	}
	ackPayload := map[string]any{
		"type":                "follow_up_ack",
		"turn_id":             turnID,
		"hub_conversation_id": convID,
		"lease_id":            leaseID,
		"generation":          gen,
		"ttl_ms":              ttl.Milliseconds(),
		"vad_silence_ms":      vadMS,
	}
	if followWaitMS > 0 {
		ackPayload["follow_up_wait_ms"] = followWaitMS
	}
	if c.activeSoftFollow {
		ackPayload["soft_follow_up"] = true
	}
	_ = c.writeJSON(ackPayload)
}

func (c *nodeConn) appendAudio(chunk []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.awaitingAudio || len(chunk) == 0 || c.audioOverflow {
		return
	}
	if len(c.audioBuf)+len(chunk) > maxTurnAudioBytes {
		c.audioOverflow = true
		c.audioBuf = c.audioBuf[:0]
		return
	}
	c.audioBuf = append(c.audioBuf, chunk...)
}

func (c *nodeConn) handleAudioEnd(parentCtx context.Context, msg inboundMessage) {
	c.mu.Lock()
	if !c.awaitingAudio || c.activeTurnID == "" {
		c.mu.Unlock()
		c.sendError("no_active_turn", "audio_end received without active granted turn")
		return
	}
	if msg.TurnID != "" && msg.TurnID != c.activeTurnID {
		c.mu.Unlock()
		c.sendError("turn_mismatch", "audio_end turn_id does not match active turn")
		return
	}
	turnID := c.activeTurnID
	leaseID := c.activeLeaseID
	gen := c.activeGen
	convID := c.activeConvID
	isFollowUp := c.activeFollow
	isSoftFollowUp := c.activeSoftFollow
	overflow := c.audioOverflow
	// Transfer ownership: a later command must not overwrite the ASR or collector buffer.
	pcm := c.audioBuf
	c.audioBuf = nil
	if t := c.capture; t != nil {
		t.Timings["capture_ms"] = max(0, time.Since(t.Started).Milliseconds())
		t.WakeOnly = msg.WakeOnly && !isFollowUp
		if t.WakeOnly {
			t.Skipped = "wake_only"
		}
	}
	c.stopEndpointWatcherLocked()
	c.awaitingAudio = false
	c.activeSoftFollow = false
	c.audioOverflow = false
	c.priorFollowUpTurnID = ""

	if overflow {
		c.takeCaptureLocked().finish(brain.PlaybackUnobserved, "audio_too_large")
		c.speaker.reset()
		c.activeTurnID = ""
		c.activeLeaseID = ""
		c.activeGen = 0
		c.mu.Unlock()
		c.sendTurnError(turnID, gen, "audio_too_large", "captured audio exceeded maximum turn limit")
		c.releaseLeaseAndBroadcast(leaseID)
		return
	}

	turnCtx, cancelTurn := context.WithCancel(parentCtx)
	c.turnCancel = cancelTurn
	c.mu.Unlock()

	lang := cmp.Or(strings.TrimSpace(msg.Language), c.server.deps.Language)
	if msg.WakeOnly && !isFollowUp {
		go c.runWakeAckTurn(turnCtx, cancelTurn, turnID, leaseID, gen, msg.LocalAckPlayed, msg.SilentAck)
		return
	}
	go c.runTurn(turnCtx, cancelTurn, turnID, leaseID, gen, convID, isFollowUp, isSoftFollowUp, msg.LocalThinkingPlayed, pcm, lang)
}

func (c *nodeConn) isCurrentTurn(turnID string, gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isCurrentTurnLocked(turnID, gen)
}

func (c *nodeConn) isCurrentTurnLocked(turnID string, gen uint64) bool {
	return !c.closed && c.activeTurnID == turnID && c.activeGen == gen
}

func (c *nodeConn) isLeaseValidForGeneration(leaseID string, gen uint64) bool {
	if leaseID == "" || gen == 0 {
		return false
	}
	leaseGen, ok := c.server.deps.Nodes.LeaseGeneration(leaseID)
	if !ok || leaseGen != gen {
		return false
	}
	return c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID) == gen
}

func (c *nodeConn) releaseLeaseAndBroadcast(leaseID string) {
	c.releaseLeaseWithCooldown(leaseID, true)
}

func (c *nodeConn) releaseLeaseWithCooldown(leaseID string, applyCooldown bool) {

	if leaseID == "" {
		return
	}
	if applyCooldown {
		c.server.deps.Nodes.ReleaseLease(leaseID)
	} else {
		c.server.deps.Nodes.ReleaseLeaseImmediate(leaseID)
	}
	groupGen := c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID)
	if groupGen > 0 {
		c.server.broadcastGeneration(c.profile.AcousticGroupID, groupGen, "")
	}
}

func (c *nodeConn) handleTurnCancel(msg inboundMessage) {
	c.mu.Lock()
	if msg.TurnID != "" && msg.TurnID != c.activeTurnID && msg.TurnID != c.pendingAckTurnID &&
		msg.TurnID != c.armedTurnID && msg.TurnID != c.priorFollowUpTurnID {
		c.mu.Unlock()
		c.sendError("turn_mismatch", "turn_cancel turn_id does not belong to this connection")
		return
	}
	if msg.LeaseID != "" && msg.LeaseID != c.activeLeaseID && msg.LeaseID != c.pendingAckLeaseID && msg.LeaseID != c.armedLeaseID {
		c.mu.Unlock()
		c.sendError("lease_mismatch", "turn_cancel lease_id does not belong to this connection")
		return
	}
	c.mu.Unlock()
	// cancelInFlight settles any unacknowledged active/pending turn without modifying an already-confirmed armedTurnID.
	c.cancelInFlightWithCooldown(true, msg.Reason != "fresh_wake")

}

func (c *nodeConn) handlePlaybackAck(msg inboundMessage) {
	var status brain.PlaybackStatus
	switch msg.Status {
	case string(brain.PlaybackConfirmedCompleted):
		status = brain.PlaybackConfirmedCompleted
	case string(brain.PlaybackCancelled):
		status = brain.PlaybackCancelled
	case string(brain.PlaybackFailed):
		status = brain.PlaybackFailed
	default:
		c.sendError("invalid_status", "playback_ack status must be confirmed_completed, cancelled, or failed")
		return
	}

	ackGen := cmp.Or(msg.LeaseGeneration, msg.Generation)
	if msg.TurnID == "" || msg.LeaseID == "" || ackGen == 0 {
		c.sendError("missing_ack_fields", "playback_ack requires turn_id, lease_id, and generation")
		return
	}

	c.mu.Lock()
	if c.pendingAckTurnID == "" {
		c.mu.Unlock()
		c.sendError("no_pending_ack", "no turn awaiting playback_ack on this connection")
		return
	}
	if msg.TurnID != c.pendingAckTurnID {
		c.mu.Unlock()
		c.sendError("turn_mismatch", "playback_ack turn_id does not match pending turn")
		return
	}
	if msg.LeaseID != c.pendingAckLeaseID {
		c.mu.Unlock()
		c.sendError("lease_mismatch", "playback_ack lease_id does not match pending turn lease")
		return
	}
	if ackGen != c.pendingAckGen {
		c.mu.Unlock()
		c.sendError("generation_mismatch", "playback_ack generation does not match pending turn")
		return
	}

	turnID := c.pendingAckTurnID
	leaseID := c.pendingAckLeaseID
	gen := c.pendingAckGen
	convID := c.pendingAckConvID
	wakeOnly := c.pendingAckWakeOnly
	softFollow := c.pendingSoftFollow
	followWaitMS := c.pendingFollowWaitMS
	wantKeep := c.pendingContinue && convID != "" && status == brain.PlaybackConfirmedCompleted
	capture := c.takeCaptureLocked()
	if !wantKeep {
		c.speaker.reset()
	}

	// Consume the pending ACK strictly once.
	c.pendingAckTurnID = ""
	c.pendingAckLeaseID = ""
	c.pendingAckGen = 0
	c.pendingAckConvID = ""
	c.pendingContinue = false
	c.pendingSoftFollow = false
	c.pendingFollowWaitMS = 0
	c.pendingAckWakeOnly = false
	c.stopHeartbeatLocked()
	c.stopExpiryWatchLocked()
	c.mu.Unlock()

	// Validate that the lease is STILL live for this generation before confirming curation or retaining follow-up.
	liveLease := c.isLeaseValidForGeneration(leaseID, gen)
	if !liveLease && status == brain.PlaybackConfirmedCompleted {
		status = brain.PlaybackCancelled
		wantKeep = false
	}

	keepLease := false
	if wantKeep && liveLease {
		if _, ok := c.server.deps.Nodes.RenewLeaseWithTTL(leaseID); ok {
			keepLease = true
		}
	}

	c.mu.Lock()
	if keepLease && !c.closed && c.activeTurnID == "" {
		c.armedTurnID = turnID
		c.armedConvID = convID
		c.armedLeaseID = leaseID
		c.armedGen = gen
		c.armedSoftFollow = softFollow
		c.armedFollowWaitMS = followWaitMS
		c.activeLeaseID = leaseID
		c.activeGen = gen
	} else {
		keepLease = false
		c.armedTurnID = ""
		c.armedConvID = ""
		c.armedLeaseID = ""
		c.armedGen = 0
		c.armedSoftFollow = false
		c.armedFollowWaitMS = 0
		if c.activeLeaseID == leaseID {
			c.activeLeaseID = ""
			c.activeGen = 0
		}
	}
	c.mu.Unlock()

	capture.finish(status, "")
	if !wakeOnly {
		c.server.deps.Brain.AcknowledgePlayback(turnID, brain.PlaybackOutcome{Status: status})
	}
	if !keepLease && leaseID != "" {
		c.releaseLeaseAndBroadcast(leaseID)
	}
}

func (c *nodeConn) handleHeartbeat(msg inboundMessage) {
	c.mu.Lock()
	expected := cmp.Or(c.activeLeaseID, c.pendingAckLeaseID, c.armedLeaseID)
	expectedGen := cmp.Or(c.activeGen, c.pendingAckGen, c.armedGen)
	c.mu.Unlock()
	if expected == "" {
		return
	}
	if msg.LeaseID != "" && msg.LeaseID != expected {
		c.sendError("lease_mismatch", "heartbeat lease_id does not belong to this connection")
		return
	}
	ttl, ok := c.server.deps.Nodes.RenewLeaseWithTTL(expected)
	if !ok || !c.isLeaseValidForGeneration(expected, expectedGen) {
		// Lease expired or superseded: cancel locally and notify the playback sink immediately.
		c.cancelInFlight(true)
		if groupGen := c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID); groupGen > 0 {
			c.server.broadcastGeneration(c.profile.AcousticGroupID, groupGen, "")
		}
		return
	}
	ack := map[string]any{
		"type":       "heartbeat_ack",
		"lease_id":   expected,
		"generation": expectedGen,
		"ttl_ms":     ttl.Milliseconds(),
	}
	if msg.ReqID != 0 {
		ack["req_id"] = msg.ReqID
	}
	_ = c.writeJSON(ack)
}

func (c *nodeConn) startTurnHeartbeatLocked(parentCtx context.Context, turnID, leaseID string, gen uint64, ttl time.Duration) {
	c.stopHeartbeatLocked()
	interval := max(10*time.Millisecond, ttl/3)
	hbCtx, cancel := context.WithCancel(parentCtx)
	c.hbCancel = cancel
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if !c.isLeaseValidForGeneration(leaseID, gen) || !c.server.deps.Nodes.RenewLease(leaseID) {
					c.mu.Lock()
					if c.activeTurnID == turnID && c.turnCancel != nil {
						c.turnCancel()
					}
					c.mu.Unlock()
					if groupGen := c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID); groupGen > 0 {
						c.server.broadcastGeneration(c.profile.AcousticGroupID, groupGen, "")
					}
					return
				}
			}
		}
	}()
}

func (c *nodeConn) startLeaseExpiryWatchLocked(turnID, leaseID string, gen uint64, ttl time.Duration) {
	c.stopExpiryWatchLocked()
	watchCtx, cancel := context.WithCancel(context.Background())
	c.expiryCancel = cancel
	interval := max(25*time.Millisecond, min(ttl/2, time.Second))
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				if c.isLeaseValidForGeneration(leaseID, gen) {
					continue
				}
				var expiredTurn string
				var wakeOnly bool
				c.mu.Lock()
				if c.pendingAckTurnID == turnID && c.pendingAckLeaseID == leaseID {
					expiredTurn = c.pendingAckTurnID
					wakeOnly = c.pendingAckWakeOnly
					c.takeCaptureLocked().finish(brain.PlaybackCancelled, "lease_expired")
					c.speaker.reset()
					c.pendingAckTurnID = ""
					c.pendingAckLeaseID = ""
					c.pendingAckGen = 0
					c.pendingAckConvID = ""
					c.pendingContinue = false
					c.pendingAckWakeOnly = false
					if c.activeLeaseID == leaseID {
						c.activeLeaseID = ""
						c.activeGen = 0
					}
				}
				c.mu.Unlock()
				if expiredTurn != "" {
					if !wakeOnly {
						c.server.deps.Brain.AcknowledgePlayback(expiredTurn, brain.PlaybackOutcome{Status: brain.PlaybackCancelled})
					}
					if groupGen := c.server.deps.Nodes.GroupGeneration(c.profile.AcousticGroupID); groupGen > 0 {
						c.server.broadcastGeneration(c.profile.AcousticGroupID, groupGen, "")
					}
				}
				return
			}
		}
	}()
}

func (c *nodeConn) stopHeartbeatLocked() {
	if c.hbCancel != nil {
		c.hbCancel()
		c.hbCancel = nil
	}
}

func (c *nodeConn) stopExpiryWatchLocked() {
	if c.expiryCancel != nil {
		c.expiryCancel()
		c.expiryCancel = nil
	}
}

func (c *nodeConn) cancelInFlight(releaseLease bool) {
	c.cancelInFlightWithCooldown(releaseLease, true)
}
func (c *nodeConn) cancelInFlightWithCooldown(releaseLease, applyCooldown bool) {

	c.mu.Lock()
	claimCancel := c.claimCancel
	turnCancel := c.turnCancel
	var unackedTurnID string
	if c.pendingAckTurnID != "" && !c.pendingAckWakeOnly {
		unackedTurnID = c.pendingAckTurnID
	} else if c.activeTurnID != "" && !c.awaitingAudio {
		unackedTurnID = c.activeTurnID
	}
	leaseID := cmp.Or(c.activeLeaseID, c.pendingAckLeaseID, c.armedLeaseID)
	// A cancelled listening window never submitted a command. Discard it.
	if capture := c.takeCaptureLocked(); !c.awaitingAudio {
		capture.finish(brain.PlaybackCancelled, "cancelled")
	}
	c.speaker.reset()
	c.claimCancel = nil
	c.turnCancel = nil
	c.stopHeartbeatLocked()
	c.stopExpiryWatchLocked()
	c.stopEndpointWatcherLocked()
	c.awaitingAudio = false
	c.audioOverflow = false
	c.audioBuf = c.audioBuf[:0]
	c.activeTurnID = ""
	c.activeConvID = ""
	c.activeFollow = false
	c.activeSoftFollow = false
	c.pendingAckTurnID = ""
	c.pendingAckLeaseID = ""
	c.pendingAckGen = 0
	c.pendingAckConvID = ""
	c.pendingContinue = false
	c.pendingSoftFollow = false
	c.pendingFollowWaitMS = 0
	c.pendingAckWakeOnly = false
	c.armedTurnID = ""
	c.armedConvID = ""
	c.armedLeaseID = ""
	c.armedGen = 0
	c.armedSoftFollow = false
	c.armedFollowWaitMS = 0
	c.priorFollowUpTurnID = ""
	c.resolveAnnounceLocked("cancelled", errors.New("announcement cancelled by active turn"))
	if releaseLease {
		c.activeLeaseID = ""
		c.activeGen = 0
	}
	c.mu.Unlock()

	if claimCancel != nil {
		claimCancel()
	}
	if turnCancel != nil {
		turnCancel()
	}
	if unackedTurnID != "" {
		c.server.deps.Brain.AcknowledgePlayback(unackedTurnID, brain.PlaybackOutcome{Status: brain.PlaybackCancelled})
	}
	if releaseLease && leaseID != "" {
		c.releaseLeaseWithCooldown(leaseID, applyCooldown)
	}
}

func (c *nodeConn) shutdown() {
	c.mu.Lock()
	c.closed = true
	c.resolveAnnounceLocked("failed", ErrNodeOffline)
	c.mu.Unlock()
	c.cancelInFlight(true)
}
