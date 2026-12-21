package nodelink

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
)

type wakeProbeOutcome struct {
	principal identity.VoicePrincipal
	summary   domain.SpeakerSummary
}

type identifiedTurn struct {
	speaker     domain.SpeakerContext
	wakeSpeaker domain.SpeakerSummary
}

// Kept only for the current wake lease. A wake-only cue does not consume the
// probe: the answer to that cue is the first spoken command.
type speakerCheck struct {
	probe  <-chan wakeProbeOutcome
	cancel context.CancelFunc
	prior  *identity.VoicePrincipal
	wake   domain.SpeakerSummary
	vadMS  int
}

func (w *speakerCheck) reset() {
	if w.cancel != nil {
		w.cancel()
	}
	*w = speakerCheck{}
}

func decodeWakeProbePCM(b64 string) ([]byte, error) {
	const maxBytes = 2 * 16000 * 2
	if b64 == "" || len(b64) > base64.StdEncoding.EncodedLen(maxBytes) || strings.ContainsAny(b64, "\r\n") {
		return nil, errors.New("invalid base64 wake probe length or format")
	}
	pcm, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil {
		return nil, err
	}
	if len(pcm) == 0 || len(pcm) > maxBytes || len(pcm)%2 != 0 || speech.IsWAV(pcm) {
		return nil, errors.New("expected raw 16 kHz mono PCM16")
	}
	return pcm, nil
}

func (c *nodeConn) handleWakeProbe(ctx context.Context, msg inboundMessage) {
	if !c.profile.VerifyWakeSpeaker {
		c.sendError("invalid_wake_probe", "unexpected wake probe")
		return
	}
	c.mu.Lock()
	allowed := c.awaitingAudio && !c.activeFollow && c.speaker.probe == nil && len(c.audioBuf) == 0 &&
		msg.TurnID == c.activeTurnID && msg.Generation == c.activeGen && msg.LeaseID == c.activeLeaseID
	c.mu.Unlock()
	if !allowed || !c.isLeaseValidForGeneration(msg.LeaseID, msg.Generation) {
		c.sendError("unexpected_wake_probe", "expected a single wake probe before command audio on the granted turn")
		return
	}
	pcm, err := decodeWakeProbePCM(msg.PCM16)
	if err != nil {
		c.sendError("invalid_wake_probe", "expected raw 16 kHz mono PCM16")
		return
	}
	c.startWakeProbeCheck(ctx, msg.TurnID, msg.Generation, pcm)
}

func (c *nodeConn) startWakeProbeCheck(ctx context.Context, turnID string, gen uint64, pcm []byte) {
	// Don't block the socket reader or couple recognition to collector uploads.
	c.mu.Lock()
	if !c.isCurrentTurnLocked(turnID, gen) {
		c.mu.Unlock()
		return
	}
	result := make(chan wakeProbeOutcome, 1)
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	c.speaker.probe, c.speaker.cancel = result, cancel
	c.mu.Unlock()
	go func() {
		defer cancel()
		s := c.server.deps.Identity.Resolve(probeCtx, identity.IdentityInput{Node: c.profile, AudioPCM16: pcm, TurnID: turnID})
		c.logSpeaker(probeCtx, turnID, "wake_probe", s, false)
		result <- wakeProbeOutcome{
			principal: identity.VoicePrincipal{Kind: s.Kind, MemberID: s.MemberID},
			summary: domain.SpeakerSummary{
				Kind:        s.Kind,
				MemberID:    s.MemberID,
				DisplayName: s.DisplayName,
				Role:        s.Role,
			},
		}
	}()
}

func (c *nodeConn) identify(ctx context.Context, turnID string, pcm []byte, check speakerCheck) <-chan identifiedTurn {
	result := make(chan identifiedTurn, 1)
	go func() {
		defer check.reset()
		wakeSpeaker := check.wake
		if check.prior == nil && c.profile.VerifyWakeSpeaker {
			prior := identity.VoicePrincipal{Kind: domain.IdentityUnenrolled}
			if check.probe != nil {
				select {
				case out := <-check.probe:
					prior = out.principal
					wakeSpeaker = out.summary
				case <-ctx.Done():
					return
				}
			}
			check.prior = &prior
		}
		s := c.server.deps.Identity.Resolve(ctx, identity.IdentityInput{
			Node: c.profile, TurnID: turnID, AudioPCM16: pcm, Prior: check.prior,
		})
		c.logSpeaker(ctx, turnID, "command", s, check.prior != nil)
		result <- identifiedTurn{speaker: s, wakeSpeaker: wakeSpeaker}
	}()
	return result
}

func (c *nodeConn) logSpeaker(ctx context.Context, turnID, stage string, s domain.SpeakerContext, hasPrior bool) {
	slog.InfoContext(ctx, "nodelink speaker resolved", "node_id", c.profile.NodeID, "turn_id", turnID,

		"stage", stage, "kind", s.Kind, "source", s.Source, "member_id", s.MemberID, "has_prior", hasPrior)
}
