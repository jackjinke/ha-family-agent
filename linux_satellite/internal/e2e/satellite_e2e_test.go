package e2e

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/config"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/hardware"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/nodelink"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/playback"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/wake"
)

func synthSineInt16(n int, freq float64, amp int16) []int16 {
	out := make([]int16, n)
	for i := range n {
		out[i] = int16(float64(amp) * math.Sin(2*math.Pi*freq*float64(i)/16000.0))
	}
	return out
}

func int16SliceToBytes(s []int16) []byte {
	b := make([]byte, len(s)*2)
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[2*i:2*i+2], uint16(v))
	}
	return b
}

type fakeSonosServer struct {
	infoSrv *httptest.Server
	apiSrv  *httptest.Server

	mu            sync.Mutex
	posts         int
	deletes       []string
	ducks         int
	unducks       int
	streamedWAVs  [][]byte
	holdFetchCh   chan struct{}
	clipFetchedCh chan string
}

func newFakeSonosServer(t *testing.T) *fakeSonosServer {
	t.Helper()
	f := &fakeSonosServer{
		clipFetchedCh: make(chan string, 16),
	}
	f.infoSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/info" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"playerId": "RINCON_TESTBEAM01400",
		})
	}))
	f.apiSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("X-Sonos-Api-Key"))
		if key == "" || strings.ContainsAny(key, " \t\r\n") {
			http.Error(w, "Invalid api key", http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/players/RINCON_TESTBEAM01400/audioClip":
			var req struct {
				AppID     string `json:"appId"`
				ClipType  string `json:"clipType"`
				Priority  string `json:"priority"`
				StreamURL string `json:"streamUrl"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AppID == "" || req.StreamURL == "" {
				http.Error(w, "bad clip request", http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.posts++
			clipID := "clip-uuid-" + string(rune('0'+f.posts))
			hold := f.holdFetchCh
			f.mu.Unlock()

			// Simulate anacapad asynchronously fetching the loopback chunked WAV stream.
			go func(streamURL, id string) {
				if hold != nil {
					<-hold
				}
				resp, err := http.Get(streamURL) //nolint:gosec
				if err != nil {
					return
				}
				defer func() { _ = resp.Body.Close() }()
				data, _ := io.ReadAll(resp.Body)
				f.mu.Lock()
				f.streamedWAVs = append(f.streamedWAVs, data)
				f.mu.Unlock()
				f.clipFetchedCh <- id
			}(req.StreamURL, clipID)

			_ = json.NewEncoder(w).Encode(map[string]any{
				"_objectType": "audioClip",
				"id":          clipID,
				"status":      "INACTIVE",
				"clipType":    req.ClipType,
				"priority":    req.Priority,
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/players/RINCON_TESTBEAM01400/audioClip/"):
			clipID := strings.TrimPrefix(r.URL.Path, "/api/v1/players/RINCON_TESTBEAM01400/audioClip/")
			f.mu.Lock()
			f.deletes = append(f.deletes, clipID)
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/playerVolume/duck"):
			f.mu.Lock()
			f.ducks++
			f.mu.Unlock()
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/playerVolume/unduck"):
			f.mu.Lock()
			f.unducks++
			f.mu.Unlock()
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		f.infoSrv.Close()
		f.apiSrv.Close()
	})
	return f
}

func TestSatelliteFullTurnStreamingAudioClipAndBargeIn(t *testing.T) {
	sonos := newFakeSonosServer(t)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	type wsEv struct {
		msgType int
		data    []byte
	}
	hubIn := make(chan wsEv, 256)
	var hubWS *websocket.Conn
	var hubMu sync.Mutex

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		hubMu.Lock()
		hubWS = ws
		hubMu.Unlock()
		defer func() { _ = ws.Close() }()
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			hubIn <- wsEv{msgType: mt, data: data}
		}
	}))
	defer hubSrv.Close()

	sendHub := func(v map[string]any) {
		t.Helper()
		hubMu.Lock()
		ws := hubWS
		hubMu.Unlock()
		if err := ws.WriteJSON(v); err != nil {
			t.Fatalf("hub write JSON: %v", err)
		}
	}
	readHubJSON := func(wantType string) map[string]any {
		t.Helper()
		deadline := time.After(4 * time.Second)
		for {
			select {
			case ev := <-hubIn:
				if ev.msgType != websocket.TextMessage {
					continue
				}
				var m map[string]any
				if err := json.Unmarshal(ev.data, &m); err != nil {
					t.Fatalf("unmarshal hub json: %v", err)
				}
				if typ, _ := m["type"].(string); typ == wantType {
					return m
				}
			case <-deadline:
				t.Fatalf("timed out waiting for hub message type %q", wantType)
			}
		}
	}

	sink, err := playback.NewSonosAudioClipSink(playback.SonosAudioClipConfig{
		InfoURL:          sonos.infoSrv.URL + "/info",
		APIBaseURL:       sonos.apiSrv.URL + "/api/v1",
		APIKey:           "test-key",
		AppID:            "org.ha_family_agent.test",
		StreamBindAddr:   "127.0.0.1:0",
		StreamPublicHost: "127.0.0.1",
		TTSGain:          1.0,
		CueGain:          1.0,
	})
	if err != nil {
		t.Fatalf("NewSonosAudioClipSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	fullDuplex := true
	wakeProbe := true
	cfg := config.Config{
		Node: config.NodeConfig{
			NodeID:          "sat-sonos-beam-test",
			Board:           "sonos-beam-gen2",
			FirmwareVersion: "0.1.0-linux.1",
			Language:        "zh-CN",
			FullDuplex:      &fullDuplex,
		},
		Hub: config.HubConfig{
			URL: "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/ws/node",
		},
		Wake: config.WakeConfig{
			Phrase:    "Hey Agent",
			WakeProbe: &wakeProbe,
		},
		Audio: config.AudioConfig{SNROffsetDB: 0},
		Playback: config.PlaybackConfig{
			CuePriority:       "HIGH",
			TTSPriority:       "HIGH",
			AnnouncePriority:  "HIGH",
			DuckDuringCapture: true,
		},
	}

	ledRec := &recordingLEDSink{}
	client, err := nodelink.NewClient(cfg, sink, ledRec)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// 1. Handshake
	hello := readHubJSON("hello")
	if hello["node_id"] != "sat-sonos-beam-test" {
		t.Fatalf("unexpected hello node_id: %v", hello["node_id"])
	}
	sendHub(map[string]any{"type": "hello_ack", "node_id": "sat-sonos-beam-test", "group_id": "g1", "generation": 1})
	time.Sleep(40 * time.Millisecond)

	// 2. Feed quiet noise floor on AEC-only SNR rail, then loud voice burst so SNR is distinct.
	quiet := synthSineInt16(320, 400, 12)
	for range 30 {
		client.FeedAudio([][]int16{quiet, quiet, quiet}, quiet, false)
	}
	speech := synthSineInt16(320, 600, 5000)
	for range 10 {
		client.FeedAudio([][]int16{quiet, speech, quiet}, speech, false)
	}

	// 3. Trigger wake on beam 1 (second MCWF stream)
	if !client.OnWake(wake.Event{BeamIndex: 1, Probability: 252, Cutoff: 250}) {
		t.Fatal("OnWake returned false")
	}
	claim := readHubJSON("wake_claim")
	if snr, _ := claim["snr_db"].(float64); snr < 15.0 {
		t.Fatalf("expected high AEC-only SNR >= 15 dB, got %.2f", snr)
	}
	claimID := uint32(claim["claim_id"].(float64))

	// 4. Grant wake + request wake_probe
	sendHub(map[string]any{
		"type":           "wake_grant",
		"node_id":        "sat-sonos-beam-test",
		"group_id":       "g1",
		"claim_id":       claimID,
		"lease_id":       "lease-1",
		"generation":     2,
		"ttl_ms":         30000,
		"turn_id":        "turn-1",
		"vad_silence_ms": 500,
		"wake_probe":     true,
	})
	probe := readHubJSON("wake_probe")
	if b64, _ := probe["pcm16_b64"].(string); len(b64) < 100 {
		t.Fatalf("expected non-empty pre-wake probe, got len=%d", len(b64))
	}

	// 5. Feed spoken command on beam 1, then silence to trigger CommandVad END -> audio_end.
	for range 15 {
		client.FeedAudio([][]int16{quiet, speech, quiet}, speech, false)
	}
	for range 40 {
		client.FeedAudio([][]int16{quiet, quiet, quiet}, quiet, false)
	}
	audioEnd := readHubJSON("audio_end")
	if audioEnd["turn_id"] != "turn-1" {
		t.Fatalf("unexpected audio_end turn_id: %v", audioEnd["turn_id"])
	}

	// 6. Stream 2 TTS audio_frame chunks and verify chunked WAV delivery over AudioClip.
	ttsPCM := int16SliceToBytes(synthSineInt16(3200, 440, 8000)) // 200ms per chunk
	ttsWAV := playback.WrapFixedWAV(ttsPCM)
	for idx := range 2 {
		sendHub(map[string]any{
			"type":        "audio_frame",
			"turn_id":     "turn-1",
			"generation":  2,
			"kind":        "tts",
			"format":      "wav",
			"sample_rate": 16000,
			"chunk_index": idx,
			"final_chunk": idx == 1,
			"audio_b64":   base64.StdEncoding.EncodeToString(ttsWAV),
		})
	}
	sendHub(map[string]any{
		"type":                  "turn_done",
		"turn_id":               "turn-1",
		"hub_conversation_id":   "conv-1",
		"generation":            2,
		"continue_conversation": true,
		"response_text":         "Done.",
	})

	ack := readHubJSON("playback_ack")
	if ack["status"] != "confirmed_completed" {
		t.Fatalf("expected playback_ack confirmed_completed, got %v", ack["status"])
	}
	fu := readHubJSON("follow_up_start")
	if fu["hub_conversation_id"] != "conv-1" {
		t.Fatalf("unexpected follow_up_start conv: %v", fu["hub_conversation_id"])
	}

	sonos.mu.Lock()
	if len(sonos.streamedWAVs) != 1 {
		t.Fatalf("expected 1 streamed WAV clip, got %d", len(sonos.streamedWAVs))
	}
	wav := sonos.streamedWAVs[0]
	sonos.mu.Unlock()
	if len(wav) != 44+2*len(ttsPCM) || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Fatalf("unexpected streamed chunked WAV len=%d", len(wav))
	}

	// 7. Test full-duplex barge-in: send follow_up_ack, then TTS stream, then fresh_wake mid-stream -> DELETE clip.
	sendHub(map[string]any{
		"type":                "follow_up_ack",
		"turn_id":             "turn-2",
		"hub_conversation_id": "conv-1",
		"lease_id":            "lease-1",
		"generation":          2,
		"ttl_ms":              30000,
		"vad_silence_ms":      500,
	})
	time.Sleep(30 * time.Millisecond)
	for range 12 {
		client.FeedAudio([][]int16{quiet, speech, quiet}, speech, false)
	}
	for range 35 {
		client.FeedAudio([][]int16{quiet, quiet, quiet}, quiet, false)
	}
	_ = readHubJSON("audio_end")

	sendHub(map[string]any{
		"type":        "audio_frame",
		"turn_id":     "turn-2",
		"generation":  2,
		"kind":        "tts",
		"format":      "wav",
		"sample_rate": 16000,
		"chunk_index": 0,
		"final_chunk": false,
		"audio_b64":   base64.StdEncoding.EncodeToString(ttsWAV),
	})
	time.Sleep(80 * time.Millisecond)

	// Quiet-room wake during PROCESSING (no speech since audio_end) must be rejected.
	if client.OnWake(wake.Event{BeamIndex: 0, Probability: 254, Cutoff: 250}) {
		t.Fatal("expected quiet-room barge-in OnWake to be rejected")
	}

	// Feed spoken wake audio during TTS playback; candidate wakes must still NOT barge in.
	for range 6 {
		client.FeedAudio([][]int16{speech, quiet, quiet}, speech, false)
	}
	if client.OnWake(wake.Event{BeamIndex: 0, Probability: 180, Cutoff: 145, Candidate: true}) {
		t.Fatal("expected candidate barge-in OnWake to be rejected")
	}

	// Confident spoken barge-in while turn-2 is still streaming TTS (turn_done not sent yet).
	if !client.OnWake(wake.Event{BeamIndex: 0, Probability: 254, Cutoff: 250}) {
		t.Fatal("expected barge-in OnWake to succeed during PROCESSING")
	}
	cancelMsg := readHubJSON("turn_cancel")
	if cancelMsg["reason"] != "fresh_wake" {
		t.Fatalf("expected fresh_wake cancel reason, got %v", cancelMsg["reason"])
	}
	_ = readHubJSON("wake_claim")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sonos.mu.Lock()
		nDel := len(sonos.deletes)
		sonos.mu.Unlock()
		if nDel > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sonos.mu.Lock()
	if len(sonos.deletes) == 0 {
		t.Fatal("expected DELETE /audioClip/{id} on barge-in cancel")
	}
	sonos.mu.Unlock()

	for _, want := range []hardware.LEDState{
		hardware.LEDOffline, hardware.LEDIdle, hardware.LEDListening, hardware.LEDThinking, hardware.LEDResponding,
	} {
		if !ledRec.seen(want) {
			t.Fatalf("expected LED state %s during turn lifecycle, got %v", want, ledRec.snapshot())
		}
	}
	for _, st := range []hardware.LEDState{
		hardware.LEDIdle, hardware.LEDListening, hardware.LEDThinking, hardware.LEDResponding,
		hardware.LEDWarn, hardware.LEDMuted, hardware.LEDOffline,
	} {
		p := hardware.SonosPatternForState(st, "off")
		if len(p.Steps) == 0 || len(p.Steps) > 8 {
			t.Fatalf("invalid Sonos LED pattern for %s: %d steps", st, len(p.Steps))
		}
	}
}

type recordingLEDSink struct {
	mu     sync.Mutex
	states []hardware.LEDState
}

func (r *recordingLEDSink) SetState(s hardware.LEDState) {
	r.mu.Lock()
	r.states = append(r.states, s)
	r.mu.Unlock()
}

func (r *recordingLEDSink) Close() error { return nil }

func (r *recordingLEDSink) seen(want hardware.LEDState) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.states {
		if s == want {
			return true
		}
	}
	return false
}

func (r *recordingLEDSink) snapshot() []hardware.LEDState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hardware.LEDState(nil), r.states...)
}

func TestAnnounceVolumeScalingAndALSAConfig(t *testing.T) {
	// Verify Sonos ALSA dual-capture config preserves required header and disables CM0 lock.
	alsaCfg := hardware.DefaultSonosBeamALSAConfig("family_agent_ref")
	if !strings.HasPrefix(alsaCfg, "</usr/share/alsa/alsa.conf>") ||
		!strings.Contains(alsaCfg, `slave.pcm "hw:0,5"`) ||
		!strings.Contains(alsaCfg, "CM0_Bypass_Switch") ||
		!strings.Contains(alsaCfg, "lock false") {
		t.Fatalf("unexpected Sonos ALSA config:\n%s", alsaCfg)
	}

	// Verify 25% quiet-hours scaling on PCM16 samples.
	src := int16SliceToBytes([]int16{10000, -10000, 4000, -4000})
	scaled := playback.ScalePCM16(nil, src, 0.25)
	for i, want := range []int16{2500, -2500, 1000, -1000} {
		got := int16(binary.LittleEndian.Uint16(scaled[2*i : 2*i+2]))
		if got != want {
			t.Fatalf("sample %d: got %d, want %d", i, got, want)
		}
	}
}

func TestRelativeVADPeakDropAndFollowUpWait(t *testing.T) {
	// Simulate a quiet-mic device (like Sonos Beam: digital-zero -85 dBFS floor, soft -52 dBFS speech)
	// AND verify peak-relative drop ends capture promptly even when room tail sits at -56 dBFS.
	obs := nodelink.NewAudioObserver(0)
	zeroFrame := make([]byte, nodelink.WindowBytes)
	for range 80 {
		obs.ObserveVoice(zeroFrame, true)
	}
	// Soft speech (~ -48 dBFS) must trigger HasRecentVoice even well below old -58 dBFS cutoff.
	softSpeech := int16SliceToBytes(synthSineInt16(nodelink.WindowSamples, 600, 180))
	for range 5 {
		obs.ObserveVoice(softSpeech, true)
	}
	if !obs.HasRecentVoice(false) {
		t.Fatal("expected soft -48 dBFS speech over quiet floor to pass HasRecentVoice")
	}

	// Custom follow_up_wait_ms=2000 (100 windows) must yield VADNoSpeech right at ~2.0s instead of 7.5s.
	obs.StartCapture(true, false, 1100, 2000)
	endedAt := 0
	for w := 1; w <= 150; w++ {
		if obs.ObserveVoice(zeroFrame, true) == nodelink.VADNoSpeech {
			endedAt = w
			break
		}
	}
	if endedAt != 100 {
		t.Fatalf("expected follow_up_wait_ms=2000 to emit VADNoSpeech at window 100, got %d", endedAt)
	}
}
