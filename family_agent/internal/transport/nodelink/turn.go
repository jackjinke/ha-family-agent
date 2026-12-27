package nodelink

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
)

// runWakeAckTurn delivers the wake acknowledgment if the satellite hasn't played
// it yet, then arms the follow-up so the user can speak their command naturally.
// When silentAck is true (e.g. a low-confidence candidate wake with no command),
// it closes the turn silently without audio and without arming follow-up.
func (c *nodeConn) runWakeAckTurn(ctx context.Context, cancel context.CancelFunc, turnID, leaseID string, gen uint64, localAckPlayed, silentAck bool) {
	defer cancel()
	defer func() {
		c.mu.Lock()
		if c.activeTurnID == turnID {
			c.stopHeartbeatLocked()
		}
		c.mu.Unlock()
	}()
	if !c.isLeaseValidForGeneration(leaseID, gen) {
		c.failActiveTurn(turnID, gen, leaseID, "lease_lost", "wake lease expired before wake ack", false)
		return
	}
	ttl, ok := c.server.deps.Nodes.RenewLeaseWithTTL(leaseID)
	if !ok {
		c.failActiveTurn(turnID, gen, leaseID, "lease_lost", "wake lease expired before wake ack", false)
		return
	}
	c.mu.Lock()
	if !c.isCurrentTurnLocked(turnID, gen) {
		c.mu.Unlock()
		return
	}
	c.startTurnHeartbeatLocked(ctx, turnID, leaseID, gen, ttl)
	c.mu.Unlock()

	text, _ := c.server.deps.Speech.PlaceholderText("wake_ack")
	if text == "" {
		if strings.HasPrefix(strings.ToLower(c.server.deps.Language), "zh") {
			text = "我在。"
		} else {
			text = "Yes?"
		}
	}
	if silentAck {
		c.mu.Lock()
		if !c.isCurrentTurnLocked(turnID, gen) {
			c.mu.Unlock()
			return
		}
		c.stopHeartbeatLocked()
		c.activeTurnID = ""
		c.activeLeaseID = ""
		c.activeGen = 0
		c.turnCancel = nil
		c.speaker.reset()
		cap := c.takeCaptureLocked()
		c.mu.Unlock()
		cap.finish(brain.PlaybackConfirmedCompleted, "")
		_ = c.writeJSON(map[string]any{
			"type":                  "turn_done",
			"turn_id":               turnID,
			"generation":            gen,
			"continue_conversation": false,
			"silent":                true,
			"response_text":         "",
		})
		c.releaseLeaseAndBroadcast(leaseID)
		return
	}
	if !localAckPlayed {
		if c.hasLocalCue("wake_ack") {
			if err := c.sendLocalCue(turnID, leaseID, gen, "wake_ack"); err != nil {
				c.failActiveTurn(turnID, gen, leaseID, "audio_delivery_failed", err.Error(), false)
				return
			}
		} else {
			wav, cachedText, ok := c.server.deps.Speech.CachedPlaceholder("wake_ack")
			if ok && cachedText != "" {
				text = cachedText
			}
			if !ok || len(wav) == 0 {
				var err error
				wav, err = c.server.deps.Speech.Synthesize(ctx, text, c.profile.DefaultSpeechPace)
				if err != nil {
					c.failActiveTurn(turnID, gen, leaseID, "tts_failed", err.Error(), false)
					return
				}
			}
			if err := c.sendAudioWAV(ctx, turnID, leaseID, gen, "placeholder", "wake_ack", text, wav); err != nil {
				c.failActiveTurn(turnID, gen, leaseID, "audio_delivery_failed", err.Error(), false)
				return
			}
		}
	}
	convID := domain.NewID("conv")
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
	c.pendingAckConvID = convID
	c.pendingContinue = true
	c.pendingAckWakeOnly = true
	if t := c.capture; t != nil {
		t.Reply, t.ConversationID = text, convID
		t.delivered = time.Now()
	}
	c.armedTurnID = ""
	c.armedConvID = ""
	c.armedLeaseID = ""
	c.armedGen = 0
	c.startLeaseExpiryWatchLocked(turnID, leaseID, gen, ttl)
	c.mu.Unlock()

	if err := c.writeJSON(map[string]any{
		"type":                  "turn_done",
		"turn_id":               turnID,
		"hub_conversation_id":   convID,
		"generation":            gen,
		"continue_conversation": true,
		"response_text":         text,
	}); err != nil {
		c.failPendingAckOnWriteError(turnID, leaseID)
	}
}

func (c *nodeConn) runTurn(
	ctx context.Context,
	cancel context.CancelFunc,
	turnID, leaseID string,
	gen uint64,
	convID string,
	isFollowUp bool,
	isSoftFollowUp bool,
	localThinkingPlayed bool,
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
	// Enforce canonical raw 16 kHz mono PCM16 at the nodelink boundary so ASR and speaker
	// identification consume the exact same sample sequence with zero container-header divergence.
	if speech.IsWAV(pcm) || len(pcm)%2 != 0 {
		c.failActiveTurn(turnID, gen, leaseID, "invalid_audio_format", "nodelink expects raw 16 kHz mono PCM16 frames", false)
		return
	}
	c.mu.Lock()
	if !c.isCurrentTurnLocked(turnID, gen) {
		c.mu.Unlock()
		return
	}
	check := c.speaker
	c.speaker = speakerCheck{}
	if t := c.capture; t != nil {
		// Match the HA collector's 2 MiB WAV limit, without truncating ASR input.
		if len(pcm) > (2<<20)-44 {
			t.Skipped = "size_limit"
		} else {
			t.pcm, t.PCMBytes = pcm, len(pcm)
		}
	}
	c.mu.Unlock()
	sttStart := time.Now()
	identification := c.identify(ctx, turnID, pcm, check)
	text, err := c.server.deps.Speech.Transcribe(ctx, pcm, language)
	transcript := strings.TrimSpace(text)
	c.mu.Lock()
	if t := c.capture; t != nil && t.TurnID == turnID {
		t.Timings["stt_ms"] = time.Since(sttStart).Milliseconds()
		if err == nil {
			t.Transcript = transcript
		}
	}
	c.mu.Unlock()
	if err != nil {
		c.failActiveTurn(turnID, gen, leaseID, "stt_failed", err.Error(), false)
		return
	}
	if transcript == "" {
		c.failActiveTurn(turnID, gen, leaseID, "empty_transcript", "speech recognition returned empty text", false)
		return
	}

	var identified identifiedTurn
	select {
	case identified = <-identification:
	case <-ctx.Done():
		c.cancelActiveTurnIfOwned(turnID, gen)
		return
	}
	speaker, wakeSpeaker := identified.speaker, identified.wakeSpeaker
	if ctx.Err() != nil || !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
		c.cancelActiveTurnIfOwned(turnID, gen)
		return
	}
	if speaker.Kind == domain.IdentityIdentified && speaker.MemberID != "" {
		c.server.deps.Nodes.RecordMemberPresence(speaker.MemberID, c.profile.NodeID, c.server.deps.Clock())
	}

	in := brain.TurnInput{
		TurnID:               turnID,
		HubConversationID:    convID,
		ContinuationVerified: isFollowUp,
		SoftFollowUp:         isSoftFollowUp,
		LeaseID:              leaseID,
		Node:                 c.profile,
		Speaker:              speaker,
		WakeSpeaker:          wakeSpeaker,
		Transcript:           transcript,
		ReceivedAt:           c.server.deps.Clock(),
		TransportMode:        "nodelink",
	}

	events := c.server.deps.Brain.RunTurn(ctx, in)
	var (
		wantContinue   bool
		softFollowUp   bool
		followUpWaitMS int
		finalConvID    = convID
		responseText   strings.Builder
	)

	type audioJob struct {
		kind           string
		placeholderKey string
		localCue       string
		text           string
		chunks         chan []byte
		errCh          chan error
	}
	var textQueued atomic.Bool
	jobsCh := make(chan *audioJob, 16)
	synthSem := make(chan struct{}, 2)
	type sendFailure struct {
		code    string
		message string
		cancel  bool
	}
	sendDone := make(chan *sendFailure, 1)
	go func() {
		for job := range jobsCh {
			if job.kind == "placeholder" && textQueued.Load() {
				continue
			}
			if job.localCue != "" {
				if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
					cancel()
					sendDone <- &sendFailure{cancel: true}
					return
				}
				if err := c.sendLocalCue(turnID, leaseID, gen, job.localCue); err != nil {
					cancel()
					sendDone <- &sendFailure{code: "audio_delivery_failed", message: err.Error()}
					return
				}
				continue
			}
			first := true
			for wav := range job.chunks {
				if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
					cancel()
					sendDone <- &sendFailure{cancel: true}
					return
				}
				txt := ""
				pk := ""
				if first {
					txt = job.text
					pk = job.placeholderKey
					first = false
				}
				if err := c.sendAudioWAV(ctx, turnID, leaseID, gen, job.kind, pk, txt, wav); err != nil {
					cancel()
					sendDone <- &sendFailure{code: "audio_delivery_failed", message: err.Error()}
					return
				}
			}
			if err := <-job.errCh; err != nil {
				cancel()
				if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
					sendDone <- &sendFailure{cancel: true}
					return
				}
				slog.WarnContext(ctx, "nodelink clause TTS failed", "turn_id", turnID, "error", err)
				sendDone <- &sendFailure{code: "tts_failed", message: err.Error()}
				return
			}
		}
		sendDone <- nil
	}()

	enqueueLocalCue := func(key string) bool {
		job := &audioJob{kind: "placeholder", placeholderKey: key, localCue: key}
		select {
		case jobsCh <- job:
			return true
		case <-ctx.Done():
			return false
		}
	}

	enqueuePlaceholder := func(key, text string, wav []byte) bool {
		job := &audioJob{
			kind: "placeholder", placeholderKey: key, text: text,
			chunks: make(chan []byte, 1), errCh: make(chan error, 1),
		}
		job.chunks <- wav
		close(job.chunks)
		job.errCh <- nil
		select {
		case jobsCh <- job:
			return true
		case <-ctx.Done():
			return false
		}
	}

	enqueueTTS := func(clauseText string) bool {
		job := &audioJob{
			kind: "tts", text: clauseText,
			chunks: make(chan []byte, 16), errCh: make(chan error, 1),
		}
		select {
		case jobsCh <- job:
		case <-ctx.Done():
			return false
		}
		go func() {
			defer close(job.chunks)
			select {
			case synthSem <- struct{}{}:
				defer func() { <-synthSem }()
			case <-ctx.Done():
				job.errCh <- ctx.Err()
				return
			}
			if streamer, ok := c.server.deps.Speech.(speech.StreamingSynthesizer); ok {
				err := streamer.SynthesizeStream(ctx, clauseText, speaker.Policy.SpeechPace, func(wav []byte) error {
					select {
					case job.chunks <- wav:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				job.errCh <- err
				return
			}
			wav, err := c.server.deps.Speech.Synthesize(ctx, clauseText, speaker.Policy.SpeechPace)
			if err == nil && len(wav) > 0 {
				select {
				case job.chunks <- wav:
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
			job.errCh <- err
		}()
		return true
	}

	var (
		brainErr     string
		sentAnyAudio bool
	)
	for ev := range events {
		if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
			cancel()
			close(jobsCh)
			<-sendDone
			c.cancelActiveTurnIfOwned(turnID, gen)
			return
		}
		switch ev.Kind {
		case brain.EventPlaceholder:
			if textQueued.Load() || (localThinkingPlayed && ev.PlaceholderKey == "thinking") {
				continue
			}
			if c.hasLocalCue(ev.PlaceholderKey) {
				if enqueueLocalCue(ev.PlaceholderKey) {
					sentAnyAudio = true
				}
			} else if wav, text, ok := c.server.deps.Speech.CachedPlaceholder(ev.PlaceholderKey); ok && len(wav) > 0 {
				if enqueuePlaceholder(ev.PlaceholderKey, text, wav) {
					sentAnyAudio = true
				}
			}
		case brain.EventTextClause:
			textQueued.Store(true)
			responseText.WriteString(ev.Text)
			if enqueueTTS(ev.Text) {
				sentAnyAudio = true
			}
		case brain.EventContinueConversation:
			wantContinue = ev.Continue
			softFollowUp = ev.SoftFollowUp
			followUpWaitMS = ev.FollowUpWaitMS
		case brain.EventGenerationDone:
			if ev.Audit != nil && ev.Audit.HubConversationID != "" {
				finalConvID = ev.Audit.HubConversationID
			}
			c.mu.Lock()
			if t := c.capture; t != nil && t.TurnID == turnID && ev.Audit != nil {
				t.ConversationID, t.RoomID = finalConvID, ev.Audit.RoomID
				t.Speaker, t.Reply = ev.Audit.SpeakerKind, responseText.String()
				t.Generation = ev.Audit.GenerationStatus
				t.Timings["generation_ms"] = ev.Audit.TotalMS
				t.Timings["ttfa_ms"] = ev.Audit.TTFAMS
			}
			c.mu.Unlock()
		case brain.EventError:
			brainErr = "turn execution failed"
			if ev.Err != nil {
				brainErr = ev.Err.Error()
			}
			cancel()
		}
	}
	close(jobsCh)
	sendFail := <-sendDone
	if sendFail != nil && !sendFail.cancel {
		c.failActiveTurn(turnID, gen, leaseID, sendFail.code, sendFail.message, true)
		return
	}
	if brainErr != "" {
		c.failActiveTurn(turnID, gen, leaseID, "turn_failed", brainErr, true)
		return
	}
	if sendFail != nil {
		c.cancelActiveTurnIfOwned(turnID, gen)
		return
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
	if responseText.Len() == 0 && !wantContinue && !sentAnyAudio {
		c.activeLeaseID = ""
		c.activeGen = 0
		c.speaker.reset()
		c.armedTurnID = ""
		c.armedConvID = ""
		c.armedLeaseID = ""
		c.armedGen = 0
		if t := c.capture; t != nil {
			t.delivered = time.Now()
			t.Timings["processing_ms"] = time.Since(sttStart).Milliseconds()
		}
		cap := c.takeCaptureLocked()
		c.mu.Unlock()
		cap.finish(brain.PlaybackConfirmedCompleted, "")
		_ = c.writeJSON(map[string]any{
			"type":                  "turn_done",
			"turn_id":               turnID,
			"hub_conversation_id":   finalConvID,
			"generation":            gen,
			"continue_conversation": false,
			"silent":                true,
			"response_text":         "",
		})
		c.releaseLeaseAndBroadcast(leaseID)
		return
	}
	c.pendingAckTurnID = turnID
	c.pendingAckLeaseID = leaseID
	c.pendingAckGen = gen
	c.pendingAckConvID = finalConvID
	c.pendingContinue = wantContinue && finalConvID != ""
	c.pendingSoftFollow = c.pendingContinue && softFollowUp
	if c.pendingContinue {
		c.pendingFollowWaitMS = followUpWaitMS
		c.speaker.prior = &identity.VoicePrincipal{Kind: speaker.Kind, MemberID: speaker.MemberID}
		c.speaker.wake = wakeSpeaker
		c.speaker.vadMS = speaker.Policy.VADSilenceMS
	} else {
		c.pendingFollowWaitMS = 0
	}
	c.pendingAckWakeOnly = false
	if t := c.capture; t != nil {
		t.delivered = time.Now()
		t.Timings["processing_ms"] = time.Since(sttStart).Milliseconds()
	}
	// Follow-up is NEVER armed until playback_ack confirms confirmed_completed.
	c.armedTurnID = ""
	c.armedConvID = ""
	c.armedLeaseID = ""
	c.armedGen = 0
	c.startLeaseExpiryWatchLocked(turnID, leaseID, gen, ttl)
	c.mu.Unlock()
	donePayload := map[string]any{
		"type":                  "turn_done",
		"turn_id":               turnID,
		"hub_conversation_id":   finalConvID,
		"generation":            gen,
		"continue_conversation": wantContinue && finalConvID != "",
		"response_text":         responseText.String(),
	}
	if wantContinue && finalConvID != "" {
		if followUpWaitMS > 0 {
			donePayload["follow_up_wait_ms"] = followUpWaitMS
		}
		if softFollowUp {
			donePayload["soft_follow_up"] = true
		}
	}
	if err := c.writeJSON(donePayload); err != nil {
		c.failPendingAckOnWriteError(turnID, leaseID)
	}
}

func (c *nodeConn) sendLocalCue(turnID, leaseID string, gen uint64, cue string) error {
	if !c.isCurrentTurn(turnID, gen) || !c.isLeaseValidForGeneration(leaseID, gen) {
		return errors.New("turn or lease invalidated during local_cue delivery")
	}
	return c.writeJSON(map[string]any{
		"type":       "local_cue",
		"turn_id":    turnID,
		"generation": gen,
		"cue":        cue,
	})
}

func (c *nodeConn) sendAudioWAV(
	ctx context.Context,
	turnID, leaseID string,
	gen uint64,
	kind, placeholderKey, text string,
	wav []byte,
) error {
	pcm, err := wavToPCM16(wav)
	if err != nil {
		return err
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
		c.takeCaptureLocked().finish(brain.PlaybackCancelled, "cancelled")
		c.speaker.reset()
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
		status := brain.PlaybackUnobserved
		if ackBrain {
			status = brain.PlaybackFailed
		}
		c.takeCaptureLocked().finish(status, code)
		c.speaker.reset()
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
		c.takeCaptureLocked().finish(brain.PlaybackFailed, "delivery_failed")
		c.speaker.reset()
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
