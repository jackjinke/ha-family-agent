package direct_ws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
)

type WakeVerifier interface {
	VerifyWake(ctx context.Context, node domain.NodeProfile, confidence string, probePCM []byte) (accepted bool, reason string)
}

type WakeTranscriber interface {
	Transcribe(ctx context.Context, pcm16k []byte, expectedVersion string) (string, error)
}

type PatternWakeVerifier struct {
	transcriber      WakeTranscriber
	bus              homebus.Bus
	patterns         []*regexp.Regexp
	modelVersion     string
	timeout          time.Duration
	requireWhenMedia bool
}

func NewPatternWakeVerifier(transcriber WakeTranscriber, bus homebus.Bus, cfg config.WakeVerifyConfig) (*PatternWakeVerifier, error) {
	if transcriber == nil {
		return nil, errors.New("wake verifier requires a transcriber")
	}
	patterns := make([]*regexp.Regexp, 0, len(cfg.AcceptedPatterns))
	for i, pattern := range cfg.AcceptedPatterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("wake_verify.accepted_patterns[%d]: %w", i, err)
		}
		patterns = append(patterns, re)
	}
	timeout := 800 * time.Millisecond
	if cfg.TimeoutMS > 0 {
		timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
	}
	return &PatternWakeVerifier{
		transcriber:      transcriber,
		bus:              bus,
		patterns:         patterns,
		modelVersion:     cfg.ModelVersion,
		timeout:          timeout,
		requireWhenMedia: cfg.RequireWhenMediaPlaying,
	}, nil
}

func (v *PatternWakeVerifier) NeedsProbe(ctx context.Context, node domain.NodeProfile, confidence string) bool {
	return confidence == "candidate" || (v.requireWhenMedia && v.isMediaActive(ctx, node))
}

func (v *PatternWakeVerifier) VerifyWake(ctx context.Context, node domain.NodeProfile, confidence string, probePCM []byte) (accepted bool, reason string) {
	if !v.NeedsProbe(ctx, node, confidence) {
		return true, ""
	}
	start := time.Now()
	var text string
	defer func() {
		slog.InfoContext(ctx, "direct_ws wake verification", "node_id", node.NodeID,
			"confidence", confidence, "accepted", accepted, "reason", reason,
			"probe_bytes", len(probePCM), "elapsed_ms", time.Since(start).Milliseconds(), "transcript_len", len(text))
	}()
	isCandidate := confidence == "candidate"
	if len(probePCM) == 0 {
		if isCandidate {
			return false, "missing_probe"
		}
		return true, "stage2_fail_open"
	}

	tctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	text, err := v.transcriber.Transcribe(tctx, probePCM, v.modelVersion)
	if err != nil {
		if isCandidate {
			return false, "stage2_error"
		}
		return true, "stage2_fail_open"
	}
	var normalized strings.Builder
	normalized.Grow(len(text))
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			normalized.WriteRune(unicode.ToLower(r))
		}
	}
	for _, pattern := range v.patterns {
		if pattern.MatchString(normalized.String()) {
			return true, "stage2_accepted"
		}
	}
	return false, "stage2_rejected"
}

func (v *PatternWakeVerifier) isMediaActive(ctx context.Context, node domain.NodeProfile) bool {
	if v.bus == nil || len(node.AmbientMediaEntities) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	for _, sw := range node.AmbientMediaInactiveSwitches {
		st, ok, err := v.bus.GetState(ctx, sw)
		if err == nil && ok && strings.EqualFold(st.State, "on") {
			return false
		}
	}
	for _, id := range node.AmbientMediaEntities {
		st, ok, err := v.bus.GetState(ctx, id)
		if err != nil || !ok {
			continue
		}
		switch strings.ToLower(st.State) {
		case "playing", "buffering", "on":
		default:
			continue
		}
		if st.Attributes["is_volume_muted"] == true {
			continue
		}
		switch level := st.Attributes["volume_level"].(type) {
		case float64:
			if level == 0 {
				continue
			}
		case int:
			if level == 0 {
				continue
			}
		}
		return true
	}
	return false
}
