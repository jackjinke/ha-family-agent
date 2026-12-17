package nodelink

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
)

var (
	// ErrNodeOffline indicates the target node has no active nodelink session.
	ErrNodeOffline = errors.New("node is not connected")
	// ErrNodeBusy indicates the target node is handling an active turn or announcement.
	ErrNodeBusy = errors.New("node is busy with an active turn or announcement")
)

type announceResult struct {
	status string
	err    error
}

// Announce synthesizes message and streams it to the connected nodeID over nodelink,
// applying relative volumePct attenuation (1..100) without acquiring a wake lease.
func (s *Server) Announce(ctx context.Context, nodeID, message string, volumePct int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(message) == "" {
		return errors.New("announcement message must not be empty")
	}
	if volumePct <= 0 || volumePct > 100 {
		return fmt.Errorf("announcement volume_pct must be between 1 and 100, got %d", volumePct)
	}
	if s.deps.Speech == nil {
		return errors.New("speech provider is not configured")
	}

	s.mu.Lock()
	conn := s.conns[nodeID]
	s.mu.Unlock()
	if conn == nil {
		return ErrNodeOffline
	}

	conn.mu.Lock()
	if conn.closed {
		conn.mu.Unlock()
		return ErrNodeOffline
	}
	if !conn.isIdleLocked() {
		conn.mu.Unlock()
		return ErrNodeBusy
	}
	pace := conn.profile.DefaultSpeechPace
	hasCue := conn.localCues["announce"]
	conn.mu.Unlock()

	wav, err := s.deps.Speech.Synthesize(ctx, message, pace)
	if err != nil {
		return fmt.Errorf("synthesize announcement: %w", err)
	}
	pcm, err := wavToPCM16(wav)
	if err != nil {
		return fmt.Errorf("decode announcement audio: %w", err)
	}
	if len(pcm) == 0 {
		return errors.New("announcement audio is empty")
	}

	announceID := domain.NewID("ann")
	ackCh := make(chan announceResult, 1)
	conn.mu.Lock()
	if conn.closed {
		conn.mu.Unlock()
		return ErrNodeOffline
	}
	if !conn.isIdleLocked() {
		conn.mu.Unlock()
		return ErrNodeBusy
	}
	conn.activeAnnounceID = announceID
	conn.announceAckCh = ackCh
	conn.mu.Unlock()

	defer func() {
		conn.mu.Lock()
		if conn.activeAnnounceID == announceID {
			conn.activeAnnounceID = ""
			conn.announceAckCh = nil
		}
		conn.mu.Unlock()
	}()

	startFrame := map[string]any{
		"type":        "announce_start",
		"announce_id": announceID,
		"volume_pct":  volumePct,
		"text":        message,
	}
	if hasCue {
		startFrame["cue"] = "announce"
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := conn.writeJSON(startFrame); err != nil {
		return fmt.Errorf("send announce_start: %w", err)
	}
	// Registered after the activeAnnounceID-clearing defer (LIFO) so cancellation
	// or timeout notifies the node before clearing ownership, without retrying on
	// an already-broken socket.
	settled := false
	writeFailed := false
	defer func() {
		if settled || writeFailed || !conn.isCurrentAnnounce(announceID) {
			return
		}
		_ = conn.writeJSON(map[string]any{
			"type":        "announce_end",
			"announce_id": announceID,
			"cancelled":   true,
		})
	}()

	chunkLimit := maxAudioChunkPCMBytes &^ 1
	for off, idx := 0, 0; off < len(pcm); off, idx = off+chunkLimit, idx+1 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !conn.isCurrentAnnounce(announceID) {
			break
		}
		end := min(len(pcm), off+chunkLimit)
		chunkWAV := speech.WrapPCM16AsWAV(pcm[off:end], 16000)
		if err := conn.writeJSON(map[string]any{
			"type":        "announce_audio",
			"announce_id": announceID,
			"format":      "wav",
			"sample_rate": 16000,
			"chunk_index": idx,
			"final_chunk": end == len(pcm),
			"audio_b64":   base64.StdEncoding.EncodeToString(chunkWAV),
		}); err != nil {
			writeFailed = true
			return fmt.Errorf("send announce_audio: %w", err)
		}
	}

	if conn.isCurrentAnnounce(announceID) {
		if err := conn.writeJSON(map[string]any{
			"type":        "announce_end",
			"announce_id": announceID,
		}); err != nil {
			writeFailed = true
			return fmt.Errorf("send announce_end: %w", err)
		}
	}

	audioDuration := time.Duration(len(pcm)) * time.Second / (16000 * 2)
	timer := time.NewTimer(max(15*time.Second, audioDuration+10*time.Second))
	defer timer.Stop()

	select {
	case res := <-ackCh:
		settled = true
		switch res.status {
		case "confirmed_completed":
			return nil
		case "busy":
			return ErrNodeBusy
		default:
			if res.err != nil {
				return res.err
			}
			return fmt.Errorf("announcement %s", cmp.Or(res.status, "failed"))
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("timed out waiting for announce_ack")
	}
}

func wavToPCM16(wav []byte) ([]byte, error) {
	if speech.IsWAV(wav) {
		return speech.StripWAVHeader(wav)
	}
	return wav, nil
}

func (c *nodeConn) isIdleLocked() bool {
	return !c.closed &&
		c.claimCancel == nil &&
		c.activeTurnID == "" &&
		c.pendingAckTurnID == "" &&
		c.armedTurnID == "" &&
		!c.awaitingAudio &&
		c.activeAnnounceID == ""
}

func (c *nodeConn) isCurrentAnnounce(announceID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.activeAnnounceID == announceID
}

func (c *nodeConn) resolveAnnounceLocked(status string, err error) {
	if c.announceAckCh != nil {
		select {
		case c.announceAckCh <- announceResult{status: status, err: err}:
		default:
		}
		c.announceAckCh = nil
	}
	c.activeAnnounceID = ""
}

func (c *nodeConn) handleAnnounceAck(msg inboundMessage) {
	if msg.AnnounceID == "" {
		c.sendError("missing_ack_fields", "announce_ack requires announce_id")
		return
	}
	c.mu.Lock()
	matched := c.activeAnnounceID == msg.AnnounceID
	if matched {
		c.resolveAnnounceLocked(msg.Status, nil)
	}
	c.mu.Unlock()
	// Ignore stale ACKs (e.g. a node watchdog firing after the hub already
	// cancelled or timed out) so an untargeted error frame cannot abort a newer turn.
	_ = matched
}
