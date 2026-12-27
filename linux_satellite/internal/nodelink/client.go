package nodelink

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/config"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/hardware"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/playback"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/wake"
)

const (
	decisionTimeout         = 2500 * time.Millisecond
	captureTimeout          = 16000 * time.Millisecond
	announceInactivityLimit = 8000 * time.Millisecond
	wsWriteTimeout          = 10 * time.Second
	wsReadTimeout           = 60 * time.Second
)

type Phase uint8

const (
	PhaseIdle Phase = iota
	PhaseClaiming
	PhaseFollowUpPending
	PhaseCapturing
	PhaseProcessing
	PhaseFollowUpArmed
	PhaseAnnouncing
)

type inboundMsg struct {
	Type                 string `json:"type"`
	NodeID               string `json:"node_id"`
	GroupID              string `json:"group_id"`
	ClaimID              uint32 `json:"claim_id"`
	ReqID                uint32 `json:"req_id"`
	Generation           uint64 `json:"generation"`
	LeaseID              string `json:"lease_id"`
	TTLMS                uint32 `json:"ttl_ms"`
	TurnID               string `json:"turn_id"`
	VADSilenceMS         uint32 `json:"vad_silence_ms"`
	FollowUpWaitMS       uint32 `json:"follow_up_wait_ms"`
	SoftFollowUp         bool   `json:"soft_follow_up"`
	WakeProbe            bool   `json:"wake_probe"`
	Verified             bool   `json:"verified"`
	Reason               string `json:"reason"`
	Code                 string `json:"code"`
	Message              string `json:"message"`
	HubConversationID    string `json:"hub_conversation_id"`
	ContinueConversation bool   `json:"continue_conversation"`
	Silent               bool   `json:"silent"`
	Kind                 string `json:"kind"`
	Format               string `json:"format"`
	SampleRate           int    `json:"sample_rate"`
	AudioB64             string `json:"audio_b64"`
	Cue                  string `json:"cue"`
	AnnounceID           string `json:"announce_id"`
	VolumePct            int    `json:"volume_pct"`
	Cancelled            bool   `json:"cancelled"`
}

// Client implements the full ha-family-agent nodelink voice satellite state machine.
type Client struct {
	cfg      config.Config
	sink     playback.Sink
	led      hardware.LEDSink
	observer *AudioObserver
	probe    *WakeProbeRing

	tlsCfg *tls.Config

	mu sync.Mutex

	conn        *websocket.Conn
	writeMu     sync.Mutex
	helloAcked  bool
	phase       Phase
	activeBeam  int
	muted       bool

	nextClaimID        uint32
	claimID            uint32
	groupGen           uint64
	activeGen          uint64
	leaseID            string
	turnID             string
	hubConversationID  string
	announceID         string
	announceVolumePct  int
	announceLastActive time.Time
	announceStream     playback.Stream
	announcePlayed     bool

	claimSentAt      time.Time
	followUpSentAt   time.Time
	captureStartedAt time.Time
	leaseDeadline    time.Time
	leaseTTL         time.Duration
	hbInterval       time.Duration
	hbDueAt          time.Time
	hbSeq            uint32
	pendingHB        map[uint32]time.Time

	gentleVADForClaim bool
	claimIsCandidate  bool
	claimVerified     bool
	claimSentProbe    bool
	claimPhrase       string

	claimBufActive      bool
	claimBuf            []byte
	captureDiscardBytes int

	duckedForCapture bool

	turnStream       playback.Stream
	activeCues       int
	cueCancel        context.CancelFunc
	turnPlayed       bool
	turnPlayedTTS    bool
	turnDone         bool
	silentDone       bool
	wantContinue     bool
	finishingPlay    bool

	// Outbound binary PCM16 frames queued during CAPTURING so the audio loop never blocks on WS I/O.
	audioCh chan []byte
	stopCh  chan struct{}
}

func NewClient(cfg config.Config, sink playback.Sink, led hardware.LEDSink) (*Client, error) {
	if sink == nil {
		sink = playback.NewNoopSink(nil)
	}
	if led == nil {
		led = hardware.NoopLEDSink{}
	}
	tlsCfg, err := buildTLSConfig(cfg.Hub)
	if err != nil {
		return nil, err
	}
	c := &Client{
		cfg:       cfg,
		sink:      sink,
		led:       led,
		observer:  NewAudioObserver(cfg.Audio.SNROffsetDB),
		probe:     NewWakeProbeRing(),
		tlsCfg:    tlsCfg,
		leaseTTL:  30 * time.Second,
		pendingHB: make(map[uint32]time.Time, 8),
		audioCh:   make(chan []byte, 64),
		stopCh:    make(chan struct{}),
	}
	c.led.SetState(hardware.LEDOffline)
	return c, nil
}

func buildTLSConfig(h config.HubConfig) (*tls.Config, error) {
	if !strings.HasPrefix(h.URL, "wss://") {
		return nil, nil
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if h.CACertFile != "" {
		pemBytes, err := os.ReadFile(h.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("read hub CA cert %q: %w", h.CACertFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse hub CA cert %q", h.CACertFile)
		}
		tlsCfg.RootCAs = pool
	}
	if h.ClientCertFile != "" && h.ClientKeyFile != "" {
		cert, err := tls.LoadX509KeyPair(h.ClientCertFile, h.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client mTLS cert/key: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	return tlsCfg, nil
}

// Run maintains the nodelink WebSocket connection with automatic reconnect and timers until ctx cancels.
func (c *Client) Run(ctx context.Context) error {
	backoff := 500 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.runSession(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("nodelink session ended; reconnecting", "node_id", c.cfg.Node.NodeID, "backoff", backoff.String(), "error", err)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (c *Client) runSession(ctx context.Context) error {
	dialer := websocket.Dialer{
		TLSClientConfig:  c.tlsCfg,
		HandshakeTimeout: 10 * time.Second,
	}
	hdr := make(http.Header)
	if c.cfg.Hub.Token != "" {
		hdr.Set("Authorization", "Bearer "+c.cfg.Hub.Token)
	}
	wsURL := c.cfg.Hub.URL
	if !strings.Contains(wsURL, "node_id=") {
		sep := "?"
		if strings.Contains(wsURL, "?") {
			sep = "&"
		}
		wsURL += sep + "node_id=" + c.cfg.Node.NodeID
	}

	ws, resp, err := dialer.DialContext(ctx, wsURL, hdr)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial nodelink (HTTP %d): %w", resp.StatusCode, err)
		}
		return fmt.Errorf("dial nodelink: %w", err)
	}
	defer func() { _ = ws.Close() }()

	sessCtx, cancelSess := context.WithCancel(ctx)
	defer cancelSess()

	c.mu.Lock()
	c.conn = ws
	c.helloAcked = false
	c.groupGen = 0
	c.clearTurnLocked(false)
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.helloAcked = false
		c.clearTurnLocked(false)
		if c.conn == ws {
			c.conn = nil
		}
		c.probe.Listen(false)
		c.mu.Unlock()
	}()

	if err := c.sendJSON(map[string]any{
		"type":             "hello",
		"node_id":          c.cfg.Node.NodeID,
		"board":            c.cfg.Node.Board,
		"firmware_version": c.cfg.Node.FirmwareVersion,
		"local_cues":       c.sink.LocalCues(),
	}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}

	var wg sync.WaitGroup
	// Dedicated audio frame writer goroutine so network writes never block real-time ALSA capture.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-sessCtx.Done():
				return
			case chunk := <-c.audioCh:
				if err := c.sendBinary(chunk); err != nil {
					cancelSess()
					return
				}
			}
		}
	}()

	// Periodic supervisor tick for lease expiry, heartbeats, decision/capture/announce timeouts.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				c.tick(sessCtx)
			}
		}
	}()

	// Close socket on session cancellation so ReadMessage unblocks promptly.
	go func() {
		<-sessCtx.Done()
		_ = ws.Close()
	}()

	ws.SetPingHandler(func(appData string) error {
		_ = ws.SetReadDeadline(time.Now().Add(wsReadTimeout))
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		return ws.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(wsWriteTimeout))
	})

	for {
		_ = ws.SetReadDeadline(time.Now().Add(wsReadTimeout))
		msgType, payload, err := ws.ReadMessage()
		if err != nil {
			cancelSess()
			wg.Wait()
			return err
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var msg inboundMsg
		if err := json.Unmarshal(payload, &msg); err != nil {
			slog.Warn("nodelink invalid JSON from hub", "error", err)
			cancelSess()
			wg.Wait()
			return err
		}
		c.handleMessage(sessCtx, msg)
	}
}

func (c *Client) sendJSON(v any) error {
	c.mu.Lock()
	ws := c.conn
	c.mu.Unlock()
	if ws == nil {
		return errors.New("nodelink not connected")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return ws.WriteJSON(v)
}

func (c *Client) sendBinary(pcm []byte) error {
	c.mu.Lock()
	ws := c.conn
	c.mu.Unlock()
	if ws == nil {
		return errors.New("nodelink not connected")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return ws.WriteMessage(websocket.BinaryMessage, pcm)
}

func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil && c.helloAcked
}

func (c *Client) Phase() Phase {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase
}

func (c *Client) ActiveBeam() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeBeam
}

func (c *Client) CanBargeIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg.Node.IsFullDuplex() && (c.phase == PhaseProcessing || c.phase == PhaseAnnouncing)
}

// FeedAudio ingests one synchronized 16 kHz frame (multiple beams + optional AEC-only SNR rail).
func (c *Client) FeedAudio(beams [][]int16, snrPCM []int16, muted bool) {
	if len(beams) == 0 || len(beams[0]) == 0 {
		return
	}

	c.mu.Lock()
	wasMuted := c.muted
	c.muted = muted
	if muted != wasMuted {
		if muted {
			if c.phase != PhaseIdle {
				c.cancelInFlightLocked("microphone_muted", false)
			} else {
				c.led.SetState(c.idleLEDStateLocked())
				c.probe.Listen(false)
			}
		} else {
			if c.phase == PhaseIdle {
				c.led.SetState(c.idleLEDStateLocked())
			}
			c.updateProbeListenLocked()
		}
	}
	beamIdx := c.activeBeam
	if beamIdx < 0 || beamIdx >= len(beams) {
		beamIdx = 0
	}
	phase := c.phase
	claimActive := c.claimBufActive
	c.mu.Unlock()

	voiceBytes := int16ToBytes(beams[beamIdx])
	if len(snrPCM) > 0 {
		c.observer.ObserveSNRRail(int16ToBytes(snrPCM))
	}
	if !muted && c.cfg.Wake.IsWakeProbeEnabled() {
		c.probe.Feed(voiceBytes)
	}

	if claimActive {
		c.mu.Lock()
		if c.claimBufActive {
			c.appendClaimBufLocked(voiceBytes)
		}
		c.mu.Unlock()
	}

	if phase != PhaseCapturing {
		c.observer.ObserveVoice(voiceBytes, true)
		return
	}

	c.mu.Lock()
	if c.phase != PhaseCapturing {
		c.mu.Unlock()
		return
	}
	if c.captureDiscardBytes > 0 {
		drop := min(len(voiceBytes), c.captureDiscardBytes)
		c.captureDiscardBytes -= drop
		voiceBytes = voiceBytes[drop:]
		if len(voiceBytes) == 0 {
			c.mu.Unlock()
			return
		}
	}
	c.mu.Unlock()

	// Non-blocking enqueue to WS writer.
	cp := append([]byte(nil), voiceBytes...)
	select {
	case c.audioCh <- cp:
	default:
		c.failTurn("audio_overflow")
		return
	}

	vad := c.observer.ObserveVoice(voiceBytes, true)
	switch vad {
	case VADEnd:
		c.finishCapture(false)
	case VADWakeOnly:
		c.finishCapture(true)
	case VADNoSpeech:
		c.failTurn("no_speech")
	}
}

func (c *Client) appendClaimBufLocked(data []byte) {
	c.claimBuf = append(c.claimBuf, data...)
	if len(c.claimBuf) > ClaimBufCapacity {
		c.claimBuf = append([]byte(nil), c.claimBuf[len(c.claimBuf)-ClaimBufCapacity:]...)
	}
}

func (c *Client) updateProbeListenLocked() {
	if !c.cfg.Wake.IsWakeProbeEnabled() || c.muted || c.conn == nil || !c.helloAcked {
		c.probe.Listen(false)
		return
	}
	canBarge := c.cfg.Node.IsFullDuplex() && (c.phase == PhaseProcessing || c.phase == PhaseAnnouncing)
	c.probe.Listen(c.phase == PhaseIdle || canBarge)
}

// OnWake handles a local wake-word detection from the MultiBeamDetector.
func (c *Client) OnWake(ev wake.Event) bool {
	c.mu.Lock()
	if c.muted || c.conn == nil || !c.helloAcked {
		c.mu.Unlock()
		return false
	}
	if ev.Candidate && !c.cfg.Wake.IsCandidateVerifyEnabled() {
		c.mu.Unlock()
		return false
	}
	// Ignore wake during active capture or follow-up pending; allow barge-in during PROCESSING/ANNOUNCING.
	if c.phase == PhaseCapturing || c.phase == PhaseFollowUpPending {
		c.mu.Unlock()
		return false
	}
	if c.phase == PhaseProcessing || c.phase == PhaseAnnouncing {
		// Only confident wakes may barge in (matching ESPHome full-duplex policy).
		if !c.cfg.Node.IsFullDuplex() || ev.Candidate {
			c.mu.Unlock()
			return false
		}
	}
	if !c.observer.HasRecentVoice(ev.GentleVAD) {
		peakDB, floorDB := c.observer.RecentVoiceStats()
		c.mu.Unlock()
		slog.Info("ignoring quiet-room wake trigger",
			"beam", ev.BeamIndex, "prob", ev.Probability, "candidate", ev.Candidate,
			"peak_dbfs", peakDB, "floor_dbfs", floorDB)
		return false
	}

	promoting := c.phase == PhaseClaiming && c.claimIsCandidate && !ev.Candidate
	var preCancel map[string]any
	if !promoting && c.phase != PhaseIdle {
		preCancel = c.prepareCancelInFlightLocked("fresh_wake", true)
	}

	c.nextClaimID++
	if c.nextClaimID == 0 {
		c.nextClaimID = 1
	}
	c.claimID = c.nextClaimID
	c.phase = PhaseClaiming
	c.activeBeam = ev.BeamIndex
	c.claimSentAt = time.Now()
	c.gentleVADForClaim = ev.GentleVAD
	c.claimIsCandidate = ev.Candidate
	c.claimVerified = false
	c.claimSentProbe = false
	c.claimPhrase = c.cfg.Wake.Phrase

	if !promoting {
		c.claimBuf = c.claimBuf[:0]
		c.claimBufActive = true
		c.probe.Freeze(c.claimPhrase != "" && !c.muted)
	}
	if !ev.Candidate {
		c.led.SetState(hardware.LEDListening)
	}

	fields := c.claimFieldsLocked()
	if ev.Candidate && c.cfg.Wake.IsWakeProbeEnabled() {
		if snippet := c.probe.Take(true); len(snippet) > 0 {
			fields["pcm16_b64"] = base64.StdEncoding.EncodeToString(snippet)
			c.claimSentProbe = true
		}
	}
	c.mu.Unlock()

	if preCancel != nil {
		_ = c.sendJSON(preCancel)
	}
	if err := c.sendJSON(fields); err != nil {
		c.mu.Lock()
		c.clearTurnLocked(false)
		c.mu.Unlock()
		return false
	}
	slog.Info("sent wake_claim", "claim_id", fields["claim_id"], "beam", ev.BeamIndex,
		"prob", ev.Probability, "candidate", ev.Candidate, "snr_db", fields["snr_db"])
	return true
}

func (c *Client) claimFieldsLocked() map[string]any {
	rms, noise := c.observer.ClaimMetrics()
	conf := "confident"
	if c.claimIsCandidate {
		conf = "candidate"
	}
	m := map[string]any{
		"type":           "wake_claim",
		"node_id":        c.cfg.Node.NodeID,
		"claim_id":       c.claimID,
		"confidence":     conf,
		"speech_rms_db":  rms,
		"rms_dbfs":       rms,
		"noise_floor_db": noise,
		"snr_db":         rms - noise,
		"client_ts_ms":   c.claimSentAt.UnixMilli(),
	}
	if c.claimPhrase != "" {
		m["wake_word"] = c.claimPhrase
	}
	return m
}

func (c *Client) handleMessage(ctx context.Context, msg inboundMsg) {
	switch msg.Type {
	case "hello_ack":
		if msg.NodeID != "" && msg.NodeID != c.cfg.Node.NodeID {
			slog.Error("hello_ack node_id mismatch", "got", msg.NodeID, "want", c.cfg.Node.NodeID)
			return
		}
		c.mu.Lock()
		c.groupGen = msg.Generation
		c.helloAcked = true
		if c.phase == PhaseIdle {
			c.led.SetState(c.idleLEDStateLocked())
		}
		c.updateProbeListenLocked()
		c.mu.Unlock()
		slog.Info("nodelink connected", "node_id", c.cfg.Node.NodeID, "group_id", msg.GroupID, "generation", msg.Generation)
		return
	}

	if !c.IsConnected() {
		return
	}

	switch msg.Type {
	case "announce_start", "announce_audio", "announce_end":
		c.handleAnnounceMessage(ctx, msg)
	case "wake_need_probe":
		c.handleWakeNeedProbe(msg)
	case "wake_grant":
		c.handleWakeGrant(ctx, msg)
	case "wake_yield":
		c.handleWakeYield(msg)
	case "generation_update":
		c.mu.Lock()
		if msg.Generation > c.groupGen {
			c.groupGen = msg.Generation
			if c.activeGen != 0 && msg.Generation != c.activeGen {
				c.clearTurnLocked(false)
			}
		}
		c.mu.Unlock()
	case "heartbeat_ack":
		c.handleHeartbeatAck(msg)
	case "follow_up_ack":
		c.handleFollowUpAck(msg)
	case "stop_capture":
		c.handleStopCapture(msg)
	case "audio_frame":
		c.handleAudioFrame(ctx, msg)
	case "local_cue":
		c.handleLocalCue(ctx, msg)
	case "turn_done":
		c.handleTurnDone(ctx, msg)
	case "error":
		c.handleHubError(ctx, msg)
	}
}

func (c *Client) handleWakeNeedProbe(msg inboundMsg) {
	c.mu.Lock()
	if c.phase != PhaseClaiming || msg.ClaimID != c.claimID {
		c.mu.Unlock()
		return
	}
	c.claimSentAt = time.Now()
	fields := c.claimFieldsLocked()
	if snippet := c.probe.Take(true); len(snippet) > 0 {
		fields["pcm16_b64"] = base64.StdEncoding.EncodeToString(snippet)
		c.claimSentProbe = true
	} else {
		fields["probe_unavailable"] = true
	}
	c.mu.Unlock()

	if err := c.sendJSON(fields); err != nil {
		c.failTurn("wake_probe_reply_failed")
	}
}

func (c *Client) handleWakeYield(msg inboundMsg) {
	c.mu.Lock()
	if c.phase != PhaseClaiming || (msg.ClaimID != 0 && msg.ClaimID != c.claimID) {
		c.mu.Unlock()
		return
	}
	c.clearTurnLocked(false)
	c.mu.Unlock()
	slog.Info("wake yielded", "reason", msg.Reason)
}

func (c *Client) handleWakeGrant(ctx context.Context, msg inboundMsg) {
	c.mu.Lock()
	if c.phase != PhaseClaiming || (msg.ClaimID != 0 && msg.ClaimID != c.claimID) {
		c.mu.Unlock()
		return
	}
	if msg.LeaseID == "" || msg.Generation == 0 || msg.Generation < c.groupGen || msg.TurnID == "" {
		c.mu.Unlock()
		c.failTurn("invalid_wake_grant")
		return
	}
	c.groupGen = msg.Generation
	c.activeGen = msg.Generation
	c.leaseID = msg.LeaseID
	c.claimVerified = msg.Verified
	if !c.renewLeaseLocked(c.claimSentAt, msg.TTLMS) {
		c.mu.Unlock()
		return
	}
	c.startCaptureLocked(ctx, msg.TurnID, false, msg.VADSilenceMS, 0, msg.WakeProbe)
	c.mu.Unlock()
}

func (c *Client) handleStopCapture(msg inboundMsg) {
	c.mu.Lock()
	match := c.phase == PhaseCapturing && c.turnID == msg.TurnID && (msg.Generation == 0 || msg.Generation == c.activeGen)
	c.mu.Unlock()
	if !match {
		return
	}
	slog.Info("hub endpoint stop_capture", "turn_id", msg.TurnID, "reason", msg.Reason)
	c.finishCapture(false)
}

func (c *Client) startCaptureLocked(ctx context.Context, turnID string, isFollowUp bool, vadSilenceMS, followUpWaitMS uint32, askProbe bool) {
	c.turnID = turnID
	c.phase = PhaseCapturing
	c.captureStartedAt = time.Now()
	c.led.SetState(hardware.LEDListening)
	c.updateProbeListenLocked()

	if c.cfg.Playback.DuckDuringCapture && !c.duckedForCapture {
		c.duckedForCapture = true
		go func() {
			dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if err := c.sink.Duck(dctx); err != nil {
				slog.Debug("duck during capture failed", "error", err)
			}
		}()
	}

	gentle := !isFollowUp && c.gentleVADForClaim
	c.observer.StartCapture(isFollowUp, gentle, vadSilenceMS, followUpWaitMS)

	// Send pre-wake probe for speaker voiceprint check if requested by hub.
	if askProbe && !c.claimSentProbe && !isFollowUp && !c.muted && time.Since(c.claimSentAt) <= decisionTimeout {
		if snippet := c.probe.Take(true); len(snippet) > 0 {
			probeMsg := map[string]any{
				"type":       "wake_probe",
				"turn_id":    c.turnID,
				"lease_id":   c.leaseID,
				"generation": c.activeGen,
				"pcm16_b64":  base64.StdEncoding.EncodeToString(snippet),
			}
			go func() { _ = c.sendJSON(probeMsg) }()
		}
	} else if !isFollowUp {
		c.probe.Take(false)
	}

	if isFollowUp {
		c.captureDiscardBytes = FollowUpDiscardBytes
		return
	}
	c.captureDiscardBytes = 0
	c.claimBufActive = false
	backlog := c.claimBuf
	c.claimBuf = nil
	for off := 0; off < len(backlog); {
		end := min(len(backlog), off+WindowBytes)
		chunk := append([]byte(nil), backlog[off:end]...)
		select {
		case c.audioCh <- chunk:
		default:
			go c.failTurn("audio_overflow")
			return
		}
		vad := c.observer.ObserveVoice(chunk, end == len(backlog))
		if vad == VADEnd {
			go c.finishCapture(false)
			return
		}
		if vad == VADWakeOnly {
			go c.finishCapture(true)
			return
		}
		off = end
	}
}

func (c *Client) finishCapture(wakeOnly bool) {
	c.mu.Lock()
	if c.phase != PhaseCapturing {
		c.mu.Unlock()
		return
	}
	c.observer.StopCapture()
	c.phase = PhaseProcessing
	c.turnDone = false
	c.silentDone = false
	c.wantContinue = false
	c.turnPlayed = false
	c.turnPlayedTTS = false
	c.finishingPlay = false
	c.led.SetState(hardware.LEDThinking)
	c.updateProbeListenLocked()

	turnID := c.turnID
	silentAck := wakeOnly && c.claimIsCandidate && !c.claimVerified
	var localCueName string
	var localAck, localThinking bool
	if wakeOnly && !silentAck {
		if _, ok := c.sink.CuePCM("wake_ack"); ok {
			localCueName = "wake_ack"
			localAck = true
		}
	} else if !wakeOnly {
		if _, ok := c.sink.CuePCM("thinking"); ok {
			localCueName = "thinking"
			localThinking = true
		}
	}
	if localCueName != "" {
		c.startLocalCueLocked(context.Background(), localCueName, !wakeOnly)
	}
	c.mu.Unlock()

	payload := map[string]any{
		"type":     "audio_end",
		"turn_id":  turnID,
		"language": c.cfg.Node.Language,
	}
	if wakeOnly {
		payload["wake_only"] = true
	}
	if localAck {
		payload["local_ack_played"] = true
	}
	if localThinking {
		payload["local_thinking_played"] = true
	}
	if silentAck {
		payload["silent_ack"] = true
	}
	if err := c.sendJSON(payload); err != nil {
		c.failTurn("audio_end_failed")
	}
}

