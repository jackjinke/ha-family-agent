package direct_ws

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

// Collector serves one live HACS subscriber. A reconnect is a new consent
// interval: neither queued audio nor turns already underway can cross it.
type Collector struct {
	stop   <-chan struct{}
	db     *store.DB
	nodes  map[string]bool
	active atomic.Pointer[subscription]
}

type subscription struct {
	queue chan *interaction
}

func NewCollector(ctx context.Context, db *store.DB, nodes []config.NodeConfig) *Collector {
	c := &Collector{stop: ctx.Done(), db: db, nodes: make(map[string]bool)}
	for _, n := range nodes {
		if n.CollectDirectTurns {
			c.nodes[n.NodeID] = true
		}
	}
	return c
}

type toolDecision struct {
	Kind     string `json:"kind"`
	ToolName string `json:"tool_name"`
	CallID   string `json:"call_id"`
	Allowed  bool   `json:"allowed"`
	Error    string `json:"error,omitempty"`
}

type interaction struct {
	owner          *Collector
	sub            *subscription
	pcm            []byte
	delivered      time.Time
	SchemaVersion  int                    `json:"schema_version"`
	Transport      string                 `json:"transport"`
	NodeID         string                 `json:"node_id"`
	RoomID         string                 `json:"room_id"`
	RunID          string                 `json:"run_id"`
	TurnID         string                 `json:"hub_turn_id"`
	ParentTurnID   string                 `json:"parent_turn_id,omitempty"`
	ConversationID string                 `json:"hub_conversation_id"`
	FollowUp       bool                   `json:"is_follow_up"`
	WakeOnly       bool                   `json:"wake_only"`
	Started        time.Time              `json:"started_utc"`
	Ended          time.Time              `json:"ended_utc"`
	PCMBytes       int                    `json:"pcm_bytes"`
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
}

func (c *Collector) begin(node domain.NodeProfile, id, parent string) *interaction {
	if c == nil || !c.nodes[node.NodeID] {
		return nil
	}
	sub := c.active.Load()
	if sub == nil {
		return nil
	}
	return &interaction{
		owner: c, sub: sub, SchemaVersion: 1, Transport: "direct_ws",
		NodeID: node.NodeID, RoomID: node.RoomID, RunID: id, TurnID: id,
		ParentTurnID: parent, FollowUp: parent != "", Started: time.Now().UTC(),
		Timings: make(map[string]int64), Tools: []toolDecision{},
	}
}

func (c *nodeConn) takeCaptureLocked() *interaction {
	t := c.capture
	c.capture = nil
	return t
}

func (t *interaction) finish(playback brain.PlaybackStatus, code string) {
	if t == nil || t.owner.active.Load() != t.sub {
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
	t.Ended = time.Now().UTC()
	t.Timings["total_ms"] = max(0, t.Ended.Sub(t.Started).Milliseconds())
	if !t.delivered.IsZero() {
		t.Timings["ack_wait_ms"] = time.Since(t.delivered).Milliseconds()
	}
	// Never wait for SQLite, a socket, or the NAS on the audio/ACK path.
	select {
	case t.sub.queue <- t:
	default:
		slog.Warn("direct collector queue full; turn dropped", "turn_id", t.TurnID)
	}
}

// The subscriber reads the authoritative decisions, not just tool_started
// notifications. Arguments, tool outputs and provider errors may contain secrets.
func (c *Collector) metadata(ctx context.Context, t *interaction) []byte {
	if !t.WakeOnly && t.Transcript != "" {
		rows, err := c.db.ListToolAuditsByTurn(ctx, t.TurnID)
		if err != nil {
			t.ToolsError = "audit_unavailable"
			slog.Warn("direct collector tool audit unavailable", "turn_id", t.TurnID)
		}
		for _, r := range rows {
			tool := toolDecision{Kind: "call", ToolName: r.ToolName, CallID: r.CallID, Allowed: r.Allowed}
			if r.ErrorText != "" {
				tool.Error = "tool_error"
			}
			t.Tools = append(t.Tools, tool)
		}
	}
	data, err := json.Marshal(t)
	if err != nil || len(data) > 256<<10 {
		slog.Warn("direct collector metadata invalid or oversized; turn dropped", "turn_id", t.TurnID)
		return nil
	}
	return data
}

// ServeHTTP is mounted only on the bearer-authenticated HA bridge, never on
// the satellite listener. Zero-length frames keep idle connections observable.
func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	sub := &subscription{queue: make(chan *interaction, 4)}
	if !c.active.CompareAndSwap(nil, sub) {
		http.Error(w, "collector already connected", http.StatusConflict)
		return
	}
	defer func() {
		c.active.Store(nil)
		// In-flight grants may still reference this subscription.
		// Release queued PCM now rather than retaining it until their ACKs.
		for len(sub.queue) != 0 {
			<-sub.queue
		}
	}()
	rc := http.NewResponseController(w)
	// The bridge's ordinary request read timeout must not end a live subscription.
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		http.Error(w, "stream unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	if err := rc.Flush(); err != nil {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		var metadata, pcm []byte
		select {
		case <-c.stop:
			return
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
		case t := <-sub.queue:
			metadata = c.metadata(r.Context(), t)
			if metadata == nil {
				continue
			}
			pcm = t.pcm
		}
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], uint32(len(metadata)))
		if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		for _, part := range [][]byte{header[:], metadata, pcm} {
			if len(part) != 0 {
				if _, err := w.Write(part); err != nil {
					return
				}
			}
		}
		if rc.Flush() != nil || rc.SetWriteDeadline(time.Time{}) != nil {
			return
		}
	}
}
