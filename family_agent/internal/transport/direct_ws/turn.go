package direct_ws

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
)

func (c *nodeConn) runTurn(
	ctx context.Context,
	cancel context.CancelFunc,
	turnID, leaseID string,
	gen uint64,
	convID string,
	isFollowUp bool,
	pcm []byte,
	language string,
) {
	defer cancel()
	defer func() {
		c.mu.Lock()
		if c.activeTurnID == turnID {
			c.stopHeartbeatLocked()
		}
		c.mu.Unlock()
	}()

	// Renew lease atomically at turn admission and keep it alive ONLY while hub processing runs.
	if !c.isLeaseValidForGeneration(leaseID, gen) {
		c.failActiveTurn(turnID, gen, leaseID, "lease_lost", "wake lease expired before turn start", false)
		return
	}
	ttl, ok := c.server.deps.Nodes.RenewLeaseWithTTL(leaseID)
	if !ok {
		c.failActiveTurn(turnID, gen, leaseID, "lease_lost", "wake lease expired before turn start", false)
		return
	}
	c.mu.Lock()
	if !c.isCurrentTurnLocked(turnID, gen) {
		c.mu.Unlock()
		return
	}
	c.startTurnHeartbeatLocked(ctx, turnID, leaseID, gen, ttl)
	c.mu.Unlock()

	if len(pcm) == 0 {
		c.failActiveTurn(turnID, gen, leaseID, "empty_audio", "no captured audio supplied", false)
		return
	}
	// Enforce canonical raw 16 kHz mono PCM16 at the direct_ws boundary so ASR and speaker
	// identification consume the exact same sample sequence with zero container-header divergence.
	if speech.IsWAV(pcm) || len(pcm)%2 != 0 {
		c.failActiveTurn(turnID, gen, leaseID, "invalid_audio_format", "direct_ws expects raw 16 kHz mono PCM16 frames", false)
		return
	}
	text, err := c.server.deps.Speech.Transcribe(ctx, pcm, language)
	if err != nil {
		c.failActiveTurn(turnID, gen, leaseID, "stt_failed", err.Error(), false)
		return
	}
	transcript := strings.TrimSpace(text)
	if transcript == "" {
		c.failActiveTurn(turnID, gen, leaseID, "empty_transcript", "speech recognition returned empty text", false)
		return
	}

	speaker := c.server.deps.Identity.Resolve(ctx, identity.IdentityInput{
		Node:       c.profile,
		AudioPCM16: pcm,
		TurnID:     turnID,
	})
	if speaker.Kind == domain.IdentityIdentified && speaker.MemberID != "" {
		c.server.deps.Nodes.RecordMemberPresence(speaker.MemberID, c.profile.NodeID, c.server.deps.Clock())
	}

	in := brain.TurnInput{
		TurnID:               turnID,
		HubConversationID:    convID,
		ContinuationVerified: isFollowUp,
		LeaseID:              leaseID,
		Node:                 c.profile,
		Speaker:              speaker,
		Transcript:           transcript,
		ReceivedAt:           c.server.deps.Clock(),
		TransportMode:        "direct_ws",
	}

	events := c.server.deps.Brain.RunTurn(ctx, in)
	var (
		wantContinue bool
		finalConvID  = convID
		responseText strings.Builder
	)

	for ev := range events {
		if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
			cancel()
			c.cancelActiveTurnIfOwned(turnID, gen)
			return
		}
		switch ev.Kind {
		case brain.EventPlaceholder:
			if wav, text, ok := c.server.deps.Speech.CachedPlaceholder(ev.PlaceholderKey); ok && len(wav) > 0 {
				if err := c.sendAudioWAV(ctx, turnID, leaseID, gen, "placeholder", ev.PlaceholderKey, text, wav); err != nil {
					cancel()
					c.failActiveTurn(turnID, gen, leaseID, "audio_delivery_failed", err.Error(), true)
					return
				}
			}
		case brain.EventTextClause:
			responseText.WriteString(ev.Text)
			wav, err := c.server.deps.Speech.Synthesize(ctx, ev.Text, speaker.Policy.SpeechPace)
			if err != nil {
				cancel()
				slog.WarnContext(ctx, "direct_ws clause TTS failed", "turn_id", turnID, "error", err)
				c.failActiveTurn(turnID, gen, leaseID, "tts_failed", err.Error(), true)
				return
			}
			if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
				cancel()
				c.cancelActiveTurnIfOwned(turnID, gen)
				return
			}
			if err := c.sendAudioWAV(ctx, turnID, leaseID, gen, "tts", "", ev.Text, wav); err != nil {
				cancel()
				c.failActiveTurn(turnID, gen, leaseID, "audio_delivery_failed", err.Error(), true)
				return
			}
		case brain.EventContinueConversation:
			wantContinue = ev.Continue
		case brain.EventGenerationDone:
			if ev.Audit != nil && ev.Audit.HubConversationID != "" {
				finalConvID = ev.Audit.HubConversationID
			}
		case brain.EventError:
			msg := "turn execution failed"
			if ev.Err != nil {
				msg = ev.Err.Error()
			}
			cancel()
			c.failActiveTurn(turnID, gen, leaseID, "turn_failed", msg, true)
			return
		}
	}

	if !c.isLeaseValidForGeneration(leaseID, gen) {
		c.cancelActiveTurnIfOwned(turnID, gen)
		return
	}

	// Fence terminal state mutation under c.mu so a cancelled turn can never overwrite a replacement turn.
	c.mu.Lock()
	if !c.isCurrentTurnLocked(turnID, gen) {
		c.mu.Unlock()
		return
	}
	c.stopHeartbeatLocked()
	c.activeTurnID = ""
	c.turnCancel = nil
	c.pendingAckTurnID = turnID
	c.pendingAckLeaseID = leaseID
	c.pendingAckGen = gen
	c.pendingAckConvID = finalConvID
	c.pendingContinue = wantContinue && finalConvID != ""
	// Follow-up is NEVER armed until playback_ack confirms confirmed_completed.
	c.armedTurnID = ""
	c.armedConvID = ""
	c.armedLeaseID = ""
	c.armedGen = 0
	c.startLeaseExpiryWatchLocked(turnID, leaseID, gen, ttl)
	c.mu.Unlock()

	if err := c.writeJSON(map[string]any{
		"type":                  "turn_done",
		"turn_id":               turnID,
		"hub_conversation_id":   finalConvID,
		"generation":            gen,
		"continue_conversation": wantContinue && finalConvID != "",
		"response_text":         responseText.String(),
	}); err != nil {
		c.failPendingAckOnWriteError(turnID, leaseID)
	}
}

func (c *nodeConn) sendAudioWAV(
	ctx context.Context,
	turnID, leaseID string,
	gen uint64,
	kind, placeholderKey, text string,
	wav []byte,
) error {
	pcm := wav
	if speech.IsWAV(wav) {
		stripped, err := speech.StripWAVHeader(wav)
		if err != nil {
			return err
		}
		pcm = stripped
	}
	if len(pcm) == 0 {
		return nil
	}
	// Ensure even byte chunk boundary for 16-bit PCM samples.
	chunkLimit := maxAudioChunkPCMBytes &^ 1
	for off, idx := 0, 0; off < len(pcm); off, idx = off+chunkLimit, idx+1 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
			return errors.New("turn or lease invalidated during audio delivery")
		}
		end := min(len(pcm), off+chunkLimit)
		chunkWAV := speech.WrapPCM16AsWAV(pcm[off:end], 16000)
		frame := map[string]any{
			"type":        "audio_frame",
			"turn_id":     turnID,
			"generation":  gen,
			"kind":        kind,
			"format":      "wav",
			"sample_rate": 16000,
			"chunk_index": idx,
			"final_chunk": end == len(pcm),
			"audio_b64":   base64.StdEncoding.EncodeToString(chunkWAV),
		}
		if idx == 0 {
			if placeholderKey != "" {
				frame["placeholder_key"] = placeholderKey
			}
			if text != "" {
				frame["text"] = text
			}
		}
		if err := c.writeJSON(frame); err != nil {
			return err
		}
	}
	return nil
}

func (c *nodeConn) cancelActiveTurnIfOwned(turnID string, gen uint64) {
	c.mu.Lock()
	current := c.isCurrentTurnLocked(turnID, gen)
	if current {
		c.stopHeartbeatLocked()
		c.activeTurnID = ""
		c.turnCancel = nil
		c.priorFollowUpTurnID = ""
	}
	c.mu.Unlock()
	if current {
		c.server.deps.Brain.AcknowledgePlayback(turnID, brain.PlaybackOutcome{Status: brain.PlaybackCancelled})
	}
}

func (c *nodeConn) failActiveTurn(turnID string, gen uint64, leaseID, code, message string, ackBrain bool) {
	c.mu.Lock()
	current := c.isCurrentTurnLocked(turnID, gen)
	if current {
		c.stopHeartbeatLocked()
		c.activeTurnID = ""
		c.activeLeaseID = ""
		c.activeGen = 0
		c.turnCancel = nil
		c.armedTurnID = ""
		c.armedConvID = ""
		c.armedLeaseID = ""
		c.armedGen = 0
		c.priorFollowUpTurnID = ""
	}
	c.mu.Unlock()

	// Settle terminal failure ONLY if this worker still owned the turn (never overwrite PlaybackCancelled).
	if current {
		if ackBrain {
			c.server.deps.Brain.AcknowledgePlayback(turnID, brain.PlaybackOutcome{Status: brain.PlaybackFailed})
		}
		c.sendTurnError(turnID, gen, code, message)
		c.releaseLeaseAndBroadcast(leaseID)
	}
}
func (c *nodeConn) failPendingAckOnWriteError(turnID, leaseID string) {
	c.mu.Lock()
	matched := c.pendingAckTurnID == turnID
	if matched {
		c.pendingAckTurnID = ""
		c.pendingAckLeaseID = ""
		c.pendingAckGen = 0
		c.pendingAckConvID = ""
		c.pendingContinue = false
		c.activeLeaseID = ""
		c.activeGen = 0
	}
	c.mu.Unlock()
	if matched {
		c.server.deps.Brain.AcknowledgePlayback(turnID, brain.PlaybackOutcome{Status: brain.PlaybackFailed})
		c.releaseLeaseAndBroadcast(leaseID)
	}
}
