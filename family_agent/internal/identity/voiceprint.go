package identity

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

const (
	defaultVoiceprintThreshold = 0.80
	defaultVoiceprintMargin    = 0.08
	minVoiceprintPCMBytes      = 6400 // 200 ms at 16 kHz mono PCM16.
	maxVoiceprintPCMBytes      = 2 * 16000 * 60
	maxEmbeddingDim            = 4096
	spectralModelVersion       = "spectral_mel48_v1"
	spectralBands              = 24
	spectralSampleRate         = 16000
	spectralFrameSamples       = 400 // 25 ms
	spectralHopSamples         = 160 // 10 ms
)

// VoiceprintEmbedder computes an L2-normalized speaker embedding from 16 kHz mono PCM16 audio.
type VoiceprintEmbedder interface {
	ModelVersion() string
	Embed(ctx context.Context, pcm16k []byte) ([]float32, error)
}

// VoiceprintRecord summarizes an enrolled speaker sample stored in SQLite.
type VoiceprintRecord struct {
	ID             int64     `json:"id"`
	MemberID       string    `json:"member_id"`
	ModelVersion   string    `json:"model_version"`
	Dim            int       `json:"dim"`
	SourceArtifact string    `json:"source_artifact,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// SpectralEmbedder is a zero-dependency pure-Go CPU speaker embedder computing
// a 48-dim L2-normalized log-mel-band mean + standard deviation spectral signature.
type SpectralEmbedder struct {
	bandCoeffs [spectralBands]float64
}

// NewSpectralEmbedder initializes Goertzel filterbank coefficients spaced on the mel scale (120 Hz .. 7200 Hz).
func NewSpectralEmbedder() *SpectralEmbedder {
	e := &SpectralEmbedder{}
	melMin := hzToMel(120)
	melMax := hzToMel(7200)
	for i := range spectralBands {
		mel := melMin + (melMax-melMin)*float64(i)/float64(spectralBands-1)
		hz := melToHz(mel)
		omega := 2.0 * math.Pi * hz / float64(spectralSampleRate)
		e.bandCoeffs[i] = 2.0 * math.Cos(omega)
	}
	return e
}

func (e *SpectralEmbedder) ModelVersion() string { return spectralModelVersion }

func (e *SpectralEmbedder) Embed(ctx context.Context, pcm16k []byte) ([]float32, error) {
	if err := validateVoiceprintPCM(pcm16k); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nSamples := len(pcm16k) / 2
	samples := make([]float64, nSamples)
	for i := range nSamples {
		s := int16(binary.LittleEndian.Uint16(pcm16k[2*i : 2*i+2]))
		samples[i] = float64(s) / 32768.0
	}

	var frameWindow [spectralFrameSamples]float64
	for i := range spectralFrameSamples {
		frameWindow[i] = 0.54 - 0.46*math.Cos(2.0*math.Pi*float64(i)/float64(spectralFrameSamples-1))
	}

	var activeFrames [][]float64
	for start := 0; start+spectralFrameSamples <= nSamples; start += spectralHopSamples {
		var energy float64
		for i := range spectralFrameSamples {
			v := samples[start+i]
			energy += v * v
		}
		rms := math.Sqrt(energy / float64(spectralFrameSamples))
		if rms < 0.005 {
			continue
		}
		vec := make([]float64, spectralBands)
		for b := range spectralBands {
			coeff := e.bandCoeffs[b]
			var s0, s1, s2 float64
			for i := range spectralFrameSamples {
				s0 = samples[start+i]*frameWindow[i] + coeff*s1 - s2
				s2 = s1
				s1 = s0
			}
			power := s1*s1 + s2*s2 - coeff*s1*s2
			if power < 1e-12 {
				power = 1e-12
			}
			vec[b] = math.Log(power)
		}
		activeFrames = append(activeFrames, vec)
	}
	if len(activeFrames) < 3 {
		return nil, errors.New("insufficient voiced speech frames for voiceprint")
	}

	// Cepstral-like per-frame mean removal makes the spectral profile gain-invariant.
	var mean, std [spectralBands]float64
	for _, f := range activeFrames {
		var avg float64
		for _, v := range f {
			avg += v
		}
		avg /= float64(spectralBands)
		for b := range spectralBands {
			f[b] -= avg
			mean[b] += f[b]
		}
	}
	invN := 1.0 / float64(len(activeFrames))
	for b := range spectralBands {
		mean[b] *= invN
	}
	for _, f := range activeFrames {
		for b := range spectralBands {
			d := f[b] - mean[b]
			std[b] += d * d
		}
	}
	for b := range spectralBands {
		std[b] = math.Sqrt(std[b] * invN)
	}

	out := make([]float32, spectralBands*2)
	for b := range spectralBands {
		out[b] = float32(mean[b])
		out[spectralBands+b] = float32(std[b])
	}
	return normalizeL2(out)
}

// SetVoiceprintEmbedder enables voiceprint speaker identification in Resolve and EnrollSample.
func (r *StoreResolver) SetVoiceprintEmbedder(embedder VoiceprintEmbedder, threshold, margin float64) {
	r.embedder = embedder
	if threshold > 0 && threshold <= 1 {
		r.vpThreshold = threshold
	} else {
		r.vpThreshold = defaultVoiceprintThreshold
	}
	if margin >= 0 && margin < 1 {
		r.vpMargin = margin
	} else {
		r.vpMargin = defaultVoiceprintMargin
	}
}

func (r *StoreResolver) resolveByVoiceprint(ctx context.Context, in IdentityInput) (domain.SpeakerContext, bool) {
	if r.embedder == nil || validateVoiceprintPCM(in.AudioPCM16) != nil || ctx.Err() != nil {
		return domain.SpeakerContext{}, false
	}
	model := r.embedder.ModelVersion()
	if model == "" {
		return domain.SpeakerContext{}, false
	}
	probe, err := r.embedder.Embed(ctx, in.AudioPCM16)
	if err != nil {
		slog.DebugContext(ctx, "voiceprint embedding skipped", "error", err)
		return domain.SpeakerContext{}, false
	}
	probeNorm, err := embeddingNorm(probe)
	if err != nil {
		slog.DebugContext(ctx, "invalid voiceprint probe", "error", err)
		return domain.SpeakerContext{}, false
	}
	rows, err := r.db.SQL().QueryContext(ctx, `
		SELECT m.member_id, m.display_name, m.role, m.speech_pace, m.vad_silence_ms, m.memory_profile,
		       CASE WHEN typeof(v.embedding) = 'blob' AND length(v.embedding) = ? THEN v.embedding END
		FROM member_voiceprints v
		JOIN members m ON m.member_id = v.member_id
		WHERE m.active = 1 AND v.model_version = ?`, len(probe)*4, model)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "voiceprint query failed", "error", err)
		}
		return domain.SpeakerContext{}, false
	}
	defer rows.Close()

	type memberScore struct {
		member MemberRecord
		score  float64
	}
	bestByMember := make(map[string]memberScore)
	for rows.Next() {
		var m MemberRecord
		var memProfile int
		var blob []byte
		if err := rows.Scan(&m.MemberID, &m.DisplayName, &m.Role, &m.SpeechPace, &m.VADSilenceMS, &memProfile, &blob); err != nil {
			slog.WarnContext(ctx, "voiceprint row unreadable", "error", err)
			return domain.SpeakerContext{}, false
		}
		m.NoMemoryProfile = memProfile == 0
		sim, valid := scoreVoiceprint(probe, probeNorm, blob)
		if !valid {
			// A damaged enrollment may be the runner-up. Do not grant authority from a partial roster.
			slog.WarnContext(ctx, "invalid enrolled voiceprint", "model_version", model)
			return domain.SpeakerContext{}, false
		}
		prev, ok := bestByMember[m.MemberID]
		if !ok || sim > prev.score {
			bestByMember[m.MemberID] = memberScore{member: m, score: sim}
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "voiceprint roster incomplete", "error", err)
		}
		return domain.SpeakerContext{}, false
	}
	if len(bestByMember) == 0 || ctx.Err() != nil {
		return domain.SpeakerContext{}, false
	}

	var best, second memberScore
	var hasBest, hasSecond bool
	for _, entry := range bestByMember {
		if !hasBest || entry.score > best.score {
			if hasBest {
				second = best
				hasSecond = true
			}
			best = entry
			hasBest = true
		} else if !hasSecond || entry.score > second.score {
			second = entry
			hasSecond = true
		}
	}
	threshold, margin := r.vpThreshold, r.vpMargin
	if best.score >= threshold && (!hasSecond || (best.score > second.score && best.score-second.score >= margin)) {
		ctxOut := r.identifiedContext(in, best.member)
		ctxOut.Source = "voiceprint"
		ctxOut.Confidence = best.score
		return ctxOut, true
	}
	if best.score >= threshold-margin {
		amb := r.BuildAmbiguousContext(in)
		amb.Confidence = best.score
		return amb, true
	}
	return r.unverifiedContext(in, domain.IdentityUnenrolled, "voiceprint"), true
}

// EnrollSampleWithSource computes and persists an L2-normalized voiceprint embedding for an active member.
func (r *StoreResolver) EnrollSampleWithSource(ctx context.Context, memberID string, pcm16k []byte, sourceArtifact string) (VoiceprintRecord, error) {
	emb := r.embedder
	if emb == nil {
		return VoiceprintRecord{}, errors.New("voiceprint enrollment requires a configured provider")
	}
	if err := validateVoiceprintPCM(pcm16k); err != nil {
		return VoiceprintRecord{}, err
	}
	model := emb.ModelVersion()
	if model == "" {
		return VoiceprintRecord{}, errors.New("voiceprint provider has no model version")
	}
	vec, err := emb.Embed(ctx, pcm16k)
	if err != nil {
		return VoiceprintRecord{}, fmt.Errorf("compute voiceprint embedding: %w", err)
	}
	norm, err := embeddingNorm(vec)
	if err != nil {
		return VoiceprintRecord{}, fmt.Errorf("invalid enrollment embedding: %w", err)
	}
	blob := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(blob[i*4:], math.Float32bits(float32(float64(v)/norm)))
	}
	now := time.Now().UTC()
	sourceArtifact = strings.TrimSpace(sourceArtifact)
	res, err := r.db.SQL().ExecContext(ctx, `
		INSERT INTO member_voiceprints (member_id, model_version, embedding, source_artifact, created_at)
		SELECT member_id, ?, ?, NULLIF(?, ''), ? FROM members WHERE member_id = ? AND active = 1
		AND NOT EXISTS (
			SELECT 1 FROM member_voiceprints
			WHERE model_version = ? AND (typeof(embedding) <> 'blob' OR length(embedding) <> ?)
		)`, model, blob, sourceArtifact, store.FormatTime(now), memberID, model, len(blob))
	if err != nil {
		return VoiceprintRecord{}, fmt.Errorf("enroll voiceprint for member %q: %w", memberID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return VoiceprintRecord{}, err
	}
	if affected == 0 {
		return VoiceprintRecord{}, fmt.Errorf("cannot enroll voiceprint: member %q must be active and all enrollments for model %q must have the same dimension", memberID, model)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return VoiceprintRecord{}, err
	}
	return VoiceprintRecord{
		ID:             id,
		MemberID:       memberID,
		ModelVersion:   model,
		Dim:            len(vec),
		SourceArtifact: sourceArtifact,
		CreatedAt:      now,
	}, nil
}

// ListVoiceprints returns enrolled voiceprint metadata across all members.
func (r *StoreResolver) ListVoiceprints(ctx context.Context) ([]VoiceprintRecord, error) {
	rows, err := r.db.SQL().QueryContext(ctx, `
		SELECT id, member_id, model_version, length(embedding), COALESCE(source_artifact, ''), created_at
		FROM member_voiceprints ORDER BY member_id, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list voiceprints: %w", err)
	}
	defer rows.Close()
	var out []VoiceprintRecord
	for rows.Next() {
		var rec VoiceprintRecord
		var byteLen int
		var createdAt string
		if err := rows.Scan(&rec.ID, &rec.MemberID, &rec.ModelVersion, &byteLen, &rec.SourceArtifact, &createdAt); err != nil {
			return nil, fmt.Errorf("scan voiceprint: %w", err)
		}
		rec.Dim = byteLen / 4
		rec.CreatedAt, _ = store.ParseTime(createdAt)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteVoiceprint removes an enrolled voiceprint by row ID.
func (r *StoreResolver) DeleteVoiceprint(ctx context.Context, id int64) (bool, error) {
	res, err := r.db.SQL().ExecContext(ctx, `DELETE FROM member_voiceprints WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("delete voiceprint %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func validateVoiceprintPCM(pcm []byte) error {
	if size := len(pcm); size < minVoiceprintPCMBytes || size > maxVoiceprintPCMBytes || size%2 != 0 {
		return fmt.Errorf("invalid 16 kHz PCM16 voiceprint clip length (%d bytes)", size)
	}
	return nil
}

func embeddingNorm(vec []float32) (float64, error) {
	if len(vec) < 2 || len(vec) > maxEmbeddingDim {
		return 0, fmt.Errorf("invalid voiceprint embedding dimension %d", len(vec))
	}
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, errors.New("voiceprint embedding must have finite nonzero energy")
	}
	return math.Sqrt(sum), nil
}

func normalizeL2(vec []float32) ([]float32, error) {
	norm, err := embeddingNorm(vec)
	if err != nil {
		return nil, err
	}
	for i, v := range vec {
		vec[i] = float32(float64(v) / norm)
	}
	return vec, nil
}

func scoreVoiceprint(probe []float32, probeNorm float64, blob []byte) (float64, bool) {
	if len(blob) != len(probe)*4 {
		return 0, false
	}
	var dot, sum float64
	for i, v := range probe {
		e := float64(math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:])))
		dot += float64(v) * e
		sum += e * e
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, false
	}
	return max(-1, min(1, dot/(probeNorm*math.Sqrt(sum)))), true
}

func hzToMel(hz float64) float64  { return 2595.0 * math.Log10(1.0+hz/700.0) }
func melToHz(mel float64) float64 { return 700.0 * (math.Pow(10.0, mel/2595.0) - 1.0) }
