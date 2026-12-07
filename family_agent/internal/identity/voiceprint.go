package identity

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

const (
	defaultVoiceprintThreshold = 0.80
	defaultVoiceprintMargin    = 0.08
	minVoiceprintPCMBytes      = 6400 // 200 ms at 16 kHz mono PCM16.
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

func (e *SpectralEmbedder) ModelVersion() string { return "spectral_mel48_v1" }

func (e *SpectralEmbedder) Embed(_ context.Context, pcm16k []byte) ([]float32, error) {
	if len(pcm16k) < minVoiceprintPCMBytes {
		return nil, fmt.Errorf("audio clip too short for voiceprint (%d bytes < %d)", len(pcm16k), minVoiceprintPCMBytes)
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

// CommandONNXEmbedder delegates CPU ONNX embedding extraction to a configured helper executable
// (stdin JSON {"pcm16_b64":"...","sample_rate":16000} -> stdout JSON {"embedding":[...]}).
type CommandONNXEmbedder struct {
	modelVersion string
	command      string
	args         []string
}

func NewCommandONNXEmbedder(modelVersion, command string, args ...string) *CommandONNXEmbedder {
	if strings.TrimSpace(modelVersion) == "" {
		modelVersion = "onnx_speaker_v1"
	}
	return &CommandONNXEmbedder{modelVersion: modelVersion, command: command, args: args}
}

func (e *CommandONNXEmbedder) ModelVersion() string { return e.modelVersion }

func (e *CommandONNXEmbedder) Embed(ctx context.Context, pcm16k []byte) ([]float32, error) {
	if len(pcm16k) < minVoiceprintPCMBytes {
		return nil, fmt.Errorf("audio clip too short for ONNX voiceprint (%d bytes)", len(pcm16k))
	}
	payload, err := json.Marshal(map[string]any{
		"pcm16_b64":   base64.StdEncoding.EncodeToString(pcm16k),
		"sample_rate": spectralSampleRate,
	})
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, e.command, e.args...)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("onnx voiceprint helper failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var resp struct {
		Embedding []float32 `json:"embedding"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("decode onnx voiceprint output: %w", err)
	}
	if len(resp.Embedding) == 0 {
		return nil, errors.New("onnx voiceprint helper returned empty embedding")
	}
	return normalizeL2(resp.Embedding)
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
	if r.embedder == nil || len(in.AudioPCM16) < minVoiceprintPCMBytes {
		return domain.SpeakerContext{}, false
	}
	probe, err := r.embedder.Embed(ctx, in.AudioPCM16)
	if err != nil {
		slog.DebugContext(ctx, "voiceprint embedding skipped", "error", err)
		return domain.SpeakerContext{}, false
	}
	rows, err := r.db.SQL().QueryContext(ctx, `
		SELECT m.member_id, m.display_name, m.role, m.speech_pace, m.vad_silence_ms, v.embedding
		FROM member_voiceprints v
		JOIN members m ON m.member_id = v.member_id
		WHERE m.active = 1 AND v.model_version = ?`, r.embedder.ModelVersion())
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
		var blob []byte
		if err := rows.Scan(&m.MemberID, &m.DisplayName, &m.Role, &m.SpeechPace, &m.VADSilenceMS, &blob); err != nil {
			continue
		}
		enrolled, err := decodeEmbedding(blob)
		if err != nil || len(enrolled) != len(probe) {
			continue
		}
		sim := cosineSimilarity(probe, enrolled)
		prev, ok := bestByMember[m.MemberID]
		if !ok || sim > prev.score {
			bestByMember[m.MemberID] = memberScore{member: m, score: sim}
		}
	}
	if len(bestByMember) == 0 {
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
	threshold := r.vpThreshold
	if threshold <= 0 {
		threshold = defaultVoiceprintThreshold
	}
	margin := r.vpMargin
	if margin <= 0 {
		margin = defaultVoiceprintMargin
	}

	if best.score >= threshold && (!hasSecond || best.score-second.score >= margin) {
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
	if len(pcm16k) == 0 {
		return VoiceprintRecord{}, errors.New("enrollment sample must not be empty")
	}
	emb := r.embedder
	if emb == nil {
		emb = NewSpectralEmbedder()
	}
	vec, err := emb.Embed(ctx, pcm16k)
	if err != nil {
		return VoiceprintRecord{}, fmt.Errorf("compute voiceprint embedding: %w", err)
	}
	blob := encodeEmbedding(vec)
	now := time.Now().UTC()
	res, err := r.db.SQL().ExecContext(ctx, `
		INSERT INTO member_voiceprints (member_id, model_version, embedding, source_artifact, created_at)
		SELECT member_id, ?, ?, NULLIF(?, ''), ? FROM members WHERE member_id = ? AND active = 1`,
		emb.ModelVersion(), blob, strings.TrimSpace(sourceArtifact), store.FormatTime(now), memberID)
	if err != nil {
		return VoiceprintRecord{}, fmt.Errorf("enroll voiceprint for member %q: %w", memberID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return VoiceprintRecord{}, err
	}
	if affected == 0 {
		return VoiceprintRecord{}, fmt.Errorf("cannot enroll voiceprint: no active member %q", memberID)
	}
	id, _ := res.LastInsertId()
	return VoiceprintRecord{
		ID:             id,
		MemberID:       memberID,
		ModelVersion:   emb.ModelVersion(),
		Dim:            len(vec),
		SourceArtifact: strings.TrimSpace(sourceArtifact),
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

func encodeEmbedding(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:i*4+4], math.Float32bits(v))
	}
	return buf
}

func decodeEmbedding(buf []byte) ([]float32, error) {
	if len(buf) == 0 || len(buf)%4 != 0 {
		return nil, errors.New("corrupt embedding byte length")
	}
	vec := make([]float32, len(buf)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4 : i*4+4]))
	}
	return vec, nil
}

func normalizeL2(vec []float32) ([]float32, error) {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	norm := math.Sqrt(sum)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, errors.New("zero-energy voiceprint embedding")
	}
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = float32(float64(v) / norm)
	}
	return out, nil
}

func cosineSimilarity(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		na += fa * fa
		nb += fb * fb
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func hzToMel(hz float64) float64  { return 2595.0 * math.Log10(1.0+hz/700.0) }
func melToHz(mel float64) float64 { return 700.0 * (math.Pow(10.0, mel/2595.0) - 1.0) }
