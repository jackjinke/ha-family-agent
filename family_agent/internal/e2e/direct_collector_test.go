package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/hubapi"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
	"gopkg.in/yaml.v3"
)

func TestDirectCollectorTurnBoundariesAndWakeUploads(t *testing.T) {
	results := writeArtifact(t, "Go-native collector writes opted-in turns and authenticated /upload/wake clips directly to disk", map[string]any{"node": sofa, "excluded": study})
	dir := filepath.Join(t.TempDir(), "collector")
	var collector *nodelink.Collector
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
		},
		bridge: func(deps *hubapi.Deps) {
			collector = nodelink.NewCollector(t.Context(), deps.DB, dir, []config.NodeConfig{{NodeID: sofa, CollectTurns: true}, {NodeID: study}})
			deps.CollectorStats = func() any { return collector.Stats() }
			deps.IsTrustedIngressPeer = func(string) bool { return true }
		},
		rounds: []llm.ScriptedRound{
			toolRound(callItem("call-lamp", "ha_get_state", `{"entity_id":"light.living_main"}`)),
			textRound("灯关着，需要继续吗？"), textRound("好的。"),
		},
	})
	bridge := h.httpServer(t)
	lan := httptest.NewServer(nodelink.NewServer(nodelink.Deps{
		Collector: collector, Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		NodeTokens: map[string]string{sofa: "living", study: "study"},
	}).Handler())
	defer lan.Close()

	// Legacy hubapi framed stream is removed; stats require Bearer or trusted Ingress.
	readBody(t, request(t, bridge, http.MethodGet, "/api/v1/collector/direct", nil, true, false), http.StatusNotFound)
	readBody(t, request(t, bridge, http.MethodGet, "/api/v1/collector/stats", nil, false, false), http.StatusUnauthorized)
	readBody(t, request(t, bridge, http.MethodGet, "/api/v1/collector/stats", nil, false, true), http.StatusOK)

	ws, _, err := dialDirectWS(t, lan.URL, sofa, "living")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa, "board": "home-assistant-voice-pe"}))
	_ = readWSMsgOfType(t, ws, "hello_ack")
	other, _, err := dialDirectWS(t, lan.URL, study, "study")
	must(t, err)
	defer other.Close()

	claim := func(conn *websocket.Conn) map[string]any {
		t.Helper()
		must(t, conn.WriteJSON(map[string]any{"type": "wake_claim", "snr_db": 24}))
		return readWSMsgOfType(t, conn, "wake_grant")
	}
	pcm := synthHarmonicPCM16(16000, 350, []float64{310})
	failedSTT := func(conn *websocket.Conn, grant map[string]any) {
		t.Helper()
		must(t, conn.WriteMessage(websocket.BinaryMessage, pcm))
		must(t, conn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": grant["turn_id"]}))
		if msg := readWSMsgOfType(t, conn, "error"); msg["code"] != "stt_failed" {
			t.Fatalf("unexpected error: %v", msg)
		}
	}

	// Non-opted-in node and cancelled turns are excluded.
	h.voice.SetBehavior(speech.FakeBehavior{TranscribeError: errors.New("sensitive upstream detail")})
	failedSTT(other, claim(other))
	aborted := claim(ws)
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
	must(t, ws.WriteJSON(map[string]any{"type": "turn_cancel", "turn_id": aborted["turn_id"]}))

	findTurnFile := func(turnID string) string {
		var found string
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, "_"+turnID+"_interaction.json") {
				found = p
			}
			return nil
		})
		return found
	}
	waitTurn := func(turn any, wantPCM []byte) map[string]any {
		t.Helper()
		tid := turn.(string)
		var jsonPath string
		eventually(t, func() bool {
			jsonPath = findTurnFile(tid)
			return jsonPath != ""
		}, "interaction json for "+tid)
		raw, err := os.ReadFile(jsonPath)
		must(t, err)
		if bytes.Contains(raw, []byte("sensitive upstream")) || bytes.Contains(raw, []byte("light.living_main")) {
			t.Fatalf("leaked details in %s: %s", jsonPath, raw)
		}
		var meta map[string]any
		must(t, json.Unmarshal(raw, &meta))
		if meta["run_id"] != tid || meta["hub_turn_id"] != tid || meta["node_id"] != sofa || meta["board"] != "home-assistant-voice-pe" || meta["transport"] != "nodelink" {
			t.Fatalf("wrong interaction header: %s", raw)
		}
		if _, hasPCMBytes := meta["pcm_bytes"]; hasPCMBytes {
			t.Fatalf("unexpected pcm_bytes field: %s", raw)
		}
		wavPath := strings.TrimSuffix(jsonPath, "_interaction.json") + "_command.wav"
		if len(wantPCM) == 0 {
			if meta["command_audio"] != nil {
				t.Fatalf("expected nil command_audio, got %v", meta["command_audio"])
			}
			if _, err := os.Stat(wavPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected wav file %s", wavPath)
			}
		} else {
			wavBytes, err := os.ReadFile(wavPath)
			must(t, err)
			wantWAV := speech.WrapPCM16AsWAV(wantPCM, 16000)
			if !bytes.Equal(wavBytes, wantWAV) {
				t.Fatalf("command WAV mismatch for %s", tid)
			}
			sum := sha256.Sum256(wantWAV)
			ca := meta["command_audio"].(map[string]any)
			if ca["wav_file"] != filepath.Base(wavPath) || ca["wav_sha256"] != hex.EncodeToString(sum[:]) || ca["wav_bytes"] != float64(len(wantWAV)) {
				t.Fatalf("unexpected command_audio metadata: %v", ca)
			}
		}
		results[tid] = meta
		return meta
	}

	// Wake-only prompt + failed ASR follow-up correlation.
	wake := claim(ws)
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "wake_only": true, "turn_id": wake["turn_id"]}))
	_, prompt := readAudioFramesUntilTurnDone(t, ws)
	must(t, ws.WriteJSON(map[string]any{"type": "playback_ack", "turn_id": wake["turn_id"], "generation": wake["generation"], "lease_id": wake["lease_id"], "status": "confirmed_completed"}))
	must(t, ws.WriteJSON(map[string]any{"type": "follow_up_start", "hub_conversation_id": prompt["hub_conversation_id"]}))
	bad := readWSMsgOfType(t, ws, "follow_up_ack")
	failedSTT(ws, bad)
	if m := waitTurn(wake["turn_id"], nil); m["wake_only"] != true || m["command_capture_skipped"] != "wake_only" {
		t.Fatalf("incorrect wake-only trace: %v", m)
	}
	if m := waitTurn(bad["turn_id"], pcm); m["status"] != "failed" || m["error"] != "stt_failed" || m["parent_turn_id"] != wake["turn_id"] {
		t.Fatalf("lost failed ASR evidence: %v", m)
	}

	// Normal tool turn + cancelled follow-up.
	first := claim(ws)
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "灯开了吗？"})
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm[:320]))
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm[320:]))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": first["turn_id"]}))
	_, done := readAudioFramesUntilTurnDone(t, ws)
	ack := func(id any, status string) {
		must(t, ws.WriteJSON(map[string]any{"type": "playback_ack", "turn_id": id, "lease_id": first["lease_id"], "generation": first["generation"], "status": status}))
	}
	ack(first["turn_id"], "confirmed_completed")
	must(t, ws.WriteJSON(map[string]any{"type": "follow_up_start", "hub_conversation_id": done["hub_conversation_id"]}))
	second := readWSMsgOfType(t, ws, "follow_up_ack")
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "不用了。"})
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm[320:]))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": second["turn_id"]}))
	_, _ = readAudioFramesUntilTurnDone(t, ws)
	ack(second["turn_id"], "cancelled")

	m := waitTurn(first["turn_id"], pcm)
	tools := m["tools"].([]any)
	if m["stt_text"] != "灯开了吗？" || m["reply"] != "灯关着，需要继续吗？" || len(tools) != 1 || tools[0].(map[string]any)["tool_name"] != "ha_get_state" {
		t.Fatalf("incomplete first turn: %v", m)
	}
	m = waitTurn(second["turn_id"], pcm[320:])
	if m["parent_turn_id"] != first["turn_id"] || m["is_follow_up"] != true || m["status"] != "cancelled" {
		t.Fatalf("incorrect follow-up: %v", m)
	}

	// Oversized turn (>2 MiB) still transcribes and records size_limit without WAV.
	large := claim(ws)
	h.voice.SetBehavior(speech.FakeBehavior{TranscribeError: errors.New("sensitive upstream detail")})
	chunk := make([]byte, 128<<10)
	for range 16 {
		must(t, ws.WriteMessage(websocket.BinaryMessage, chunk))
	}
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": large["turn_id"]}))
	if msg := readWSMsgOfType(t, ws, "error"); msg["code"] != "stt_failed" {
		t.Fatalf("collection limit interfered with ASR: %v", msg)
	}
	if m := waitTurn(large["turn_id"], nil); m["command_capture_skipped"] != "size_limit" {
		t.Fatalf("oversized recording not marked: %v", m)
	}
	// Verify non-opted-in node created no directory.
	if _, err := os.Stat(filepath.Join(dir, study)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("non-opted-in node directory unexpectedly exists: %v", err)
	}

	// POST /upload/wake auth, spoofing, validation, wake & near_miss persistence.
	postWake := func(token string, body []byte, headers map[string]string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, lan.URL+"/upload/wake", bytes.NewReader(body))
		must(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		return resp
	}
	validWAV := speech.WrapPCM16AsWAV(pcm, 16000)
	readBody(t, postWake("", validWAV, nil), http.StatusUnauthorized)
	readBody(t, postWake("living", validWAV, map[string]string{"X-Device-Id": study}), http.StatusForbidden)
	readBody(t, postWake("living", []byte("not-a-wav"), map[string]string{"X-Device-Id": sofa}), http.StatusBadRequest)
	readBody(t, postWake("living", validWAV, map[string]string{"X-Trigger-Kind": "bogus"}), http.StatusBadRequest)
	readBody(t, postWake("living", validWAV, map[string]string{"Content-Encoding": "gzip"}), http.StatusUnsupportedMediaType)
	readBody(t, postWake("living", make([]byte, (2<<20)+1), nil), http.StatusRequestEntityTooLarge)

	wakeRespRaw := readBody(t, postWake("living", validWAV, map[string]string{
		"X-Device-Id":        sofa,
		"X-Board-Model":      "home-assistant-voice-pe",
		"X-Trigger-Kind":     "wake",
		"X-Wake-Word":        "%E4%BD%A0%E5%A5%BD",
		"X-Firmware-Version": "1.2.1",
		"X-Mic-Gain-Db":      "12.5",
		"X-Cutoff-U8":        "180",
		"X-Trigger-Seq":      "7",
		"X-Boot-Session":     "deadbeef",
	}), http.StatusCreated)
	var wakeResp map[string]any
	must(t, json.Unmarshal(wakeRespRaw, &wakeResp))
	wavRel := wakeResp["wav_path"].(string)
	jsonRel := wakeResp["json_path"].(string)
	if !strings.HasPrefix(wavRel, sofa+"/") || !strings.HasSuffix(wavRel, "_prewake.wav") || strings.Contains(wavRel, "/nearmiss/") {
		t.Fatalf("unexpected wake wav_path: %s", wavRel)
	}
	savedWAV, err := os.ReadFile(filepath.Join(dir, wavRel))
	must(t, err)
	if !bytes.Equal(savedWAV, validWAV) {
		t.Fatal("saved wake WAV mismatch")
	}
	var savedMeta map[string]any
	metaRaw, err := os.ReadFile(filepath.Join(dir, jsonRel))
	must(t, err)
	must(t, json.Unmarshal(metaRaw, &savedMeta))
	if savedMeta["board"] != "home-assistant-voice-pe" || savedMeta["wake_word"] != "你好" || savedMeta["mic_gain_db"] != 12.5 || savedMeta["cutoff_u8"] != float64(180) || savedMeta["trigger_kind"] != "wake" {
		t.Fatalf("unexpected wake metadata: %v", savedMeta)
	}

	nmRaw := readBody(t, postWake("study", validWAV, map[string]string{
		"X-Trigger-Kind": "near_miss",
		"X-Board-Model":  "../invalid/board",
	}), http.StatusCreated)
	var nmResp map[string]any
	must(t, json.Unmarshal(nmRaw, &nmResp))
	if !strings.HasPrefix(nmResp["wav_path"].(string), study+"/") || !strings.Contains(nmResp["wav_path"].(string), "/nearmiss/") {
		t.Fatalf("unexpected near_miss wav_path: %v", nmResp["wav_path"])
	}
	var nmMeta map[string]any
	nmMetaRaw, err := os.ReadFile(filepath.Join(dir, nmResp["json_path"].(string)))
	must(t, err)
	must(t, json.Unmarshal(nmMetaRaw, &nmMeta))
	if _, hasBoard := nmMeta["board"]; hasBoard {
		t.Fatalf("invalid X-Board-Model should be dropped, got %v", nmMeta["board"])
	}

	// Verify /api/v1/collector/stats reflects all 5 turns, 3 command recordings, 1 wake, 1 near_miss.
	var stats nodelink.CollectorStats
	must(t, json.Unmarshal(readBody(t, request(t, bridge, http.MethodGet, "/api/v1/collector/stats", nil, true, false), http.StatusOK), &stats))
	if !stats.Enabled || stats.Interactions != 5 || stats.CommandRecordings != 3 || stats.WakeUploads != 1 || stats.NearMissUploads != 1 || stats.LastStorageError != "" {
		t.Fatalf("unexpected collector stats: %+v", stats)
	}
	results["stats"] = stats

	// Disabled collector rejects /upload/wake with 404.
	disabledLan := httptest.NewServer(nodelink.NewServer(nodelink.Deps{
		Collector:  nodelink.NewCollector(t.Context(), h.db, "", nil),
		Nodes:      h.nodes,
		NodeTokens: map[string]string{sofa: "living"},
	}).Handler())
	defer disabledLan.Close()
	req, err := http.NewRequest(http.MethodPost, disabledLan.URL+"/upload/wake", bytes.NewReader(validWAV))
	must(t, err)
	req.Header.Set("Authorization", "Bearer living")
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	readBody(t, resp, http.StatusNotFound)

	// Config validation rejects enabled collector without an absolute dir.
	examplesDir := filepath.Join("..", "..", "examples")
	for _, badDir := range []string{"", "relative/path"} {
		hc := h.cfg.Hub
		hc.Collector = config.CollectorConfig{Enabled: true, Dir: badDir}
		raw, err := yaml.Marshal(hc)
		must(t, err)
		hubPath := filepath.Join(t.TempDir(), "hub.yaml")
		must(t, os.WriteFile(hubPath, raw, 0o600))
		if _, err := config.LoadFromFiles(
			hubPath,
			filepath.Join(examplesDir, "nodes.example.yaml"),
			filepath.Join(examplesDir, "members.example.yaml"),
			filepath.Join(examplesDir, "ha-policy.example.yaml"),
		); err == nil {
			t.Fatalf("expected validation error for collector.dir=%q", badDir)
		}
	}
}
