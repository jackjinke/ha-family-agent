package nodelink

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"log/slog"
	"time"

	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/hardware"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/playback"
)

func (c *Client) startLocalCueLocked(ctx context.Context, cueName string, isPlaceholder bool) bool {
	pcm, ok := c.sink.CuePCM(cueName)
	if !ok || len(pcm) == 0 {
		return false
	}
	if isPlaceholder && (c.turnPlayedTTS || c.turnDone) {
		return false
	}
	if c.cueCancel != nil {
		c.cueCancel()
	}
	cueCtx, cancel := context.WithCancel(ctx)
	c.cueCancel = cancel
	c.activeCues++
	c.led.SetState(hardware.LEDResponding)
	c.turnPlayed = true
	if !isPlaceholder {
		c.turnPlayedTTS = true
	}
	turnID := c.turnID
	gen := c.activeGen

	go func() {
		defer cancel()
		if err := c.sink.PlayCue(cueCtx, cueName, c.cfg.Playback.CuePriority, 100); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("play local cue failed", "cue", cueName, "error", err)
		}
		c.mu.Lock()
		stillMatch := c.phase == PhaseProcessing && c.turnID == turnID && c.activeGen == gen
		if stillMatch && c.activeCues > 0 {
			c.activeCues--
		}
		c.mu.Unlock()
		if stillMatch {
			c.maybeCompleteTurnPlayback(ctx, turnID, gen)
		}
	}()
	return true
}

func (c *Client) handleLocalCue(ctx context.Context, msg inboundMsg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase != PhaseProcessing || msg.TurnID != c.turnID || msg.Generation != c.activeGen || c.turnDone {
		return
	}
	isPlaceholder := msg.Cue != "wake_ack" && msg.Cue != "turn_error" && msg.Cue != "announce"
	c.startLocalCueLocked(ctx, msg.Cue, isPlaceholder)
}

func (c *Client) handleAudioFrame(ctx context.Context, msg inboundMsg) {
	c.mu.Lock()
	if c.phase != PhaseProcessing || msg.TurnID != c.turnID || msg.Generation != c.activeGen || c.turnDone {
		c.mu.Unlock()
		return
	}
	if msg.Format != "wav" || msg.SampleRate != 16000 || msg.AudioB64 == "" {
		c.mu.Unlock()
		c.finishPlaybackResult("failed")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(msg.AudioB64)
	if err != nil {
		c.mu.Unlock()
		c.finishPlaybackResult("failed")
		return
	}
	pcm, err := playback.ParsePCM16WAV(raw)
	if err != nil {
		c.mu.Unlock()
		c.finishPlaybackResult("failed")
		return
	}
	isPlaceholder := msg.Kind == "placeholder"
	if isPlaceholder && c.turnPlayedTTS {
		c.mu.Unlock()
		return
	}
	st := c.turnStream
	if st == nil {
		prio := c.cfg.Playback.TTSPriority
		if isPlaceholder {
			prio = c.cfg.Playback.CuePriority
		}
		c.mu.Unlock()
		newStream, err := c.sink.StartStream(ctx, prio, 100)
		if err != nil {
			slog.Warn("start AudioClip TTS stream failed", "error", err)
			c.finishPlaybackResult("failed")
			return
		}
		c.mu.Lock()
		if c.phase != PhaseProcessing || c.turnID != msg.TurnID || c.activeGen != msg.Generation {
			c.mu.Unlock()
			_ = newStream.Cancel(ctx)
			return
		}
		c.turnStream = newStream
		st = newStream
	}
	c.turnPlayed = true
	if !isPlaceholder {
		c.turnPlayedTTS = true
	}
	c.led.SetState(hardware.LEDResponding)
	c.mu.Unlock()

	if err := st.WritePCM16(pcm); err != nil {
		slog.Warn("write AudioClip PCM failed", "error", err)
		c.finishPlaybackResult("failed")
	}
}

func (c *Client) handleTurnDone(ctx context.Context, msg inboundMsg) {
	c.mu.Lock()
	if c.phase != PhaseProcessing || msg.TurnID != c.turnID || msg.Generation != c.activeGen {
		c.mu.Unlock()
		return
	}
	c.turnDone = true
	c.silentDone = msg.Silent
	c.hubConversationID = msg.HubConversationID
	c.wantContinue = msg.ContinueConversation && c.hubConversationID != ""
	turnID := c.turnID
	gen := c.activeGen
	c.mu.Unlock()

	go c.maybeCompleteTurnPlayback(ctx, turnID, gen)
}

func (c *Client) maybeCompleteTurnPlayback(ctx context.Context, turnID string, gen uint64) {
	c.mu.Lock()
	if c.phase != PhaseProcessing || c.turnID != turnID || c.activeGen != gen || !c.turnDone || c.finishingPlay || c.activeCues > 0 {
		c.mu.Unlock()
		return
	}
	st := c.turnStream
	silentDone := c.silentDone
	wantContinue := c.wantContinue
	played := c.turnPlayed
	if st == nil && !wantContinue && (silentDone || !played) {
		c.clearTurnLocked(false)
		c.mu.Unlock()
		return
	}
	c.finishingPlay = true
	c.mu.Unlock()

	status := "confirmed_completed"
	if st != nil {
		if err := st.Finish(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			slog.Warn("AudioClip stream finish failed", "error", err)
			status = "failed"
		}
	}
	c.finishPlaybackResult(status)
}

func (c *Client) finishPlaybackResult(status string) {
	c.mu.Lock()
	if c.phase != PhaseProcessing {
		c.mu.Unlock()
		return
	}
	turnID := c.turnID
	leaseID := c.leaseID
	gen := c.activeGen
	wantContinue := c.wantContinue && status == "confirmed_completed"
	turnDone := c.turnDone
	c.mu.Unlock()

	err := c.sendJSON(map[string]any{
		"type":             "playback_ack",
		"turn_id":          turnID,
		"lease_id":         leaseID,
		"status":           status,
		"generation":       gen,
		"lease_generation": gen,
	})

	c.mu.Lock()
	if c.phase != PhaseProcessing || c.turnID != turnID || c.activeGen != gen {
		c.mu.Unlock()
		return
	}
	if err == nil && wantContinue {
		c.stopTurnStreamLocked()
		c.phase = PhaseFollowUpArmed
		c.mu.Unlock()
		c.startFollowUp()
		return
	}
	if !turnDone {
		c.cancelInFlightLocked("playback_failed", false)
		c.mu.Unlock()
		return
	}
	c.clearTurnLocked(false)
	c.mu.Unlock()
}

func (c *Client) startFollowUp() {
	c.mu.Lock()
	if c.phase != PhaseFollowUpArmed || c.conn == nil || !c.helloAcked {
		c.mu.Unlock()
		return
	}
	if c.expireLeaseLocked(time.Now()) {
		c.mu.Unlock()
		return
	}
	c.phase = PhaseFollowUpPending
	c.followUpSentAt = time.Now()
	payload := map[string]any{
		"type":                "follow_up_start",
		"node_id":             c.cfg.Node.NodeID,
		"hub_conversation_id": c.hubConversationID,
		"lease_id":            c.leaseID,
		"generation":          c.activeGen,
	}
	c.mu.Unlock()

	if err := c.sendJSON(payload); err != nil {
		c.mu.Lock()
		c.clearTurnLocked(false)
		c.mu.Unlock()
	}
}

func (c *Client) handleFollowUpAck(msg inboundMsg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase != PhaseFollowUpPending || msg.LeaseID != c.leaseID || msg.HubConversationID != c.hubConversationID {
		return
	}
	if !c.renewLeaseLocked(c.followUpSentAt, msg.TTLMS) {
		return
	}
	c.startCaptureLocked(context.Background(), msg.TurnID, true, msg.VADSilenceMS, msg.FollowUpWaitMS, false)
}

func (c *Client) handleHeartbeatAck(msg inboundMsg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if msg.ReqID == 0 || msg.LeaseID != c.leaseID || msg.TTLMS == 0 {
		return
	}
	sentAt, ok := c.pendingHB[msg.ReqID]
	if !ok {
		return
	}
	delete(c.pendingHB, msg.ReqID)
	c.renewLeaseLocked(sentAt, msg.TTLMS)
}

func (c *Client) handleHubError(ctx context.Context, msg inboundMsg) {
	c.mu.Lock()
	if msg.TurnID != "" && msg.TurnID != c.turnID {
		c.mu.Unlock()
		return
	}
	if msg.Generation != 0 && msg.Generation != c.activeGen {
		c.mu.Unlock()
		return
	}
	showErr := msg.Code != "empty_transcript"
	if c.phase == PhaseProcessing && !c.turnPlayedTTS && !c.turnDone && showErr {
		if c.startLocalCueLocked(ctx, "turn_error", false) {
			c.led.SetState(hardware.LEDWarn)
			c.turnDone = true
			c.wantContinue = false
			c.mu.Unlock()
			return
		}
	}
	c.mu.Unlock()
	c.failTurn(msg.Code)
	if showErr {
		c.flashErrorLED(3 * time.Second)
	}
}

func (c *Client) flashErrorLED(dur time.Duration) {
	c.mu.Lock()
	if c.phase != PhaseIdle {
		c.mu.Unlock()
		return
	}
	c.led.SetState(hardware.LEDWarn)
	c.mu.Unlock()

	time.AfterFunc(dur, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.phase == PhaseIdle {
			c.led.SetState(c.idleLEDStateLocked())
		}
	})
}

func (c *Client) idleLEDStateLocked() hardware.LEDState {
	if !c.helloAcked {
		return hardware.LEDOffline
	}
	if c.muted {
		return hardware.LEDMuted
	}
	return hardware.LEDIdle
}

func (c *Client) handleAnnounceMessage(ctx context.Context, msg inboundMsg) {
	switch msg.Type {
	case "announce_start":
		c.mu.Lock()
		if c.phase != PhaseIdle {
			c.mu.Unlock()
			_ = c.sendJSON(map[string]any{"type": "announce_ack", "announce_id": msg.AnnounceID, "status": "busy"})
			return
		}
		vol := msg.VolumePct
		if vol <= 0 || vol > 100 {
			vol = 100
		}
		c.phase = PhaseAnnouncing
		c.announceID = msg.AnnounceID
		c.announceVolumePct = vol
		c.announceLastActive = time.Now()
		c.announcePlayed = false
		c.led.SetState(hardware.LEDResponding)
		c.updateProbeListenLocked()
		c.mu.Unlock()

		st, err := c.sink.StartStream(ctx, c.cfg.Playback.AnnouncePriority, vol)
		if err != nil {
			c.finishAnnounce("failed")
			return
		}
		c.mu.Lock()
		if c.phase != PhaseAnnouncing || c.announceID != msg.AnnounceID {
			c.mu.Unlock()
			_ = st.Cancel(ctx)
			return
		}
		c.announceStream = st
		if msg.Cue != "" {
			if cuePCM, ok := c.sink.CuePCM(msg.Cue); ok && len(cuePCM) > 0 {
				_ = st.WritePCM16(cuePCM)
				c.announcePlayed = true
			}
		}
		c.mu.Unlock()

	case "announce_audio":
		c.mu.Lock()
		if c.phase != PhaseAnnouncing || c.announceID != msg.AnnounceID || c.announceStream == nil {
			c.mu.Unlock()
			return
		}
		c.announceLastActive = time.Now()
		st := c.announceStream
		c.mu.Unlock()

		raw, err := base64.StdEncoding.DecodeString(msg.AudioB64)
		if err != nil {
			c.finishAnnounce("failed")
			return
		}
		pcm, err := playback.ParsePCM16WAV(raw)
		if err != nil {
			c.finishAnnounce("failed")
			return
		}
		if err := st.WritePCM16(pcm); err != nil {
			c.finishAnnounce("failed")
			return
		}
		c.mu.Lock()
		c.announcePlayed = true
		c.mu.Unlock()

	case "announce_end":
		c.mu.Lock()
		if c.phase != PhaseAnnouncing || c.announceID != msg.AnnounceID {
			c.mu.Unlock()
			return
		}
		st := c.announceStream
		cancelled := msg.Cancelled
		c.mu.Unlock()

		if cancelled {
			if st != nil {
				_ = st.Cancel(ctx)
			}
			c.finishAnnounce("cancelled")
			return
		}
		go func() {
			status := "confirmed_completed"
			if st != nil {
				if err := st.Finish(ctx); err != nil {
					if errors.Is(err, context.Canceled) {
						return
					}
					status = "failed"
				}
			}
			c.finishAnnounce(status)
		}()
	}
}

func (c *Client) finishAnnounce(status string) {
	c.mu.Lock()
	if c.phase != PhaseAnnouncing {
		c.mu.Unlock()
		return
	}
	annID := c.announceID
	c.clearTurnLocked(false)
	c.mu.Unlock()
	_ = c.sendJSON(map[string]any{
		"type":        "announce_ack",
		"announce_id": annID,
		"status":      status,
	})
}

func (c *Client) tick(ctx context.Context) {
	now := time.Now()
	c.mu.Lock()
	if c.phase == PhaseIdle {
		c.mu.Unlock()
		return
	}
	if c.expireLeaseLocked(now) {
		c.mu.Unlock()
		return
	}
	if (c.phase == PhaseClaiming && now.Sub(c.claimSentAt) > decisionTimeout) ||
		(c.phase == PhaseFollowUpPending && now.Sub(c.followUpSentAt) > decisionTimeout) {
		c.cancelInFlightLocked("decision_timeout", false)
		c.mu.Unlock()
		return
	}
	if c.phase == PhaseCapturing && now.Sub(c.captureStartedAt) > captureTimeout {
		c.cancelInFlightLocked("capture_timeout", false)
		c.mu.Unlock()
		return
	}
	if c.phase == PhaseAnnouncing && now.Sub(c.announceLastActive) > announceInactivityLimit {
		annID := c.announceID
		st := c.announceStream
		c.clearTurnLocked(false)
		c.mu.Unlock()
		if st != nil {
			_ = st.Cancel(ctx)
		}
		_ = c.sendJSON(map[string]any{"type": "announce_ack", "announce_id": annID, "status": "failed"})
		return
	}
	var hbPayload map[string]any
	if c.leaseID != "" && !c.hbDueAt.IsZero() && !now.Before(c.hbDueAt) {
		c.hbSeq++
		if c.hbSeq == 0 {
			c.hbSeq = 1
		}
		reqID := c.hbSeq
		c.hbDueAt = now.Add(c.hbInterval)
		c.pendingHB[reqID] = now
		hbPayload = map[string]any{
			"type":     "heartbeat",
			"lease_id": c.leaseID,
			"req_id":   reqID,
		}
	}
	c.mu.Unlock()
	if hbPayload != nil {
		_ = c.sendJSON(hbPayload)
	}
}

func (c *Client) renewLeaseLocked(sentAt time.Time, ttlMS uint32) bool {
	ttl := c.leaseTTL
	if ttlMS > 0 {
		ttl = time.Duration(ttlMS) * time.Millisecond
		c.leaseTTL = ttl
	}
	candidate := sentAt.Add(ttl)
	if c.leaseDeadline.IsZero() || candidate.After(c.leaseDeadline) {
		c.leaseDeadline = candidate
	}
	c.hbInterval = max(100*time.Millisecond, ttl/3)
	nextDue := sentAt.Add(c.hbInterval)
	if c.hbDueAt.IsZero() || nextDue.After(c.hbDueAt) {
		c.hbDueAt = nextDue
	}
	return !c.expireLeaseLocked(time.Now())
}

func (c *Client) expireLeaseLocked(now time.Time) bool {
	if c.leaseDeadline.IsZero() || now.Before(c.leaseDeadline) {
		return false
	}
	slog.Warn("nodelink wake lease expired")
	c.clearTurnLocked(false)
	return true
}

func (c *Client) failTurn(reason string) {
	c.mu.Lock()
	c.cancelInFlightLocked(reason, false)
	c.mu.Unlock()
}

func (c *Client) prepareCancelInFlightLocked(reason string, preserveProbe bool) map[string]any {
	wasAnnouncing := c.phase == PhaseAnnouncing
	hadTurn := c.phase != PhaseIdle
	annID := c.announceID
	turnID := c.turnID
	leaseID := c.leaseID
	connected := c.conn != nil && c.helloAcked
	c.clearTurnLocked(preserveProbe)

	if wasAnnouncing && connected {
		return map[string]any{"type": "announce_ack", "announce_id": annID, "status": "cancelled"}
	}
	if hadTurn && connected {
		return map[string]any{
			"type":     "turn_cancel",
			"turn_id":  turnID,
			"lease_id": leaseID,
			"reason":   reason,
		}
	}
	return nil
}

func (c *Client) cancelInFlightLocked(reason string, preserveProbe bool) {
	if msg := c.prepareCancelInFlightLocked(reason, preserveProbe); msg != nil {
		go func() {
			_ = c.sendJSON(msg)
		}()
	}
}

func (c *Client) stopTurnStreamLocked() {
	if c.cueCancel != nil {
		c.cueCancel()
		c.cueCancel = nil
	}
	c.activeCues = 0
	if c.turnStream != nil {
		st := c.turnStream
		c.turnStream = nil
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = st.Cancel(ctx)
		}()
	}
	if c.announceStream != nil {
		st := c.announceStream
		c.announceStream = nil
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = st.Cancel(ctx)
		}()
	}
}

func (c *Client) clearTurnLocked(preserveProbe bool) {
	c.stopTurnStreamLocked()
	c.observer.StopCapture()
	c.phase = PhaseIdle
	c.claimID = 0
	c.gentleVADForClaim = false
	c.claimIsCandidate = false
	c.claimVerified = false
	c.claimSentProbe = false
	c.claimPhrase = ""
	c.claimBufActive = false
	c.claimBuf = nil
	c.captureDiscardBytes = 0
	if !preserveProbe {
		c.probe.Take(false)
	}
	c.activeGen = 0
	c.leaseID = ""
	c.turnID = ""
	c.hubConversationID = ""
	c.announceID = ""
	c.announceVolumePct = 100
	c.announcePlayed = false
	c.leaseDeadline = time.Time{}
	c.hbDueAt = time.Time{}
	clear(c.pendingHB)
	c.turnPlayed = false
	c.turnPlayedTTS = false
	c.turnDone = false
	c.silentDone = false
	c.wantContinue = false
	c.finishingPlay = false
	if c.duckedForCapture {
		c.duckedForCapture = false
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = c.sink.Unduck(ctx)
		}()
	}
	c.led.SetState(c.idleLEDStateLocked())
	c.updateProbeListenLocked()
}

func int16ToBytes(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[2*i:2*i+2], uint16(s))
	}
	return out
}
