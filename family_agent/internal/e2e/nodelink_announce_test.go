package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"os"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
	"gopkg.in/yaml.v3"
)

func TestNodeLinkAnnounceVolumeOfflineBusyAndPreempt(t *testing.T) {
	results := writeArtifact(t, "nodelink Announce streams audio with relative volume_pct, rejects offline/busy nodes, and yields to wake_claim", map[string]any{"node": sofa})
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		for i := range cfg.Nodes.AcousticGroups {
			cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 20
			cfg.Nodes.AcousticGroups[i].CooldownMS = 0
		}
	}})
	nl := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		Language: "en", NodeTokens: map[string]string{sofa: "tok"},
	})
	srv := httptest.NewServer(nl.Handler())
	defer srv.Close()

	// 1. Offline node returns ErrNodeOffline.
	if err := nl.Announce(h.ctx, sofa, "Offline check", 100); !errors.Is(err, nodelink.ErrNodeOffline) {
		t.Fatalf("expected ErrNodeOffline, got %v", err)
	}

	ws, _, err := dialDirectWS(t, srv.URL, sofa, "tok")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	// 2. Attenuated announcement (volume_pct=25) streams start, audio chunks, end, and resolves on ack.
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- nl.Announce(h.ctx, sofa, "Quiet reminder", 25)
	}()
	start := readWSMsgOfType(t, ws, "announce_start")
	annID, _ := start["announce_id"].(string)
	if annID == "" || start["volume_pct"] != float64(25) {
		t.Fatalf("unexpected announce_start: %+v", start)
	}
	audioChunks := 0
	for {
		var m map[string]any
		must(t, ws.ReadJSON(&m))
		switch m["type"] {
		case "announce_audio":
			if m["announce_id"] != annID || m["chunk_index"] != float64(audioChunks) || m["format"] != "wav" {
				t.Fatalf("unexpected announce_audio: %+v", m)
			}
			audioChunks++
		case "announce_end":
			if m["announce_id"] != annID {
				t.Fatalf("unexpected announce_end: %+v", m)
			}
			goto acked
		default:
			t.Fatalf("unexpected frame during announce: %+v", m)
		}
	}
acked:
	if audioChunks == 0 {
		t.Fatal("expected at least one announce_audio frame")
	}
	must(t, ws.WriteJSON(map[string]any{"type": "announce_ack", "announce_id": annID, "status": "confirmed_completed"}))
	if err := <-doneCh; err != nil {
		t.Fatalf("attenuated Announce failed: %v", err)
	}
	results["audio_chunks"] = audioChunks

	// 2b. Node replying announce_ack(status="busy") returns ErrNodeBusy.
	busyCh := make(chan error, 1)
	go func() { busyCh <- nl.Announce(h.ctx, sofa, "Busy ack check", 50) }()
	busyStart := readWSMsgOfType(t, ws, "announce_start")
	must(t, ws.WriteJSON(map[string]any{"type": "announce_ack", "announce_id": busyStart["announce_id"], "status": "busy"}))
	if err := <-busyCh; !errors.Is(err, nodelink.ErrNodeBusy) {
		t.Fatalf("expected ErrNodeBusy on busy ack, got %v", err)
	}
	// 3. Busy node (during active turn) returns ErrNodeBusy.
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "confidence": "confident"}))
	g := readWSMsgOfType(t, ws, "wake_grant")
	if err := nl.Announce(h.ctx, sofa, "Interrupt?", 100); !errors.Is(err, nodelink.ErrNodeBusy) {
		t.Fatalf("expected ErrNodeBusy during active turn, got %v", err)
	}
	must(t, ws.WriteJSON(map[string]any{"type": "turn_cancel", "turn_id": g["turn_id"]}))
	eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(h.ctx, 100*time.Millisecond)
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- nl.Announce(ctx, sofa, "Preempt me", 80) }()
		ws.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		var m map[string]any
		if rerr := ws.ReadJSON(&m); rerr != nil {
			<-errCh
			return false
		}
		ws.SetReadDeadline(time.Time{})
		if m["type"] != "announce_start" {
			<-errCh
			return false
		}
		// 4. Wake claim cancels an in-flight announcement immediately.
		must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 2, "confidence": "confident"}))
		_ = readWSMsgOfType(t, ws, "wake_grant")
		err := <-errCh
		results["preempt_err"] = err.Error()
		return err != nil
	}, "wake_claim to preempt active announcement")
	must(t, ws.WriteJSON(map[string]any{"type": "turn_cancel"}))
}

type writeHookListener struct {
	net.Listener
	mu      sync.Mutex
	onWrite func([]byte)
}

func (l *writeHookListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &writeHookConn{Conn: c, listener: l}, nil
}

type writeHookConn struct {
	net.Conn
	listener *writeHookListener
}

func (c *writeHookConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.listener.mu.Lock()
	fn := c.listener.onWrite
	c.listener.mu.Unlock()
	if fn != nil && n > 0 {
		fn(p[:n])
	}
	return n, err
}

func TestNodeLinkAnnounceCancelSendsEndFrame(t *testing.T) {
	results := writeArtifact(t, "ctx cancellation mid-announce or during ACK wait emits announce_end(cancelled=true) and ignores late ACKs", map[string]any{"node": sofa})
	h := newTestHub(t)
	// 1.5 s of 16 kHz mono PCM16 (48,000 bytes -> 6 chunks at 8,000 bytes/chunk).
	longWAV := speech.WrapPCM16AsWAV(synthHarmonicPCM16(16000, 1500, []float64{440}), 16000)
	h.voice.SetBehavior(speech.FakeBehavior{SynthesizeWAV: longWAV})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	hookLn := &writeHookListener{Listener: rawLn}
	nl := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		Language: "en", NodeTokens: map[string]string{sofa: "tok"},
	})
	srv := httptest.NewUnstartedServer(nl.Handler())
	srv.Listener = hookLn
	srv.Start()
	defer srv.Close()

	ws, _, err := dialDirectWS(t, srv.URL, sofa, "tok")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	// 1. Cancel ctx deterministically right after the first announce_audio frame is written.
	ctx1, cancel1 := context.WithCancel(h.ctx)
	var once1 sync.Once
	hookLn.mu.Lock()
	hookLn.onWrite = func(p []byte) {
		if bytes.Contains(p, []byte(`"announce_audio"`)) {
			once1.Do(cancel1)
		}
	}
	hookLn.mu.Unlock()

	errCh := make(chan error, 1)
	go func() { errCh <- nl.Announce(ctx1, sofa, "Long reminder", 40) }()

	start := readWSMsgOfType(t, ws, "announce_start")
	annID, _ := start["announce_id"].(string)
	chunks := 0
	var endFrame map[string]any
	for endFrame == nil {
		var m map[string]any
		must(t, ws.ReadJSON(&m))
		switch m["type"] {
		case "announce_audio":
			chunks++
		case "announce_end":
			endFrame = m
		default:
			t.Fatalf("unexpected frame during cancelled announce: %+v", m)
		}
	}
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if chunks == 0 || chunks >= 6 || endFrame["announce_id"] != annID || endFrame["cancelled"] != true {
		t.Fatalf("unexpected mid-stream cancel sequence: chunks=%d end=%+v", chunks, endFrame)
	}
	results["mid_stream_chunks"] = chunks
	hookLn.mu.Lock()
	hookLn.onWrite = nil
	hookLn.mu.Unlock()

	// 2. A stale announce_ack arriving after return must not emit an untargeted error frame.
	must(t, ws.WriteJSON(map[string]any{"type": "announce_ack", "announce_id": annID, "status": "failed"}))
	// Synchronize on readPump via hello_ack so any error would arrive ahead of it.
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	var barrier map[string]any
	must(t, ws.ReadJSON(&barrier))
	if barrier["type"] != "hello_ack" {
		t.Fatalf("expected hello_ack after stale announce_ack (no error), got %+v", barrier)
	}

	// 3. Cancel ctx while waiting for announce_ack after normal announce_end also emits cancelled announce_end.
	h.voice.SetBehavior(speech.FakeBehavior{SynthesizeWAV: speech.WrapPCM16AsWAV(make([]byte, 320), 16000)})
	ctx2, cancel2 := context.WithCancel(h.ctx)
	go func() { errCh <- nl.Announce(ctx2, sofa, "Ack wait cancel", 80) }()
	start2 := readWSMsgOfType(t, ws, "announce_start")
	annID2, _ := start2["announce_id"].(string)
	// Confirm the next frame is announce_audio (no spurious error from step 2's stale ACK).
	var next map[string]any
	must(t, ws.ReadJSON(&next))
	if next["type"] != "announce_audio" {
		t.Fatalf("expected announce_audio, got %+v", next)
	}
	normEnd := readWSMsgOfType(t, ws, "announce_end")
	if normEnd["cancelled"] != nil {
		t.Fatalf("expected normal announce_end first, got %+v", normEnd)
	}
	cancel2()
	cancelEnd := readWSMsgOfType(t, ws, "announce_end")
	if cancelEnd["announce_id"] != annID2 || cancelEnd["cancelled"] != true {
		t.Fatalf("expected cancelled announce_end on ACK-wait cancel, got %+v", cancelEnd)
	}
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during ACK wait, got %v", err)
	}
	results["ack_wait_cancelled"] = true
}

func TestPolicyOwnedEntityExposureAndSQLiteV2Migration(t *testing.T) {
	results := writeArtifact(t, "ha-policy.yaml owns fail-closed entity exposure and SQLite v2 drops nodes.assist_entity_id", map[string]any{})
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		cfg.HAPolicy.ExposedDomains = []string{"light"}
		cfg.HAPolicy.ExposedEntities = []string{"sensor.living_temp"}
		cfg.HAPolicy.DeniedEntities = []string{"light.secret_closet"}
		cfg.HAPolicy.DomainRules["switch"] = config.DomainRuleConfig{
			AllowedServices: []string{"turn_on"},
			AllowedEntities: []string{"switch.living_purifier"},
		}
	}})
	for _, e := range []homebus.EntityState{
		{EntityID: "light.living_main", AreaID: "living_room", State: "on"},
		{EntityID: "light.secret_closet", AreaID: "living_room", State: "off"},
		{EntityID: "sensor.living_temp", AreaID: "living_room", State: "22"},
		{EntityID: "sensor.hidden_battery", AreaID: "living_room", State: "80"},
		{EntityID: "switch.living_purifier", AreaID: "living_room", State: "off"},
		{EntityID: "switch.hidden_relay", AreaID: "living_room", State: "on"},
	} {
		h.home.SetEntity(e)
	}
	h.home.SetSnapshot(&homebus.HomeSnapshot{
		CapturedAt: time.Now(),
		Controllable: []homebus.EntitySnapshot{
			{EntityID: "light.living_main", AreaID: "living_room", Domain: "light", State: "on"},
			{EntityID: "light.secret_closet", AreaID: "living_room", Domain: "light", State: "off"},
			{EntityID: "switch.living_purifier", AreaID: "living_room", Domain: "switch", State: "off"},
			{EntityID: "switch.hidden_relay", AreaID: "living_room", Domain: "switch", State: "on"},
		},
		Sensors: []homebus.SensorSnapshot{
			{EntityID: "sensor.living_temp", AreaID: "living_room", State: "22"},
			{EntityID: "sensor.hidden_battery", AreaID: "living_room", State: "80"},
		},
	})
	snap := h.registry.HomeSnapshot(h.ctx, time.Second)
	if snap == nil {
		t.Fatal("expected non-nil HomeSnapshot")
	}
	var seen []string
	for _, e := range snap.Controllable {
		seen = append(seen, e.EntityID)
	}
	for _, s := range snap.Sensors {
		seen = append(seen, s.EntityID)
	}
	slices.Sort(seen)
	results["snapshot_entities"] = seen
	for _, want := range []string{"light.living_main", "sensor.living_temp", "switch.living_purifier"} {
		if !slices.Contains(seen, want) {
			t.Fatalf("expected %s in filtered snapshot, got %v", want, seen)
		}
	}
	for _, hidden := range []string{"light.secret_closet", "sensor.hidden_battery", "switch.hidden_relay"} {
		if slices.Contains(seen, hidden) {
			t.Fatalf("unexpected hidden entity %s in filtered snapshot: %v", hidden, seen)
		}
	}
	profile, speaker := h.actor(t, sofa, adult, "")
	for _, deniedID := range []string{"light.secret_closet", "sensor.hidden_battery", "switch.hidden_relay"} {
		res := h.registry.Execute(h.ctx, profile, speaker, tools.ToolCall{
			CallID: "get-" + deniedID, Name: "ha_get_state", Arguments: json.RawMessage(`{"entity_id":"` + deniedID + `"}`),
		})
		if !res.Denied || res.RuleID != "deny.entity_not_exposed" {
			t.Fatalf("expected deny.entity_not_exposed for %s, got %+v", deniedID, res)
		}
	}
	// Calling a service on denied_entities is rejected even though light is in exposed_domains.
	res, calls, _ := h.executeAudited(t, sofa, adult, tools.ToolCall{
		CallID: "act-secret", Name: "ha_call_service", Arguments: json.RawMessage(`{"domain":"light","service":"turn_on","entity_ids":["light.secret_closet"]}`),
	})
	if !res.Denied || res.RuleID != "deny.entity_not_exposed" || len(calls) != 0 {
		t.Fatalf("expected deny.entity_not_exposed for denied entity actuation, got res=%+v calls=%+v", res, calls)
	}
	// Reject exposed_domains / exposed_entities pointing at a denied domain on config load.
	examplesDir := filepath.Join("..", "..", "examples")
	for _, mutate := range []func(*config.HAPolicyConfig){
		func(p *config.HAPolicyConfig) { p.ExposedDomains = append(p.ExposedDomains, "lock") },
		func(p *config.HAPolicyConfig) { p.ExposedEntities = append(p.ExposedEntities, "lock.front_door") },
	} {
		cfg := h.cfg.HAPolicy
		cfg.ExposedDomains = slices.Clone(cfg.ExposedDomains)
		cfg.ExposedEntities = slices.Clone(cfg.ExposedEntities)
		mutate(&cfg)
		raw, err := yaml.Marshal(cfg)
		must(t, err)
		polPath := filepath.Join(t.TempDir(), "ha-policy.yaml")
		must(t, os.WriteFile(polPath, raw, 0o600))
		if _, err := config.LoadFromFiles(
			filepath.Join(examplesDir, "hub.example.yaml"),
			filepath.Join(examplesDir, "nodes.example.yaml"),
			filepath.Join(examplesDir, "members.example.yaml"),
			polPath,
		); err == nil {
			t.Fatalf("expected validation error for denied domain exposure: %+v", cfg)
		}
	}

	// SQLite v1 -> v2 migration drops legacy nodes.assist_entity_id while keeping existing rows.
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := store.Open(dbPath)
	must(t, err)
	_, err = db.SQL().ExecContext(h.ctx, `DROP TABLE nodes;
		CREATE TABLE nodes (
			node_id TEXT PRIMARY KEY, room_id TEXT NOT NULL, display_name TEXT NOT NULL,
			assist_entity_id TEXT NOT NULL DEFAULT '',
			acoustic_group TEXT NOT NULL, room_privacy TEXT NOT NULL,
			can_announce INTEGER NOT NULL DEFAULT 1, quiet_hours_json TEXT,
			is_online INTEGER NOT NULL DEFAULT 0, last_seen_at TEXT, updated_at TEXT NOT NULL
		);
		INSERT INTO nodes (node_id, room_id, display_name, assist_entity_id, acoustic_group, room_privacy, updated_at)
		VALUES ('node_legacy', 'living_room', 'Legacy', 'assist_satellite.legacy', 'living', 'shared', '2026-01-01T00:00:00Z');
		PRAGMA user_version = 1;`)
	must(t, err)
	must(t, db.Close())

	reopened, err := store.Open(dbPath)
	must(t, err)
	defer reopened.Close()
	var ver int
	must(t, reopened.SQL().QueryRowContext(h.ctx, `PRAGMA user_version`).Scan(&ver))
	if ver != 3 {
		t.Fatalf("expected PRAGMA user_version=3, got %d", ver)
	}
	if _, err := reopened.SQL().ExecContext(h.ctx, `SELECT assist_entity_id FROM nodes LIMIT 1`); err == nil {
		t.Fatal("expected nodes.assist_entity_id to be dropped by v2 migration")
	}
	if _, err := reopened.SQL().ExecContext(h.ctx, `SELECT memory_profile FROM members LIMIT 1`); err != nil {
		t.Fatalf("expected members.memory_profile to be present after v3 migration: %v", err)
	}
	var legacyID string
	must(t, reopened.SQL().QueryRowContext(h.ctx, `SELECT node_id FROM nodes WHERE node_id = 'node_legacy'`).Scan(&legacyID))
	results["migrated_user_version"] = ver
}
