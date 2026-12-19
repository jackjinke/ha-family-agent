package nodelink

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

const (
	maxCollectorAudioBytes = 2 << 20
	wavHeaderBytes         = 44
	collectorSampleRate    = 16000
	collectorChannels      = 1
	collectorSampleWidth   = 2
	collectorQueueSize     = 8
	wakeUploadReadTimeout  = 15 * time.Second
)

var (
	deviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	pcmSubformat    = []byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x10, 0x00, 0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}
)

// CollectorStats summarizes in-memory collector diagnostics (no audio, text, paths, or secrets).
type CollectorStats struct {
	Enabled           bool   `json:"enabled"`
	WakeUploads       int64  `json:"wake_uploads"`
	NearMissUploads   int64  `json:"near_miss_uploads"`
	Interactions      int64  `json:"interactions"`
	CommandRecordings int64  `json:"command_recordings"`
	LastStorageError  string `json:"last_storage_error,omitempty"`
}

// Collector persists opt-in nodelink command turns and mTLS wake/near-miss uploads
// directly to a configured filesystem directory (e.g. an HAOS /share/<mount> SMB path).
type Collector struct {
	dir   string
	db    *store.DB
	nodes map[string]bool
	queue chan *interaction
	done  chan struct{}
	clock func() time.Time

	wakeUploads       atomic.Int64
	nearMissUploads   atomic.Int64
	interactions      atomic.Int64
	commandRecordings atomic.Int64
	errMu             sync.Mutex
	lastStorageError  time.Time
}

// NewCollector starts a background turn writer when dir is non-empty.
// When dir is empty, the collector is disabled and rejects uploads with 404.
func NewCollector(ctx context.Context, db *store.DB, dir string, nodes []config.NodeConfig) *Collector {
	cleanDir := strings.TrimSpace(dir)
	c := &Collector{
		dir:   cleanDir,
		db:    db,
		nodes: make(map[string]bool, len(nodes)),
		clock: time.Now,
	}
	if cleanDir == "" {
		return c
	}
	for _, n := range nodes {
		if n.CollectTurns && deviceIDPattern.MatchString(n.NodeID) {
			c.nodes[n.NodeID] = true
		}
	}
	c.queue = make(chan *interaction, collectorQueueSize)
	c.done = make(chan struct{})
	go c.run(ctx)
	return c
}

func (c *Collector) Enabled() bool {
	return c != nil && c.dir != ""
}

// Wait blocks until the background turn writer exits after its context is cancelled.
func (c *Collector) Wait() {
	if c == nil || c.done == nil {
		return
	}
	<-c.done
}

func (c *Collector) Stats() CollectorStats {
	if !c.Enabled() {
		return CollectorStats{Enabled: false}
	}
	s := CollectorStats{
		Enabled:           true,
		WakeUploads:       c.wakeUploads.Load(),
		NearMissUploads:   c.nearMissUploads.Load(),
		Interactions:      c.interactions.Load(),
		CommandRecordings: c.commandRecordings.Load(),
	}
	c.errMu.Lock()
	if !c.lastStorageError.IsZero() {
		s.LastStorageError = c.lastStorageError.UTC().Format(time.RFC3339Nano)
	}
	c.errMu.Unlock()
	return s
}

func (c *Collector) recordStorageError(op string, err error) {
	slog.Warn("collector storage error", "op", op, "error", err)
	c.errMu.Lock()
	c.lastStorageError = c.clock().UTC()
	c.errMu.Unlock()
}

type toolDecision struct {
	Kind     string `json:"kind"`
	ToolName string `json:"tool_name"`
	CallID   string `json:"call_id"`
	Allowed  bool   `json:"allowed"`
	Error    string `json:"error,omitempty"`
}

type commandAudioMeta struct {
	WAVFile       string `json:"wav_file"`
	SampleRate    int    `json:"sample_rate"`
	Channels      int    `json:"channels"`
	BitsPerSample int    `json:"bits_per_sample"`
	NumFrames     int    `json:"num_frames"`
	DurationMS    int64  `json:"duration_ms"`
	WAVBytes      int    `json:"wav_bytes"`
	WAVSHA256     string `json:"wav_sha256"`
}

type interaction struct {
	owner          *Collector
	pcm            []byte
	PCMBytes       int `json:"-"`
	delivered      time.Time
	SchemaVersion  int                    `json:"schema_version"`
	Transport      string                 `json:"transport"`
	NodeID         string                 `json:"node_id"`
	Board          string                 `json:"board,omitempty"`
	RoomID         string                 `json:"room_id"`
	RunID          string                 `json:"run_id"`
	TurnID         string                 `json:"hub_turn_id"`
	ParentTurnID   string                 `json:"parent_turn_id,omitempty"`
	ConversationID string                 `json:"hub_conversation_id"`
	FollowUp       bool                   `json:"is_follow_up"`
	WakeOnly       bool                   `json:"wake_only"`
	Started        time.Time              `json:"started_utc"`
	Ended          time.Time              `json:"ended_utc"`
	Skipped        string                 `json:"command_capture_skipped,omitempty"`
	Transcript     string                 `json:"stt_text"`
	Speaker        domain.IdentityKind    `json:"speaker_kind"`
	Reply          string                 `json:"reply"`
	Tools          []toolDecision         `json:"tools"`
	ToolsError     string                 `json:"tools_error,omitempty"`
	Timings        map[string]int64       `json:"timings_ms"`
	Status         string                 `json:"status"`
	Generation     brain.GenerationStatus `json:"generation_status,omitempty"`
	Playback       brain.PlaybackStatus   `json:"playback_status"`
	Error          string                 `json:"error,omitempty"`
	CommandAudio   *commandAudioMeta      `json:"command_audio"`
}

func (c *Collector) begin(node domain.NodeProfile, id, parent, board string) *interaction {
	if !c.Enabled() || !c.nodes[node.NodeID] || !deviceIDPattern.MatchString(id) {
		return nil
	}
	if !deviceIDPattern.MatchString(board) {
		board = ""
	}
	return &interaction{
		owner: c, SchemaVersion: 1, Transport: "nodelink",
		NodeID: node.NodeID, Board: board, RoomID: node.RoomID, RunID: id, TurnID: id,
		ParentTurnID: parent, FollowUp: parent != "", Started: c.clock().UTC(),
		Timings: make(map[string]int64), Tools: []toolDecision{},
	}
}

func (c *nodeConn) takeCaptureLocked() *interaction {
	t := c.capture
	c.capture = nil
	return t
}

func (t *interaction) finish(playback brain.PlaybackStatus, code string) {
	if t == nil || !t.owner.Enabled() {
		return
	}
	t.Playback, t.Error = playback, code
	switch playback {
	case brain.PlaybackConfirmedCompleted:
		t.Status = "succeeded"
	case brain.PlaybackCancelled:
		t.Status = "cancelled"
	default:
		t.Status = "failed"
	}
	t.Ended = t.owner.clock().UTC()
	t.Timings["total_ms"] = max(0, t.Ended.Sub(t.Started).Milliseconds())
	if !t.delivered.IsZero() {
		t.Timings["ack_wait_ms"] = max(0, t.owner.clock().Sub(t.delivered).Milliseconds())
	}
	// Never wait for SQLite or the NAS on the audio/ACK path.
	select {
	case t.owner.queue <- t:
	default:
		slog.Warn("collector queue full; turn dropped", "turn_id", t.TurnID)
	}
}

func (c *Collector) run(ctx context.Context) {
	defer close(c.done)
	for {
		select {
		case <-ctx.Done():
			drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			for {
				select {
				case t := <-c.queue:
					c.persistTurn(drainCtx, t)
				default:
					return
				}
			}
		case t := <-c.queue:
			c.persistTurn(ctx, t)
		}
	}
}

func (c *Collector) persistTurn(ctx context.Context, t *interaction) {
	if !t.WakeOnly && t.Transcript != "" {
		rows, err := c.db.ListToolAuditsByTurn(ctx, t.TurnID)
		if err != nil {
			t.ToolsError = "audit_unavailable"
			slog.Warn("collector tool audit unavailable", "turn_id", t.TurnID)
		}
		// Record authoritative decisions only; arguments, outputs, and provider errors may hold secrets.
		for _, r := range rows {
			tool := toolDecision{Kind: "call", ToolName: r.ToolName, CallID: r.CallID, Allowed: r.Allowed}
			if r.ErrorText != "" {
				tool.Error = "tool_error"
			}
			t.Tools = append(t.Tools, tool)
		}
	}

	prefix := artifactPrefix(t.NodeID, t.Started, t.TurnID, false)
	if len(t.pcm) > 0 && len(t.pcm)%(collectorChannels*collectorSampleWidth) == 0 && len(t.pcm) <= maxCollectorAudioBytes-wavHeaderBytes {
		wavData := speech.WrapPCM16AsWAV(t.pcm, collectorSampleRate)
		wavRel := prefix + "_command.wav"
		if err := c.writeFile(wavRel, wavData); err != nil {
			c.recordStorageError("write_command_wav", err)
			return
		}
		frames := len(t.pcm) / (collectorChannels * collectorSampleWidth)
		sum := sha256.Sum256(wavData)
		t.CommandAudio = &commandAudioMeta{
			WAVFile:       path.Base(wavRel),
			SampleRate:    collectorSampleRate,
			Channels:      collectorChannels,
			BitsPerSample: collectorSampleWidth * 8,
			NumFrames:     frames,
			DurationMS:    int64(math.Round(float64(frames) * 1000 / collectorSampleRate)),
			WAVBytes:      len(wavData),
			WAVSHA256:     hex.EncodeToString(sum[:]),
		}
	}

	meta, err := json.Marshal(t)
	if err != nil || len(meta) > 256<<10 {
		slog.Warn("collector metadata invalid or oversized; turn dropped", "turn_id", t.TurnID)
		return
	}
	meta = append(meta, '\n')
	if err := c.writeFile(prefix+"_interaction.json", meta); err != nil {
		c.recordStorageError("write_interaction_json", err)
		return
	}
	c.interactions.Add(1)
	if t.CommandAudio != nil {
		c.commandRecordings.Add(1)
	}
}

// HandleWakeUpload validates and saves a pre-wake or near-miss WAV uploaded by
// an already-authenticated nodelink node (mTLS CN or per-node Bearer token).
func (c *Collector) HandleWakeUpload(w http.ResponseWriter, r *http.Request, nodeID string) {
	if !c.Enabled() {
		writeCollectorJSON(w, http.StatusNotFound, map[string]any{"error": "collector_disabled"})
		return
	}
	if !deviceIDPattern.MatchString(nodeID) {
		writeCollectorJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_device_id"})
		return
	}
	if devHeaders := r.Header.Values("X-Device-Id"); len(devHeaders) > 0 {
		if len(devHeaders) != 1 || devHeaders[0] != nodeID {
			writeCollectorJSON(w, http.StatusForbidden, map[string]any{"error": "device_id_mismatch"})
			return
		}
	}
	trigger := "wake"
	if trigHeaders := r.Header.Values("X-Trigger-Kind"); len(trigHeaders) > 0 {
		if len(trigHeaders) != 1 {
			writeCollectorJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_trigger_kind"})
			return
		}
		trigger = strings.ToLower(strings.TrimSpace(trigHeaders[0]))
	}
	if trigger != "wake" && trigger != "near_miss" {
		writeCollectorJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_trigger_kind"})
		return
	}
	if enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
		writeCollectorJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "unsupported_content_encoding"})
		return
	}
	if r.ContentLength > maxCollectorAudioBytes {
		writeCollectorJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "payload_too_large", "max_bytes": maxCollectorAudioBytes})
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(wakeUploadReadTimeout))
	audio, err := io.ReadAll(io.LimitReader(r.Body, maxCollectorAudioBytes+1))
	if err != nil {
		if os.IsTimeout(err) {
			writeCollectorJSON(w, http.StatusRequestTimeout, map[string]any{"error": "upload_timeout"})
			return
		}
		writeCollectorJSON(w, http.StatusBadRequest, map[string]any{"error": "read_failed"})
		return
	}
	if len(audio) > maxCollectorAudioBytes {
		writeCollectorJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "payload_too_large", "max_bytes": maxCollectorAudioBytes})
		return
	}
	frames, err := validateWakeWAV(audio)
	if err != nil {
		writeCollectorJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_wav", "detail": err.Error()})
		return
	}

	now := c.clock().UTC()
	var randBytes [16]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		writeCollectorJSON(w, http.StatusInternalServerError, map[string]any{"error": "clip_id_failed"})
		return
	}
	clipID := hex.EncodeToString(randBytes[:])
	nearMiss := trigger == "near_miss"
	prefix := artifactPrefix(nodeID, now, clipID, nearMiss)
	wavRel := prefix + "_prewake.wav"
	jsonRel := prefix + "_prewake.json"
	sum := sha256.Sum256(audio)
	shaHex := hex.EncodeToString(sum[:])
	durationMS := int64(math.Round(float64(frames) * 1000 / collectorSampleRate))

	meta := extractUploadMetadata(r.Header)
	meta["schema_version"] = 1
	meta["node_id"] = nodeID
	meta["trigger_kind"] = trigger
	meta["clip_id"] = clipID
	meta["received_utc"] = now.Format(time.RFC3339Nano)
	meta["sample_rate"] = collectorSampleRate
	meta["channels"] = collectorChannels
	meta["bits_per_sample"] = collectorSampleWidth * 8
	meta["num_frames"] = frames
	meta["duration_ms"] = durationMS
	meta["wav_bytes"] = len(audio)
	meta["wav_sha256"] = shaHex
	meta["wav_file"] = path.Base(wavRel)

	metaBytes, err := json.Marshal(meta)
	if err != nil {
		writeCollectorJSON(w, http.StatusInternalServerError, map[string]any{"error": "metadata_encode_failed"})
		return
	}
	metaBytes = append(metaBytes, '\n')

	if err := c.writeFile(wavRel, audio); err != nil {
		c.recordStorageError("write_prewake_wav", err)
		writeCollectorJSON(w, http.StatusBadGateway, map[string]any{"error": "storage_failed"})
		return
	}
	if err := c.writeFile(jsonRel, metaBytes); err != nil {
		c.recordStorageError("write_prewake_json", err)
		writeCollectorJSON(w, http.StatusBadGateway, map[string]any{"error": "storage_failed"})
		return
	}
	if nearMiss {
		c.nearMissUploads.Add(1)
	} else {
		c.wakeUploads.Add(1)
	}
	writeCollectorJSON(w, http.StatusCreated, map[string]any{
		"status":       "ok",
		"trigger_kind": trigger,
		"clip_id":      clipID,
		"wav_path":     wavRel,
		"json_path":    jsonRel,
		"duration_ms":  durationMS,
		"bytes":        len(audio),
		"wav_sha256":   shaHex,
	})
}

func (c *Collector) writeFile(relPath string, data []byte) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return err
	}
	defer root.Close()

	dir := path.Dir(relPath)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		_ = root.Remove(relPath)
		return werr
	}
	if cerr != nil {
		_ = root.Remove(relPath)
		return cerr
	}
	return nil
}

func artifactPrefix(nodeID string, ts time.Time, id string, nearMiss bool) string {
	utc := ts.UTC()
	stem := utc.Format("20060102T150405.000000Z") + "_" + id
	if nearMiss {
		return path.Join(nodeID, utc.Format("2006-01-02"), "nearmiss", stem)
	}
	return path.Join(nodeID, utc.Format("2006-01-02"), stem)
}

func validateWakeWAV(body []byte) (int, error) {
	if len(body) < wavHeaderBytes || string(body[:4]) != "RIFF" || string(body[8:12]) != "WAVE" {
		return 0, errors.New("expected a RIFF/WAVE file")
	}
	riffSize := int(binary.LittleEndian.Uint32(body[4:8]))
	if riffSize+8 != len(body) {
		return 0, errors.New("RIFF length does not match the upload")
	}
	offset := 12
	formatSeen := false
	frames := 0
	const wantByteRate = collectorSampleRate * collectorChannels * collectorSampleWidth
	const wantFrameSize = collectorChannels * collectorSampleWidth
	for offset+8 <= len(body) {
		kind := string(body[offset : offset+4])
		size := int(binary.LittleEndian.Uint32(body[offset+4 : offset+8]))
		start := offset + 8
		offset = start + size + (size & 1)
		if size < 0 || offset > len(body) {
			return 0, errors.New("incomplete WAV chunk")
		}
		switch kind {
		case "fmt ":
			if formatSeen || size < 16 {
				return 0, errors.New("malformed WAV format chunk")
			}
			codec := binary.LittleEndian.Uint16(body[start : start+2])
			channels := int(binary.LittleEndian.Uint16(body[start+2 : start+4]))
			rate := int(binary.LittleEndian.Uint32(body[start+4 : start+8]))
			byteRate := int(binary.LittleEndian.Uint32(body[start+8 : start+12]))
			frameSize := int(binary.LittleEndian.Uint16(body[start+12 : start+14]))
			bits := int(binary.LittleEndian.Uint16(body[start+14 : start+16]))
			isPCM := codec == 1 || (codec == 0xFFFE && size >= 40 &&
				binary.LittleEndian.Uint16(body[start+16:start+18]) == 22 &&
				binary.LittleEndian.Uint16(body[start+18:start+20]) == 16 &&
				bytes.Equal(body[start+24:start+40], pcmSubformat))
			if !isPCM || channels != collectorChannels || rate != collectorSampleRate || byteRate != wantByteRate || frameSize != wantFrameSize || bits != 16 {
				return 0, errors.New("expected 16 kHz mono PCM16 WAV")
			}
			formatSeen = true
		case "data":
			if !formatSeen || frames != 0 || size == 0 || size%wantFrameSize != 0 {
				return 0, errors.New("invalid PCM data chunk")
			}
			frames = size / wantFrameSize
		}
	}
	if offset != len(body) || frames == 0 {
		return 0, errors.New("WAV is missing complete PCM data")
	}
	return frames, nil
}

func extractUploadMetadata(h http.Header) map[string]any {
	out := make(map[string]any)
	intFields := []struct{ field, header string }{
		{"cutoff_u8", "X-Cutoff-U8"},
		{"pre_roll_ms", "X-Pre-Roll-Ms"},
		{"tail_ms", "X-Tail-Ms"},
		{"reported_duration_ms", "X-Duration-Ms"},
		{"trigger_seq", "X-Trigger-Seq"},
		{"uptime_ms", "X-Uptime-Ms"},
	}
	for _, f := range intFields {
		raw := h.Get(f.header)
		if raw == "" || len(raw) > 32 {
			continue
		}
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			out[f.field] = v
		}
	}
	if raw := h.Get("X-Mic-Gain-Db"); raw != "" && len(raw) <= 32 {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			out["mic_gain_db"] = v
		}
	}
	if raw := h.Get("X-Wake-Word"); raw != "" {
		if dec, err := url.PathUnescape(raw); err == nil {
			raw = dec
		}
		out["wake_word"] = truncateRunes(raw, 128)
	}
	if raw := strings.TrimSpace(h.Get("X-Board-Model")); deviceIDPattern.MatchString(raw) {
		out["board"] = raw
	}
	if raw := h.Get("X-Firmware-Version"); raw != "" {
		out["firmware_version"] = truncateRunes(raw, 128)
	}
	if raw := h.Get("X-Boot-Session"); raw != "" {
		out["boot_session"] = truncateRunes(raw, 32)
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func writeCollectorJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
