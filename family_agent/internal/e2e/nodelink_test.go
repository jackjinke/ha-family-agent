package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/nodelink"
)

func synthHarmonicPCM16(sampleRate, durationMS int, freqs []float64) []byte {
	n := sampleRate * durationMS / 1000
	out := make([]byte, n*2)
	amp := 12000.0 / float64(len(freqs))
	for i := range n {
		tm := float64(i) / float64(sampleRate)
		var v float64
		for idx, f := range freqs {
			mod := 1.0 + 0.15*math.Sin(2*math.Pi*4.0*tm+float64(idx))
			v += amp * mod * math.Sin(2*math.Pi*f*tm)
		}
		s := int16(max(-32767, min(32767, int(v))))
		out[2*i] = byte(s)
		out[2*i+1] = byte(s >> 8)
	}
	return out
}

func dialDirectWS(t *testing.T, baseURL, nodeID, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/node?node_id=" + nodeID
	hdr := make(http.Header)
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	return websocket.DefaultDialer.Dial(wsURL, hdr)
}

func readWSMsgOfType(t *testing.T, conn *websocket.Conn, wantTypes ...string) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws message (waiting for %v): %v", wantTypes, err)
		}
		var msg map[string]any
		must(t, json.Unmarshal(payload, &msg))
		typ, _ := msg["type"].(string)
		for _, want := range wantTypes {
			if typ == want {
				return msg
			}
		}
	}
}

func readAudioFramesUntilTurnDone(t *testing.T, conn *websocket.Conn) ([]map[string]any, map[string]any) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var frames []map[string]any
	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws message waiting for turn_done: %v", err)
		}
		var msg map[string]any
		must(t, json.Unmarshal(payload, &msg))
		switch msg["type"] {
		case "audio_frame":
			frames = append(frames, msg)
		case "turn_done":
			return frames, msg
		}
	}
}

func TestDirectWSMultiNodeArbitrationFollowUpAndStaleGeneration(t *testing.T) {
	results := writeArtifact(t, "nodelink arbitration, chunked audio, strict ACK ownership, follow-up continuation, Key1 cancel, and stale-generation fence", map[string]any{})

	slowBlock := make(chan struct{})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 80
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
				cfg.Nodes.AcousticGroups[i].LeaseTTLSeconds = 10
			}
		},
		rounds: []llm.ScriptedRound{
			textRound("今天北京22度，还需要我查明天吗？"),
			textRound("明天北京24度，晴天。"),
			textRound("好的，还需要调整别的地方吗？"),
			textRound("已为你重新开启对话。"),
			toolRound(llm.ResponseItem{
				Type: "function_call", CallID: "call-slow", Name: "ha_get_state",
				Arguments: `{"entity_id":"light.living_main"}`,
			}),
			textRound("不应该被旧代际播放。"),
		},
	})
	h.home.beforeGetState = func(ctx context.Context, _ string) error {
		select {
		case <-slowBlock:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Produce a 3-second WAV (> 65,535 chars in base64) to prove hub chunks audio below ArduinoJson's cap.
	longReplyWAV := speech.WrapPCM16AsWAV(synthHarmonicPCM16(16000, 3000, []float64{440}), 16000)
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "今天北京天气怎么样？", SynthesizeWAV: longReplyWAV})
	samplePCM := synthHarmonicPCM16(16000, 300, []float64{220, 660})

	dws := nodelink.NewServer(nodelink.Deps{
		Nodes:    h.nodes,
		Identity: h.identity,
		Brain:    h.brain,
		Speech:   h.voice,
		Language: "zh-CN",
		NodeTokens: map[string]string{
			sofa:   "tok-sofa",
			dining: "tok-dining",
		},
	})
	srv := httptest.NewServer(dws.Handler())
	t.Cleanup(srv.Close)

	// 1. Auth rejection: missing token and mismatched node token fail closed with 401.
	if _, resp, err := dialDirectWS(t, srv.URL, sofa, ""); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing nodelink token, got err=%v resp=%v", err, resp)
	}
	if _, resp, err := dialDirectWS(t, srv.URL, sofa, "tok-dining"); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for cross-node token, got err=%v resp=%v", err, resp)
	}

	sofaConn, _, err := dialDirectWS(t, srv.URL, sofa, "tok-sofa")
	must(t, err)
	t.Cleanup(func() { _ = sofaConn.Close() })
	diningConn, _, err := dialDirectWS(t, srv.URL, dining, "tok-dining")
	must(t, err)
	t.Cleanup(func() { _ = diningConn.Close() })

	// 2. Simultaneous living-room wake arbitration -> single winner, claim_id echoed, generation incremented.
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "wake_claim", "node_id": sofa, "claim_id": 101,
		"speech_rms_db": -22.0, "noise_floor_db": -50.0,
	}))
	must(t, diningConn.WriteJSON(map[string]any{
		"type": "wake_claim", "node_id": dining, "claim_id": 202,
		"speech_rms_db": -34.0, "noise_floor_db": -50.0,
	}))

	sofaGrant := readWSMsgOfType(t, sofaConn, "wake_grant")
	diningYield := readWSMsgOfType(t, diningConn, "wake_yield")
	results["sofa_grant"] = sofaGrant
	results["dining_yield"] = diningYield
	if sofaGrant["claim_id"].(float64) != 101 {
		t.Fatalf("expected claim_id 101 echoed in wake_grant, got %v", sofaGrant["claim_id"])
	}
	if diningYield["claim_id"].(float64) != 202 || diningYield["winner_node_id"] != sofa {
		t.Fatalf("expected dining yield to sofa with claim_id 202, got %+v", diningYield)
	}
	gen1 := uint64(sofaGrant["generation"].(float64))
	lease1 := sofaGrant["lease_id"].(string)
	turn1 := sofaGrant["turn_id"].(string)

	// 3. Turn 1: real binary PCM -> chunked WAV frames (< 65,535 chars each) -> follow_up blocked BEFORE ACK -> ACK arms follow-up.
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, samplePCM))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn1}))
	frames1, done1 := readAudioFramesUntilTurnDone(t, sofaConn)
	if len(frames1) < 4 {
		t.Fatalf("expected 3s reply to split into >=4 bounded audio_frame chunks, got %d", len(frames1))
	}
	for i, f := range frames1 {
		b64, _ := f["audio_b64"].(string)
		if len(b64) == 0 || len(b64) >= 65535 {
			t.Fatalf("chunk %d exceeded ArduinoJson 65535-char string cap: len=%d", i, len(b64))
		}
		if uint64(f["generation"].(float64)) != gen1 {
			t.Fatalf("chunk %d generation mismatch: got %v want %d", i, f["generation"], gen1)
		}
	}
	results["turn1_chunk_count"] = len(frames1)
	if done1["continue_conversation"] != true {
		t.Fatalf("expected continue_conversation=true on turn 1: %+v", done1)
	}
	conv1 := done1["hub_conversation_id"].(string)

	// Negative check: follow_up_start BEFORE playback_ack must fail closed.
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "follow_up_start", "node_id": sofa, "hub_conversation_id": conv1, "lease_id": lease1, "generation": gen1,
	}))
	earlyErr := readWSMsgOfType(t, sofaConn, "error")
	if earlyErr["code"] != "follow_up_not_armed" {
		t.Fatalf("expected follow_up_not_armed before playback_ack, got %+v", earlyErr)
	}

	// Negative check: forged playback_ack for wrong turn_id is rejected without releasing lease.
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": "forged-turn", "lease_id": lease1, "generation": gen1, "status": "failed",
	}))
	forgedErr := readWSMsgOfType(t, sofaConn, "error")
	if forgedErr["code"] != "turn_mismatch" {
		t.Fatalf("expected turn_mismatch for forged playback_ack, got %+v", forgedErr)
	}

	// Legitimate confirmed playback ACK arms continuation and is consumed strictly once.
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn1, "lease_id": lease1, "generation": gen1, "status": "confirmed_completed",
	}))
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn1, "lease_id": lease1, "generation": gen1, "status": "failed",
	}))
	dupAckErr := readWSMsgOfType(t, sofaConn, "error")
	if dupAckErr["code"] != "no_pending_ack" {
		t.Fatalf("expected second playback_ack to be rejected with no_pending_ack, got %+v", dupAckErr)
	}

	// Now follow_up_start succeeds and keeps HubConversationID!
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "那明天呢？"})
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "follow_up_start", "node_id": sofa, "hub_conversation_id": conv1, "lease_id": lease1, "generation": gen1,
	}))
	fack := readWSMsgOfType(t, sofaConn, "follow_up_ack")
	turn2 := fack["turn_id"].(string)
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, samplePCM))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn2}))
	_, done2 := readAudioFramesUntilTurnDone(t, sofaConn)
	conv2 := done2["hub_conversation_id"].(string)
	results["positive_followup_same_conv"] = conv1 == conv2
	if conv1 != conv2 {
		t.Fatalf("follow_up_start lost HubConversationID: turn1=%q turn2=%q", conv1, conv2)
	}
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn2, "lease_id": lease1, "generation": gen1, "status": "confirmed_completed",
	}))

	// 4. Negative control: request follow-up -> Key1 turn_cancel -> fresh wake_claim yields NEW HubConversationID.
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "帮我看看客厅灯"})
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "wake_claim", "node_id": sofa, "claim_id": 103, "snr_db": 26.0,
	}))
	grant3 := readWSMsgOfType(t, sofaConn, "wake_grant")
	turn3 := grant3["turn_id"].(string)
	lease3 := grant3["lease_id"].(string)
	gen3 := uint64(grant3["generation"].(float64))
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, samplePCM))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn3}))
	_, done3 := readAudioFramesUntilTurnDone(t, sofaConn)
	conv3 := done3["hub_conversation_id"].(string)
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn3, "lease_id": lease3, "generation": gen3, "status": "confirmed_completed",
	}))
	// Simulate Key1 cancel WITH completed turn_id (matching ESPHome proximity_wake in FOLLOW_UP_ARMED)!
	must(t, sofaConn.WriteJSON(map[string]any{"type": "turn_cancel", "turn_id": turn3, "lease_id": lease3, "reason": "key1_cancel"}))
	// Immediately follow with fresh WakeClaim within 3 s.
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "现在几点"})
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "wake_claim", "node_id": sofa, "claim_id": 104, "snr_db": 26.0,
	}))
	grant4 := readWSMsgOfType(t, sofaConn, "wake_grant")
	turn4 := grant4["turn_id"].(string)
	lease4 := grant4["lease_id"].(string)
	gen4 := uint64(grant4["generation"].(float64))
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, samplePCM))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn4}))
	_, done4 := readAudioFramesUntilTurnDone(t, sofaConn)
	conv4 := done4["hub_conversation_id"].(string)
	results["cancel_then_wake_new_conv"] = conv4 != conv3
	if conv4 == conv3 {
		t.Fatalf("Key1 cancel + fresh wake_claim reused old HubConversationID %q", conv3)
	}
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn4, "lease_id": lease4, "generation": gen4, "status": "confirmed_completed",
	}))

	// 5. Stale-generation fence: sofa starts slow turn; lease released -> generation advances immediately -> dining wins -> sofa stale audio suppressed.
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "查一下客厅主灯状态"})
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 105, "snr_db": 25.0}))
	grant5 := readWSMsgOfType(t, sofaConn, "wake_grant")
	turn5 := grant5["turn_id"].(string)
	lease5 := grant5["lease_id"].(string)
	gen5 := uint64(grant5["generation"].(float64))
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, samplePCM))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn5}))
	time.Sleep(40 * time.Millisecond)

	// Releasing lease5 MUST advance group generation even before another node wins!
	groupID := sofaGrant["group_id"].(string)
	h.nodes.ReleaseLease(lease5)
	if afterRel := h.nodes.GroupGeneration(groupID); afterRel <= gen5 {
		t.Fatalf("expected group generation to advance on ReleaseLease (%d <= %d)", afterRel, gen5)
	}
	must(t, diningConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": dining, "claim_id": 205, "snr_db": 29.0}))
	diningGrant := readWSMsgOfType(t, diningConn, "wake_grant")
	gen6 := uint64(diningGrant["generation"].(float64))
	if gen6 <= gen5 {
		t.Fatalf("expected dining generation > sofa generation (%d <= %d)", gen6, gen5)
	}
	close(slowBlock)

	_ = sofaConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	for {
		_, payload, rerr := sofaConn.ReadMessage()
		if rerr != nil {
			break
		}
		var msg map[string]any
		must(t, json.Unmarshal(payload, &msg))
		if msg["type"] == "audio_frame" && uint64(msg["generation"].(float64)) == gen5 {
			t.Fatalf("stale generation %d audio_frame leaked after generation %d won: %+v", gen5, gen6, msg)
		}
	}
	results["stale_generation_suppressed"] = true
}

func TestDirectWSSecurityAndFailureControls(t *testing.T) {
	results := writeArtifact(t, "nodelink security & liveness: no transcript override, TTS failure aborts turn, silent satellite lease expires", map[string]any{})

	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 30
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
				cfg.Nodes.AcousticGroups[i].LeaseTTLSeconds = 1
			}
		},
		rounds: []llm.ScriptedRound{
			textRound("这条回复合成会失败，绝不能发出 turn_done。"),
			textRound("未确认的回复一。"),
			textRound("过期后延迟确认的回复。"),
			textRound("需要继续吗？"),
			textRound("正在缓慢合成的回复。"),
		},
	})
	var clockUnixNano atomic.Int64
	clockUnixNano.Store(time.Now().UnixNano())
	fakeClock := func() time.Time { return time.Unix(0, clockUnixNano.Load()) }
	h.nodes.SetClock(fakeClock)

	dws := nodelink.NewServer(nodelink.Deps{
		Nodes:    h.nodes,
		Identity: h.identity,
		Brain:    h.brain,
		Speech:   h.voice,
		Language: "zh-CN",
		Clock:    fakeClock,
		NodeTokens: map[string]string{
			sofa:   "tok-sofa",
			dining: "tok-dining",
		},
	})
	srv := httptest.NewServer(dws.Handler())
	t.Cleanup(srv.Close)

	sofaConn, _, err := dialDirectWS(t, srv.URL, sofa, "tok-sofa")
	must(t, err)
	t.Cleanup(func() { _ = sofaConn.Close() })
	diningConn, _, err := dialDirectWS(t, srv.URL, dining, "tok-dining")
	must(t, err)
	t.Cleanup(func() { _ = diningConn.Close() })

	// 1. Forged transcript override without captured PCM is rejected with empty_audio.
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "snr_db": 25.0}))
	grant1 := readWSMsgOfType(t, sofaConn, "wake_grant")
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": grant1["turn_id"], "transcript": "forged command"}))
	err1 := readWSMsgOfType(t, sofaConn, "error")
	if err1["code"] != "empty_audio" || err1["turn_id"] != grant1["turn_id"] {
		t.Fatalf("expected turn-scoped empty_audio error when PCM omitted, got %+v", err1)
	}
	results["transcript_override_blocked"] = true

	// 1b. WAV-wrapped binary frame rejected at nodelink boundary so ASR and identity always see canonical raw PCM16.
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 11, "snr_db": 25.0}))
	grantWAV := readWSMsgOfType(t, sofaConn, "wake_grant")
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, speech.WrapPCM16AsWAV(synthHarmonicPCM16(16000, 120, []float64{300}), 16000)))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": grantWAV["turn_id"]}))
	errWAV := readWSMsgOfType(t, sofaConn, "error")
	if errWAV["code"] != "invalid_audio_format" {
		t.Fatalf("expected invalid_audio_format when WAV header sent over nodelink, got %+v", errWAV)
	}
	results["wav_container_rejected"] = true

	// 2. Clause TTS synthesis failure emits turn-scoped tts_failed error and NEVER emits turn_done.
	h.voice.SetBehavior(speech.FakeBehavior{
		Transcript:      "你好",
		SynthesizeError: errors.New("tts backend down"),
	})
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 2, "snr_db": 25.0}))
	grant2 := readWSMsgOfType(t, sofaConn, "wake_grant")
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, synthHarmonicPCM16(16000, 200, []float64{300})))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": grant2["turn_id"]}))
	err2 := readWSMsgOfType(t, sofaConn, "error", "turn_done")
	if err2["type"] != "error" || err2["code"] != "tts_failed" || err2["turn_id"] != grant2["turn_id"] {
		t.Fatalf("expected tts_failed turn-scoped error (never turn_done), got %+v", err2)
	}
	results["tts_failure_aborts_turn"] = true

	// 3. Silent satellite that wins a lease and sends nothing lets its lease expire at TTL;
	//    a late heartbeat on that expired lease notifies the sink via generation_update and peer can claim!
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 3, "snr_db": 25.0}))
	grant3 := readWSMsgOfType(t, sofaConn, "wake_grant")
	lease3 := grant3["lease_id"].(string)
	gen3 := uint64(grant3["generation"].(float64))
	clockUnixNano.Add(int64(2 * time.Second))
	if h.nodes.IsLeaseActive(lease3) {
		t.Fatalf("expected silent satellite lease %q to expire after TTL without client heartbeats", lease3)
	}
	must(t, sofaConn.WriteJSON(map[string]any{"type": "heartbeat", "lease_id": lease3}))
	var genUpd map[string]any
	for {
		genUpd = readWSMsgOfType(t, sofaConn, "generation_update")
		if uint64(genUpd["generation"].(float64)) > gen3 {
			break
		}
	}
	must(t, diningConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": dining, "claim_id": 4, "snr_db": 24.0}))
	diningGrant := readWSMsgOfType(t, diningConn, "wake_grant")
	if diningGrant["node_id"] != dining {
		t.Fatalf("expected dining to acquire lease after silent sofa expiry, got %+v", diningGrant)
	}
	results["silent_lease_expired"] = true

	// 4. Omitted playback_ack identifiers are rejected with missing_ack_fields.
	must(t, sofaConn.WriteJSON(map[string]any{"type": "playback_ack", "status": "confirmed_completed"}))
	missErr := readWSMsgOfType(t, sofaConn, "error")
	if missErr["code"] != "missing_ack_fields" {
		t.Fatalf("expected missing_ack_fields on incomplete playback_ack, got %+v", missErr)
	}
	results["incomplete_ack_rejected"] = true

	// 5. Unacknowledged turn_done replaced by a fresh wake_claim settles the old turn as cancelled in turn_audit.
	diningLease := diningGrant["lease_id"].(string)
	h.nodes.ReleaseLease(diningLease)
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "测试未确认被新唤醒打断"})
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 5, "snr_db": 25.0}))
	grant5 := readWSMsgOfType(t, sofaConn, "wake_grant")
	turn5 := grant5["turn_id"].(string)
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, synthHarmonicPCM16(16000, 150, []float64{300})))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn5}))
	_, _ = readAudioFramesUntilTurnDone(t, sofaConn)
	// Send fresh wake_claim WITHOUT sending playback_ack for turn5!
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 6, "snr_db": 25.0}))
	grant6 := readWSMsgOfType(t, sofaConn, "wake_grant")
	if got := sqlValue[string](t, h, `SELECT playback_status FROM turn_audit WHERE turn_id = ?`, turn5); got != "cancelled" {
		t.Fatalf("expected unacknowledged turn %q replaced by fresh wake to settle as cancelled, got %q", turn5, got)
	}
	results["unacked_wake_settled_cancelled"] = true

	// 6. Late playback_ack (confirmed_completed) after lease expiry settles as cancelled (never confirmed_completed).
	turn6 := grant6["turn_id"].(string)
	lease6 := grant6["lease_id"].(string)
	gen6 := uint64(grant6["generation"].(float64))
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, synthHarmonicPCM16(16000, 150, []float64{300})))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn6}))
	_, _ = readAudioFramesUntilTurnDone(t, sofaConn)
	// Expire lease6 before client sends playback_ack!
	clockUnixNano.Add(int64(2 * time.Second))
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn6, "lease_id": lease6, "generation": gen6, "status": "confirmed_completed",
	}))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sqlValue[string](t, h, `SELECT playback_status FROM turn_audit WHERE turn_id = ?`, turn6) == "cancelled" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := sqlValue[string](t, h, `SELECT playback_status FROM turn_audit WHERE turn_id = ?`, turn6); got != "cancelled" {
		t.Fatalf("expected expired-lease playback_ack to settle as cancelled, got %q", got)
	}
	results["expired_ack_settled_cancelled"] = true

	// 7. Key1 cancel with previous turn_id while follow_up_ack is in flight cancels cleanly and releases lease,
	//    AND heartbeat echoes req_id in heartbeat_ack!
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "测试追问取消"})
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 7, "snr_db": 25.0}))
	grant7 := readWSMsgOfType(t, sofaConn, "wake_grant")
	turn7 := grant7["turn_id"].(string)
	lease7 := grant7["lease_id"].(string)
	gen7 := uint64(grant7["generation"].(float64))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "heartbeat", "lease_id": lease7, "req_id": 42}))
	hbAck := readWSMsgOfType(t, sofaConn, "heartbeat_ack")
	if uint32(hbAck["req_id"].(float64)) != 42 || hbAck["lease_id"] != lease7 {
		t.Fatalf("expected heartbeat_ack with req_id 42 for %q, got %+v", lease7, hbAck)
	}
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, synthHarmonicPCM16(16000, 150, []float64{300})))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn7}))
	_, done7 := readAudioFramesUntilTurnDone(t, sofaConn)
	conv7 := done7["hub_conversation_id"].(string)
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turn7, "lease_id": lease7, "generation": gen7, "status": "confirmed_completed",
	}))
	// Send follow_up_start and immediately send Key1 turn_cancel using the PREVIOUS turn_id (turn7) before processing follow_up_ack!
	must(t, sofaConn.WriteJSON(map[string]any{
		"type": "follow_up_start", "node_id": sofa, "hub_conversation_id": conv7, "lease_id": lease7, "generation": gen7,
	}))
	_ = readWSMsgOfType(t, sofaConn, "follow_up_ack")
	must(t, sofaConn.WriteJSON(map[string]any{"type": "turn_cancel", "turn_id": turn7, "lease_id": lease7, "reason": "key1_cancel"}))
	_ = readWSMsgOfType(t, sofaConn, "generation_update")
	if h.nodes.IsLeaseActive(lease7) {
		t.Fatalf("expected Key1 cancel with prior turn_id during in-flight follow_up_ack to release lease %q", lease7)
	}
	if got := sqlValue[string](t, h, `SELECT playback_status FROM turn_audit WHERE turn_id = ?`, turn7); got != "confirmed_completed" {
		t.Fatalf("expected already-confirmed turn7 audit to remain confirmed_completed, got %q", got)
	}
	results["in_flight_followup_key1_cancel_ok"] = true

	// 8. Key1 cancel interrupting slow TTS synthesis records PlaybackCancelled (NEVER overwritten by PlaybackFailed)!
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "测试合成中取消", Latency: 400 * time.Millisecond})
	must(t, sofaConn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 8, "snr_db": 25.0}))
	grant8 := readWSMsgOfType(t, sofaConn, "wake_grant")
	turn8 := grant8["turn_id"].(string)
	lease8 := grant8["lease_id"].(string)
	must(t, sofaConn.WriteMessage(websocket.BinaryMessage, synthHarmonicPCM16(16000, 150, []float64{300})))
	must(t, sofaConn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn8}))
	// Wait until turn8 enters synthesis (audit row inserted after ASR/LLM or during slow TTS), then cancel via Key1!
	waitAudit := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitAudit) {
		if sqlValue[int](t, h, `SELECT count(*) FROM turn_audit WHERE turn_id = ?`, turn8) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	must(t, sofaConn.WriteJSON(map[string]any{"type": "turn_cancel", "turn_id": turn8, "lease_id": lease8, "reason": "key1_cancel"}))
	time.Sleep(150 * time.Millisecond)
	if got := sqlValue[string](t, h, `SELECT playback_status FROM turn_audit WHERE turn_id = ?`, turn8); got != "cancelled" {
		t.Fatalf("expected Key1 cancel during slow TTS to settle as cancelled (not failed), got %q", got)
	}
	results["cancel_during_tts_stays_cancelled"] = true
}
func TestVoiceprintSpeakerIsolationAmbiguousAndConfirmedCuration(t *testing.T) {
	results := writeArtifact(t, "CPU voiceprint resolution, member privacy isolation, ambiguous fallback, and confirmed-playback curation", map[string]any{})

	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].ElectionWindowMS = 50
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
		},
		rounds: []llm.ScriptedRound{
			textRound("记住啦，你的私密偏好已确认。"),
			textRound("好的，小朋友。"),
			textRound("你好，访客。"),
			textRound("被取消的回复不会触发记忆提炼。"),
		},
		curation: []string{
			`[{"scope":"member","owner_id":"adult_1","sensitivity":"normal","content":"adult_1 prefers oolong tea","tags":"tea","supersedes_content":""}]`,
			`[]`,
			`[{"scope":"member","owner_id":"adult_1","sensitivity":"normal","content":"should not curate cancelled turn","tags":"tea","supersedes_content":""}]`,
		},
	})
	h.identity.SetVoiceprintEmbedder(identity.NewSpectralEmbedder(), 0.85, 0.08)

	// Seed a private adult_1 memory so we verify only voiceprint-verified adult_1 sees it.
	_, err := h.memory.CommitExplicit(h.ctx, domain.WriteAuthority{
		AllowedWriteScopes: []domain.ScopeTarget{{Scope: domain.ScopeMember, OwnerID: adult}},
		SourceNodeID:       study,
	}, memory.MemoryWrite{
		Scope: domain.ScopeMember, OwnerID: adult, Sensitivity: domain.SensitivityNormal,
		Content: "adult_1 secret espresso recipe", Tags: "coffee",
	})
	must(t, err)

	adultPCM := synthHarmonicPCM16(16000, 500, []float64{160, 480, 1100})
	childPCM := synthHarmonicPCM16(16000, 500, []float64{360, 1080, 2700})
	strangerPCM := synthHarmonicPCM16(16000, 500, []float64{2100, 4300, 6100})

	// Enroll via authenticated hubapi HTTP API (testing WAV auto-normalization too!).

	bridgeSrv := httptest.NewServer(h.bridge.Handler())
	t.Cleanup(bridgeSrv.Close)

	enroll := func(memberID string, wav []byte) {
		req, err := http.NewRequest(http.MethodPost, bridgeSrv.URL+"/api/v1/members/"+memberID+"/voiceprints", bytes.NewReader(wav))
		must(t, err)
		req.Header.Set("Authorization", "Bearer "+bridgeToken)
		req.Header.Set("X-Source-Artifact", "2026-12-07_command.wav")
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("enroll %s returned %d: %s", memberID, resp.StatusCode, body)
		}
	}
	enroll(adult, speech.WrapPCM16AsWAV(adultPCM, 16000))
	enroll(child, speech.WrapPCM16AsWAV(childPCM, 16000))

	// List enrolled voiceprints via API.
	listReq, _ := http.NewRequest(http.MethodGet, bridgeSrv.URL+"/api/v1/voiceprints", nil)
	listReq.Header.Set("Authorization", "Bearer "+bridgeToken)
	listResp, err := http.DefaultClient.Do(listReq)
	must(t, err)
	var vps []identity.VoiceprintRecord
	must(t, json.NewDecoder(listResp.Body).Decode(&vps))
	listResp.Body.Close()
	if len(vps) != 2 {
		t.Fatalf("expected 2 enrolled voiceprints, got %d", len(vps))
	}

	// Verify direct Resolve behavior for adult, child, and unenrolled stranger.
	studyProf, _ := h.nodes.Profile(study)
	spAdult := h.identity.Resolve(h.ctx, identity.IdentityInput{Node: studyProf, AudioPCM16: adultPCM})
	spChild := h.identity.Resolve(h.ctx, identity.IdentityInput{Node: studyProf, AudioPCM16: childPCM})
	spStranger := h.identity.Resolve(h.ctx, identity.IdentityInput{Node: studyProf, AudioPCM16: strangerPCM})
	results["resolve_adult"] = map[string]any{"kind": spAdult.Kind, "member": spAdult.MemberID, "source": spAdult.Source, "conf": spAdult.Confidence}
	results["resolve_child"] = map[string]any{"kind": spChild.Kind, "member": spChild.MemberID, "source": spChild.Source, "conf": spChild.Confidence}
	results["resolve_stranger"] = map[string]any{"kind": spStranger.Kind, "member": spStranger.MemberID, "source": spStranger.Source}
	if spAdult.Kind != domain.IdentityIdentified || spAdult.MemberID != adult || spAdult.Source != "voiceprint" {
		t.Fatalf("expected adult_1 voiceprint match, got %+v", spAdult)
	}
	if spChild.Kind != domain.IdentityIdentified || spChild.MemberID != child {
		t.Fatalf("expected child_1 voiceprint match, got %+v", spChild)
	}
	if spStranger.Kind == domain.IdentityIdentified {
		t.Fatalf("expected stranger to stay unverified, got %+v", spStranger)
	}

	// Verify over nodelink: ASR and voiceprint derive from the exact same captured PCM.
	dws := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice,
		Language: "zh-CN", NodeTokens: map[string]string{study: "tok-study"},
	})
	wsSrv := httptest.NewServer(dws.Handler())
	t.Cleanup(wsSrv.Close)

	conn, _, err := dialDirectWS(t, wsSrv.URL, study, "tok-study")
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	runVoiceTurn := func(pcm []byte, asrText string, ackStatus string) {
		h.voice.SetBehavior(speech.FakeBehavior{Transcript: asrText})
		must(t, conn.WriteJSON(map[string]any{"type": "wake_claim", "node_id": study, "snr_db": 25.0}))
		grant := readWSMsgOfType(t, conn, "wake_grant")
		turnID := grant["turn_id"].(string)
		leaseID := grant["lease_id"].(string)
		gen := uint64(grant["generation"].(float64))
		must(t, conn.WriteMessage(websocket.BinaryMessage, pcm))
		must(t, conn.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turnID}))
		_ = readWSMsgOfType(t, conn, "turn_done")
		must(t, conn.WriteJSON(map[string]any{"type": "playback_ack", "turn_id": turnID, "lease_id": leaseID, "generation": gen, "status": ackStatus}))
	}

	runVoiceTurn(adultPCM, "我的咖啡偏好是什么", "confirmed_completed")
	runVoiceTurn(childPCM, "咖啡偏好是什么", "confirmed_completed")
	runVoiceTurn(strangerPCM, "咖啡偏好是什么", "confirmed_completed")
	runVoiceTurn(adultPCM, "顺便记住我喜欢抹茶", "cancelled")

	// Enroll a near-identical timbre voice (senior_1) and verify margin collision fails closed to IdentityAmbiguous.
	seniorPCM := synthHarmonicPCM16(16000, 500, []float64{162, 483, 1105})
	enroll(senior, speech.WrapPCM16AsWAV(seniorPCM, 16000))
	midwayPCM := synthHarmonicPCM16(16000, 500, []float64{161, 481, 1102})
	spMidway := h.identity.Resolve(h.ctx, identity.IdentityInput{Node: studyProf, AudioPCM16: midwayPCM})
	results["resolve_midway_ambiguous"] = map[string]any{"kind": spMidway.Kind, "tool_role": spMidway.Policy.ToolRole, "conf": spMidway.Confidence}
	if spMidway.Kind != domain.IdentityAmbiguous || spMidway.Policy.ToolRole != domain.RoleUnenrolled {
		t.Fatalf("expected close-speaker collision to resolve to IdentityAmbiguous with unenrolled tool role, got %+v", spMidway)
	}
	reqs := h.model.Requests()
	if len(reqs) != 4 {
		t.Fatalf("expected 4 model requests, got %d", len(reqs))
	}
	if !strings.Contains(reqs[0].Instructions, "adult_1 secret espresso recipe") {
		t.Fatalf("adult_1 voiceprint turn missed member memory: %s", reqs[0].Instructions)
	}
	if strings.Contains(reqs[1].Instructions, "adult_1 secret espresso recipe") {
		t.Fatalf("child_1 voiceprint turn leaked adult_1 memory!")
	}
	if strings.Contains(reqs[2].Instructions, "adult_1 secret espresso recipe") {
		t.Fatalf("unenrolled stranger leaked adult_1 memory!")
	}
	// Drain curation and confirm adult_1's confirmed-playback turn produced curated member memory.
	must(t, h.memory.Close())
	mems, err := h.memory.ListActive(h.ctx, domain.ScopeMember, adult, true, 50)
	must(t, err)
	foundCurated := false
	for _, m := range mems {
		if strings.Contains(m.Content, "oolong tea") {
			foundCurated = true
		}
		if strings.Contains(m.Content, "should not curate cancelled turn") {
			t.Fatalf("cancelled playback unexpectedly curated memory: %+v", m)
		}
	}
	results["curated_member_memory_found"] = foundCurated
	if !foundCurated {
		t.Fatalf("expected confirmed-playback adult voiceprint turn to curate member memory, got %+v", mems)
	}
}

func TestDirectWSWakeOnlyInstantAckAndFollowUp(t *testing.T) {
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			if cfg.Hub.Speech.Placeholder.Phrases == nil {
				cfg.Hub.Speech.Placeholder.Phrases = map[string]string{}
			}
			cfg.Hub.Speech.Placeholder.Phrases["wake_ack"] = "我在。"
		},
		rounds: []llm.ScriptedRound{textRound("书房灯已经打开。")},
	})
	must(t, h.voice.WarmPlaceholders(h.ctx))
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "zh-CN",
		NodeTokens: map[string]string{sofa: "tok-sofa"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	_ = readWSMsgOfType(t, ws, "hello_ack")
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "wake_word": "Hey Agent", "snr_db": 14.0}))
	grant := readWSMsgOfType(t, ws, "wake_grant")
	if got := int(grant["vad_silence_ms"].(float64)); got <= 0 {
		t.Fatalf("expected positive vad_silence_ms in wake_grant, got %+v", grant)
	}
	turnID := grant["turn_id"].(string)
	leaseID := grant["lease_id"].(string)
	gen := uint64(grant["generation"].(float64))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turnID, "wake_only": true, "language": "zh-CN"}))

	frames, done := readAudioFramesUntilTurnDone(t, ws)
	if len(frames) == 0 || frames[0]["placeholder_key"] != "wake_ack" || done["continue_conversation"] != true {
		t.Fatalf("expected wake_ack audio and continue_conversation=true, frames=%d done=%+v", len(frames), done)
	}
	if len(h.model.Requests()) != 0 {
		t.Fatalf("wake_only must not invoke LLM, got %d requests", len(h.model.Requests()))
	}
	must(t, ws.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turnID, "lease_id": leaseID, "generation": gen, "status": "confirmed_completed",
	}))
	must(t, ws.WriteJSON(map[string]any{
		"type": "follow_up_start", "node_id": sofa, "lease_id": leaseID, "generation": gen,
		"hub_conversation_id": done["hub_conversation_id"].(string),
	}))
	_ = readWSMsgOfType(t, ws, "follow_up_ack")
}

func TestDirectWSLocalCueBypassesNetworkAudio(t *testing.T) {
	c1 := callItem("slow-dev", "ha_get_state", `{"entity_id":"light.study_main"}`)
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Hub.Speech.Placeholder.ThinkingGraceMS = 80
			cfg.Hub.Speech.Placeholder.GraceMS = 80
			if cfg.Hub.Speech.Placeholder.Phrases == nil {
				cfg.Hub.Speech.Placeholder.Phrases = map[string]string{}
			}
			cfg.Hub.Speech.Placeholder.Phrases["wake_ack"] = "我在。"
			cfg.Hub.Speech.Placeholder.Phrases["thinking"] = "稍等。"
			cfg.Hub.Speech.Placeholder.Phrases["checking_device"] = "稍等，我看一下设备。"
		},
		rounds: []llm.ScriptedRound{
			{Delay: 180 * time.Millisecond, OutputItems: []llm.ResponseItem{c1}},
			textRound("书房灯关着。"),
		},
	})
	// Simulate slow HA tool call (> GraceMS) so both thinking earcon and slow-tool cue fire.
	h.home.SetServiceHook(nil)
	must(t, h.voice.WarmPlaceholders(h.ctx))
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "zh-CN",
		NodeTokens: map[string]string{sofa: "tok-sofa"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()

	must(t, ws.WriteJSON(map[string]any{
		"type":       "hello",
		"node_id":    sofa,
		"local_cues": []string{"wake_ack", "thinking", "checking_device"},
	}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	// 1. wake_only must send local_cue("wake_ack") with ZERO audio_frame WAVs.
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "wake_word": "Hey Agent", "snr_db": 15.0}))
	grant := readWSMsgOfType(t, ws, "wake_grant")
	turnID := grant["turn_id"].(string)
	leaseID := grant["lease_id"].(string)
	gen := uint64(grant["generation"].(float64))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turnID, "wake_only": true, "language": "zh-CN"}))

	var wakeCues []string
	var wakeWAVFrames int
	var wakeDone map[string]any
	for {
		msg := readWSMsgOfType(t, ws, "local_cue", "audio_frame", "turn_done")
		switch msg["type"] {
		case "local_cue":
			wakeCues = append(wakeCues, msg["cue"].(string))
		case "audio_frame":
			wakeWAVFrames++
		case "turn_done":
			wakeDone = msg
		}
		if wakeDone != nil {
			break
		}
	}
	if len(wakeCues) != 1 || wakeCues[0] != "wake_ack" || wakeWAVFrames != 0 {
		t.Fatalf("wake_only expected local_cue=[wake_ack] and 0 WAV frames, got cues=%v wav=%d", wakeCues, wakeWAVFrames)
	}
	must(t, ws.WriteJSON(map[string]any{
		"type": "playback_ack", "turn_id": turnID, "lease_id": leaseID, "generation": gen, "status": "confirmed_completed",
	}))

	// 2. Follow-up slow Round 1 (> 80ms) must send local_cue("thinking") BEFORE TTS audio_frames.
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "书房灯开着吗？"})
	must(t, ws.WriteJSON(map[string]any{
		"type": "follow_up_start", "node_id": sofa, "lease_id": leaseID, "generation": gen,
		"hub_conversation_id": wakeDone["hub_conversation_id"].(string),
	}))
	ack := readWSMsgOfType(t, ws, "follow_up_ack")
	turn2 := ack["turn_id"].(string)
	pcm := synthHarmonicPCM16(16000, 200, []float64{300})
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turn2, "language": "zh-CN"}))

	var order []string
	for {
		msg := readWSMsgOfType(t, ws, "local_cue", "audio_frame", "turn_done")
		switch msg["type"] {
		case "local_cue":
			order = append(order, "cue:"+msg["cue"].(string))
		case "audio_frame":
			if msg["kind"] == "placeholder" {
				t.Fatalf("unexpected network placeholder audio_frame when local_cue advertised: %+v", msg)
			}
			order = append(order, "tts")
		case "turn_done":
			goto doneTurn2
		}
	}
doneTurn2:
	if len(order) < 2 || order[0] != "cue:thinking" || order[len(order)-1] != "tts" {
		t.Fatalf("expected local_cue(thinking) before TTS audio frames, got order=%v", order)
	}
}

func TestDirectWSFastToolSkipsSpokenPlaceholder(t *testing.T) {
	c1 := callItem("act-1", "ha_call_service", `{"domain":"light","service":"turn_off","entity_ids":["light.study_main"]}`)
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.Hub.Speech.Placeholder.ThinkingGraceMS = 2000
			cfg.Hub.Speech.Placeholder.GraceMS = 20
			cfg.Hub.Speech.Placeholder.Phrases = map[string]string{
				"thinking":        "Wait.",
				"checking_device": "Checking device.",
			}
		},
		rounds: []llm.ScriptedRound{
			{OutputItems: []llm.ResponseItem{c1}},
			textRound("Done."),
		},
	})
	h.home.SetServiceHook(func(ctx context.Context, _ homebus.ServiceCall) error {
		time.Sleep(60 * time.Millisecond)
		return nil
	})
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "en",
		NodeTokens: map[string]string{sofa: "tok-sofa"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa, "local_cues": []string{"thinking", "checking_device"}}))
	_ = readWSMsgOfType(t, ws, "hello_ack")
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "wake_word": "Hey Agent", "snr_db": 15.0}))
	grant := readWSMsgOfType(t, ws, "wake_grant")
	turnID := grant["turn_id"].(string)
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "Turn off study light."})
	must(t, ws.WriteMessage(websocket.BinaryMessage, synthHarmonicPCM16(16000, 200, []float64{300})))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": turnID, "language": "en"}))
	for {
		msg := readWSMsgOfType(t, ws, "local_cue", "audio_frame", "turn_done")
		if msg["type"] == "local_cue" && msg["cue"] == "checking_device" {
			t.Fatalf("fast tool ha_call_service must not emit checking_device placeholder")
		}
		if msg["type"] == "turn_done" {
			return
		}
	}
}

type fakeWakeTranscriber struct {
	mu    sync.Mutex
	text  string
	err   error
	calls atomic.Int32
}

func (f *fakeWakeTranscriber) setResult(text string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.err = text, err
}

func (f *fakeWakeTranscriber) Transcribe(_ context.Context, _ []byte, _ string) (string, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text, f.err
}

func TestDirectWSStage2WakeVerifyAndLocalAck(t *testing.T) {
	results := acceptanceArtifact(t, map[string]any{
		"node": sofa, "media": "media_player.living_tv", "playing_volume": 0.4,
		"matching_transcript": "Hey, Agent!",
	})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
			for i := range cfg.Nodes.Nodes {
				if cfg.Nodes.Nodes[i].NodeID == sofa {
					cfg.Nodes.Nodes[i].VerifyWakeSpeaker = true
					cfg.Nodes.Nodes[i].AmbientMediaEntities = []string{"media_player.living_tv"}
					cfg.Nodes.Nodes[i].AmbientMediaInactiveSwitches = []string{"switch.living_tv_art_mode"}
				}
			}
			cfg.Hub.Speech.Placeholder.Phrases = map[string]string{"wake_ack": "Yes?"}
		},
	})
	tr := &fakeWakeTranscriber{}
	verifier, err := nodelink.NewPatternWakeVerifier(tr, h.home, config.WakeVerifyConfig{
		Enabled:                 true,
		AcceptedPatterns:        []string{`hey\s*agent|heyagent`},
		TimeoutMS:               500,
		RequireWhenMediaPlaying: true,
	})
	must(t, err)
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "en",
		NodeTokens:   map[string]string{sofa: "tok-sofa"},
		WakeVerifier: verifier,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa, "local_cues": []string{"wake_ack"}}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	probeB64 := base64.StdEncoding.EncodeToString(synthHarmonicPCM16(16000, 600, []float64{300}))

	// 1. Candidate missing probe -> fail-closed wake_yield.
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "confidence": "candidate"}))
	if y := readWSMsgOfType(t, ws, "wake_yield"); y["reason"] != "missing_probe" {
		t.Fatalf("expected missing_probe, got %+v", y)
	}

	// 2. Candidate mismatch -> stage2_rejected.
	tr.setResult("random news audio", nil)
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 2, "confidence": "candidate", "pcm16_b64": probeB64}))
	if y := readWSMsgOfType(t, ws, "wake_yield"); y["reason"] != "stage2_rejected" {
		t.Fatalf("expected stage2_rejected, got %+v", y)
	}

	// 3. Candidate transcriber error -> fail-closed stage2_error.
	tr.setResult("", errors.New("daemon timeout"))
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 3, "confidence": "candidate", "pcm16_b64": probeB64}))
	if y := readWSMsgOfType(t, ws, "wake_yield"); y["reason"] != "stage2_error" {
		t.Fatalf("expected stage2_error, got %+v", y)
	}

	// 4. Confident with TV off -> grants without a Stage 2 probe.
	h.home.SetEntity(homebus.EntityState{EntityID: "media_player.living_tv", State: "off"})
	beforeCalls := tr.calls.Load()
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 4, "confidence": "confident"}))
	g := readWSMsgOfType(t, ws, "wake_grant", "wake_need_probe", "wake_yield")
	if g["type"] != "wake_grant" || g["wake_probe"] != true || tr.calls.Load() != beforeCalls {
		t.Fatalf("expected only a post-grant speaker probe while TV is off, got %+v", g)
	}
	results["tv_off"] = g

	// 5. local_ack_played=true skips duplicate local_cue("wake_ack") and finishes turn with continue_conversation.
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": g["turn_id"], "wake_only": true, "local_ack_played": true, "language": "en"}))
	msg := readWSMsgOfType(t, ws, "local_cue", "audio_frame", "turn_done")
	if msg["type"] != "turn_done" || msg["continue_conversation"] != true {
		t.Fatalf("expected immediate turn_done(continue_conversation=true) with local_ack_played, got %+v", msg)
	}
	must(t, ws.WriteJSON(map[string]any{"type": "playback_ack", "turn_id": g["turn_id"], "generation": g["generation"], "status": "completed"}))

	// 6. Confident with TV playing (unmuted) -> Stage 2 runs: mismatch yields, error fails open.
	h.home.SetEntity(homebus.EntityState{EntityID: "media_player.living_tv", State: "playing", Attributes: map[string]any{"is_volume_muted": false, "volume_level": 0.4}})
	tr.setResult("movie dialog", nil)
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 5, "confidence": "confident", "pcm16_b64": probeB64}))
	if y := readWSMsgOfType(t, ws, "wake_yield"); y["reason"] != "stage2_rejected" {
		t.Fatalf("expected stage2_rejected while TV playing, got %+v", y)
	}
	tr.setResult("", errors.New("temporary failure"))
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 6, "confidence": "confident", "pcm16_b64": probeB64}))
	if m := readWSMsgOfType(t, ws, "wake_grant", "wake_yield"); m["type"] != "wake_grant" {
		t.Fatalf("expected fail-open wake_grant, got %+v", m)
	}
	must(t, ws.WriteJSON(map[string]any{"type": "turn_cancel", "reason": "done"}))

	// 7. A lightweight claim fetches a probe before granting if the TV is still playing.
	tr.setResult("Hey, Agent!", nil)
	beforeCalls = tr.calls.Load()
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 7, "confidence": "confident"}))
	p := readWSMsgOfType(t, ws, "wake_need_probe", "wake_grant", "wake_yield")
	if p["type"] != "wake_need_probe" || p["claim_id"] != float64(7) || tr.calls.Load() != beforeCalls {
		t.Fatalf("expected a Stage 2 probe request for claim 7 without transcription, got %+v", p)
	}
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 7, "confidence": "confident", "pcm16_b64": probeB64}))
	g = readWSMsgOfType(t, ws, "wake_grant", "wake_need_probe", "wake_yield")
	if wp := g["wake_probe"]; g["type"] != "wake_grant" || g["claim_id"] != float64(7) || (wp != nil && wp != false) || tr.calls.Load() != beforeCalls+1 {
		t.Fatalf("expected claim 7 granted after verification without another probe, got %+v", g)
	}
	results["probe_request"], results["grant_after_probe"] = p, g

	// 8. A confident node with no snippet can opt out and still be granted.
	beforeCalls = tr.calls.Load()
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 8, "confidence": "confident", "probe_unavailable": true}))
	g = readWSMsgOfType(t, ws, "wake_grant", "wake_need_probe", "wake_yield")
	if g["type"] != "wake_grant" || g["claim_id"] != float64(8) || tr.calls.Load() != beforeCalls {
		t.Fatalf("expected claim 8 granted without Stage 2 transcription, got %+v", g)
	}
	results["grant_without_probe"] = g

	// 9. Art mode active -> skips Stage 2 even if media_player reports "on".
	h.home.SetEntity(homebus.EntityState{EntityID: "media_player.living_tv", State: "on"})
	h.home.SetEntity(homebus.EntityState{EntityID: "switch.living_tv_art_mode", State: "on"})
	beforeCalls = tr.calls.Load()
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 9, "confidence": "confident"}))
	if m := readWSMsgOfType(t, ws, "wake_grant", "wake_need_probe", "wake_yield"); m["type"] != "wake_grant" {
		t.Fatalf("expected wake_grant while art mode on, got %+v", m)
	}
	if tr.calls.Load() != beforeCalls {
		t.Fatalf("expected Stage 2 skipped while art mode switch is on")
	}

	// 10. Candidate matching normalized text -> wake_grant with verified=true; wake_only with silent_ack still closes silently if requested.
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 10, "confidence": "candidate", "pcm16_b64": probeB64}))
	cg := readWSMsgOfType(t, ws, "wake_grant", "wake_yield")
	if cg["type"] != "wake_grant" || cg["verified"] != true {
		t.Fatalf("expected verified wake_grant for matching candidate, got %+v", cg)
	}
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": cg["turn_id"], "wake_only": true, "silent_ack": true}))
	var silentDone map[string]any
	must(t, ws.ReadJSON(&silentDone))
	if silentDone["type"] != "turn_done" || silentDone["continue_conversation"] != false || silentDone["response_text"] != "" {
		t.Fatalf("expected immediate silent turn_done(continue_conversation=false), got %+v", silentDone)
	}
}

func TestDirectWSSilentDismissalAndLocalThinking(t *testing.T) {
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].CooldownMS = 0
			}
			cfg.Hub.Speech.Placeholder.ThinkingGraceMS = 40
			if cfg.Hub.Speech.Placeholder.Phrases == nil {
				cfg.Hub.Speech.Placeholder.Phrases = map[string]string{}
			}
			cfg.Hub.Speech.Placeholder.Phrases["thinking"] = "稍等。"
		},
		rounds: []llm.ScriptedRound{
			{TextDeltas: []string{"[", "[", "SILENT", "]]."}, OutputItems: []llm.ResponseItem{{Type: "message", Role: "assistant", Content: "[[SILENT]]."}}},
			{Delay: 120 * time.Millisecond, TextDeltas: []string{"好的，已打开。"}},
		},
	})
	must(t, h.voice.WarmPlaceholders(h.ctx))
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "zh-CN",
		NodeTokens: map[string]string{sofa: "tok-sofa"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa, "local_cues": []string{"wake_ack", "thinking"}}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	pcm := synthHarmonicPCM16(16000, 160, []float64{300})
	// 1. Dismissal answered by LLM with streamed [[SILENT]] closes silently and releases lease immediately (no playback_ack needed).
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "我刚才是跟别人说话呢。"})
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "confidence": "confident"}))
	g1 := readWSMsgOfType(t, ws, "wake_grant")
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": g1["turn_id"], "local_thinking_played": true}))
	var m1 map[string]any
	must(t, ws.ReadJSON(&m1))
	if m1["type"] != "turn_done" || m1["silent"] != true || m1["continue_conversation"] != false || m1["response_text"] != "" {
		t.Fatalf("expected silent turn_done for [[SILENT]] reply, got %+v", m1)
	}

	// 2. Subsequent wake succeeds immediately without playback_ack, and local_thinking_played suppresses duplicate thinking cue.
	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "帮我打开吧。"})
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 2, "confidence": "confident"}))
	g3 := readWSMsgOfType(t, ws, "wake_grant")
	must(t, ws.WriteMessage(websocket.BinaryMessage, pcm))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": g3["turn_id"], "local_thinking_played": true}))
	var ttsFrames int
	for {
		msg := readWSMsgOfType(t, ws, "local_cue", "audio_frame", "turn_done")
		if msg["type"] == "local_cue" && msg["cue"] == "thinking" {
			t.Fatalf("unexpected duplicate local_cue(thinking) when local_thinking_played=true")
		}
		if msg["type"] == "audio_frame" {
			ttsFrames++
		}
		if msg["type"] == "turn_done" {
			if msg["response_text"] != "好的，已打开。" || ttsFrames == 0 {
				t.Fatalf("expected normal spoken reply for compound utterance, got %+v (ttsFrames=%d)", msg, ttsFrames)
			}
			break
		}
	}
}

func TestDirectWSThinkingPulseOnSlowLLM(t *testing.T) {
	h := newTestHub(t, hubOptions{
		rounds: []llm.ScriptedRound{{
			Delay:      115 * time.Millisecond,
			TextDeltas: []string{"It is sunny today."},
		}},
	})
	h.brain.SetThinkingPulse(30*time.Millisecond, 40*time.Millisecond)
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "en-US",
		NodeTokens: map[string]string{sofa: "tok-sofa"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa, "local_cues": []string{"thinking", "thinking_pulse"}}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	h.voice.SetBehavior(speech.FakeBehavior{Transcript: "Check the weather."})
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "confidence": "confident"}))
	g := readWSMsgOfType(t, ws, "wake_grant")
	must(t, ws.WriteMessage(websocket.BinaryMessage, make([]byte, 3200)))
	must(t, ws.WriteJSON(map[string]any{"type": "audio_end", "turn_id": g["turn_id"], "local_thinking_played": true}))

	pulses := 0
	var done map[string]any
	for {
		var m map[string]any
		must(t, ws.ReadJSON(&m))
		if m["type"] == "local_cue" && m["cue"] == "thinking_pulse" {
			pulses++
		}
		if m["type"] == "local_cue" && m["cue"] == "thinking" {
			t.Fatalf("unexpected duplicate thinking cue when local_thinking_played=true")
		}
		if m["type"] == "turn_done" {
			done = m
			break
		}
	}
	if pulses < 2 {
		t.Fatalf("expected at least 2 thinking_pulse cues during slow LLM wait, got %d", pulses)
	}
	if done["response_text"] != "It is sunny today." {
		t.Fatalf("unexpected turn_done: %+v", done)
	}
}

func TestDirectWSFreshWakeBargeInSkipsCooldown(t *testing.T) {
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			for i := range cfg.Nodes.AcousticGroups {
				cfg.Nodes.AcousticGroups[i].CooldownMS = 5000
			}
		},
	})
	srv := nodelink.NewServer(nodelink.Deps{
		Nodes: h.nodes, Identity: h.identity, Brain: h.brain, Speech: h.voice, Language: "en-US",
		NodeTokens: map[string]string{sofa: "tok-sofa"},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ws, _, err := dialDirectWS(t, ts.URL, sofa, "tok-sofa")
	must(t, err)
	defer ws.Close()
	must(t, ws.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	_ = readWSMsgOfType(t, ws, "hello_ack")

	// Start a turn, then barge in with turn_cancel(reason="fresh_wake") + immediate wake_claim.
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 1, "confidence": "confident"}))
	g1 := readWSMsgOfType(t, ws, "wake_grant")
	must(t, ws.WriteJSON(map[string]any{
		"type": "turn_cancel", "turn_id": g1["turn_id"], "lease_id": g1["lease_id"], "reason": "fresh_wake",
	}))
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 2, "confidence": "confident"}))
	g2 := readWSMsgOfType(t, ws, "wake_grant", "wake_yield", "error")
	if g2["type"] != "wake_grant" || uint64(g2["claim_id"].(float64)) != 2 {
		t.Fatalf("expected barge-in wake_grant for claim 2, got %+v", g2)
	}

	// Normal manual cancel still enforces the 5 s cooldown.
	must(t, ws.WriteJSON(map[string]any{
		"type": "turn_cancel", "turn_id": g2["turn_id"], "lease_id": g2["lease_id"], "reason": "center_button_cancel",
	}))
	must(t, ws.WriteJSON(map[string]any{"type": "wake_claim", "node_id": sofa, "claim_id": 3, "confidence": "confident"}))
	y := readWSMsgOfType(t, ws, "wake_yield")
	if uint64(y["claim_id"].(float64)) != 3 {
		t.Fatalf("expected cooldown wake_yield for claim 3, got %+v", y)
	}
}
