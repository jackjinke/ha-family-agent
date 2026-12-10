package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/direct_ws"
)

func generateTestPKI(t *testing.T, dir string) (caCertPath, serverCertPath, serverKeyPath, clientCertPath, clientKeyPath string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test LAN Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	must(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	must(t, err)

	writePEM := func(name, typ string, der []byte) string {
		p := filepath.Join(dir, name)
		must(t, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600))
		return p
	}
	caCertPath = writePEM("ca.crt", "CERTIFICATE", caDER)

	srvKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must(t, err)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "family-agent.local"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost", "family-agent.local"},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	must(t, err)
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	must(t, err)
	serverCertPath = writePEM("server.crt", "CERTIFICATE", srvDER)
	serverKeyPath = writePEM("server.key", "EC PRIVATE KEY", srvKeyDER)

	cliKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must(t, err)
	cliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: sofa},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, &cliKey.PublicKey, caKey)
	must(t, err)
	cliKeyDER, err := x509.MarshalECPrivateKey(cliKey)
	must(t, err)
	clientCertPath = writePEM("client.crt", "CERTIFICATE", cliDER)
	clientKeyPath = writePEM("client.key", "EC PRIVATE KEY", cliKeyDER)
	return
}

func TestDirectWSTLSPinnedCAAndMTLSClientCertAuth(t *testing.T) {
	results := writeArtifact(t, "direct_ws TLS 1.2+ CA verification, rogue CA rejection, mTLS CN binding, and require_mtls enforcement", map[string]any{})

	h := newTestHub(t, hubOptions{})
	caPath, srvCert, srvKey, cliCert, cliKey := generateTestPKI(t, t.TempDir())
	rogueCAPath, _, _, _, _ := generateTestPKI(t, t.TempDir())

	dws := direct_ws.NewServer(direct_ws.Deps{
		Nodes:       h.nodes,
		Identity:    h.identity,
		Brain:       h.brain,
		Speech:      h.voice,
		Language:    "zh-CN",
		NodeTokens:  map[string]string{sofa: "tok-sofa"},
		RequireMTLS: true,
	})
	tlsCfg, err := direct_ws.LoadTLSConfig(srvCert, srvKey, caPath)
	must(t, err)
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	srv := &http.Server{Handler: dws.Handler()}
	go func() { _ = srv.Serve(tls.NewListener(rawLn, tlsCfg)) }()
	t.Cleanup(func() { _ = srv.Close() })
	wssURL := "wss://" + rawLn.Addr().String() + "/ws/node"

	caPEM, err := os.ReadFile(caPath)
	must(t, err)
	goodPool := x509.NewCertPool()
	goodPool.AppendCertsFromPEM(caPEM)

	roguePEM, err := os.ReadFile(rogueCAPath)
	must(t, err)
	roguePool := x509.NewCertPool()
	roguePool.AppendCertsFromPEM(roguePEM)

	// 1. Rogue CA fails TLS handshake.
	rogueDialer := &websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: roguePool, MinVersion: tls.VersionTLS12}}
	if _, _, err := rogueDialer.Dial(wssURL, nil); err == nil {
		t.Fatalf("expected WSS dial with mismatched CA to fail TLS handshake")
	}

	// 1b. Legacy P-256-only KEX client is rejected by hardened CurvePreferences.
	p256Dialer := &websocket.Dialer{TLSClientConfig: &tls.Config{
		RootCAs:          goodPool,
		MinVersion:       tls.VersionTLS12,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
	}}
	if _, _, err := p256Dialer.Dial(wssURL, nil); err == nil {
		t.Fatalf("expected WSS dial restricted to P-256 KEX to fail TLS handshake")
	}

	// 2. Token-only client is rejected when require_mtls=true.
	tokDialer := &websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: goodPool, MinVersion: tls.VersionTLS12}}
	hdr := http.Header{"Authorization": []string{"Bearer tok-sofa"}}
	if _, resp, err := tokDialer.Dial(wssURL+"?node_id="+sofa, hdr); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for token-only client under require_mtls=true, got err=%v resp=%v", err, resp)
	}

	// 3. Verified mTLS client cert (CN == sofa) connects without token and fails cross-node query mismatch!
	cliPair, err := tls.LoadX509KeyPair(cliCert, cliKey)
	must(t, err)
	mtlsDialer := &websocket.Dialer{TLSClientConfig: &tls.Config{
		RootCAs:      goodPool,
		Certificates: []tls.Certificate{cliPair},
		MinVersion:   tls.VersionTLS12,
	}}
	if _, resp, err := mtlsDialer.Dial(wssURL+"?node_id="+dining, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when mTLS CN=%s requests node_id=%s, got err=%v resp=%v", sofa, dining, err, resp)
	}
	conn, _, err := mtlsDialer.Dial(wssURL, nil)
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	must(t, conn.WriteJSON(map[string]any{"type": "hello", "node_id": sofa}))
	ack := readWSMsgOfType(t, conn, "hello_ack")
	if ack["node_id"] != sofa {
		t.Fatalf("expected hello_ack for %q via mTLS CN, got %+v", sofa, ack)
	}
	results["rogue_ca_rejected"] = true
	results["require_mtls_enforced"] = true
	results["mtls_cn_hello_ack"] = ack
}

func TestStreamingWSSpeechProviderAndPlaceholderCache(t *testing.T) {
	results := writeArtifact(t, "streaming_ws speech adapter ASR, TTS, partial-disconnect rejection, ctx cancel, and local WAV placeholder cache", map[string]any{})

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var ttsHits atomic.Int32
	var dropAfterPartial, dropTTSBeforeDone, hangASR atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ws-speech-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		switch r.URL.Path {
		case "/asr":
			for {
				mt, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if mt == websocket.BinaryMessage {
					continue
				}
				var msg map[string]any
				_ = json.Unmarshal(data, &msg)
				if msg["type"] == "end" {
					if hangASR.Load() {
						time.Sleep(5 * time.Second)
						return
					}
					if dropAfterPartial.Load() {
						_ = conn.WriteJSON(map[string]any{"type": "partial", "text": "打开"})
						return
					}
					_ = conn.WriteJSON(map[string]any{"type": "final", "text": "打开客厅灯"})
					return
				}
			}
		case "/tts":
			ttsHits.Add(1)
			_, _, _ = conn.ReadMessage()
			pcm := synthHarmonicPCM16(16000, 120, []float64{440})
			wav := speech.WrapPCM16AsWAV(pcm, 16000)
			_ = conn.WriteMessage(websocket.BinaryMessage, wav[:len(wav)/2])
			if dropTTSBeforeDone.Load() {
				return
			}
			_ = conn.WriteMessage(websocket.BinaryMessage, wav[len(wav)/2:])
			_ = conn.WriteJSON(map[string]any{"type": "done"})
		}
	}))
	t.Cleanup(srv.Close)

	cacheDir := filepath.Join(t.TempDir(), "placeholders")
	sp := speech.NewStreamingWSProvider(config.SpeechConfig{
		Adapter:  "streaming_ws",
		BaseURL:  srv.URL,
		STTModel: "stream-asr-v1",
		TTSModel: "stream-tts-v1",
		TTSVoice: "default",
		Placeholder: config.PlaceholderConfig{
			Phrases: map[string]string{"checking_info": "好的，我查一下。"},
		},
	}, "ws-speech-key", cacheDir, nil)

	must(t, sp.WarmPlaceholders(t.Context()))
	if got := ttsHits.Load(); got != 1 {
		t.Fatalf("expected 1 TTS call during placeholder warm, got %d", got)
	}
	cachedWAV, wasCached, err := sp.SynthesizeWithCacheStatus(t.Context(), "好的，我查一下。", "normal")
	must(t, err)
	if !wasCached || !speech.IsWAV(cachedWAV) || ttsHits.Load() != 1 {
		t.Fatalf("expected placeholder cache hit without remote TTS call: cached=%v hits=%d", wasCached, ttsHits.Load())
	}

	freshWAV, wasCached, err := sp.SynthesizeWithCacheStatus(t.Context(), "客厅灯已打开。", "normal")
	must(t, err)
	if wasCached || !speech.IsWAV(freshWAV) || ttsHits.Load() != 2 {
		t.Fatalf("expected remote streaming TTS for non-placeholder text: cached=%v hits=%d", wasCached, ttsHits.Load())
	}

	transcript, err := sp.Transcribe(t.Context(), synthHarmonicPCM16(16000, 250, []float64{300}), "zh-CN")
	must(t, err)
	if transcript != "打开客厅灯" {
		t.Fatalf("unexpected streaming ASR transcript: %q", transcript)
	}

	dropAfterPartial.Store(true)
	if txt, err := sp.Transcribe(t.Context(), synthHarmonicPCM16(16000, 250, []float64{300}), "zh-CN"); err == nil {
		t.Fatalf("expected error when ASR drops after partial without final, got %q", txt)
	}
	dropAfterPartial.Store(false)

	dropTTSBeforeDone.Store(true)
	if _, err := sp.Synthesize(t.Context(), "截断音频测试", "normal"); err == nil {
		t.Fatalf("expected error when TTS drops before done event")
	}
	dropTTSBeforeDone.Store(false)

	hangASR.Store(true)
	cancelCtx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if _, err := sp.Transcribe(cancelCtx, synthHarmonicPCM16(16000, 250, []float64{300}), "zh-CN"); err == nil {
		t.Fatalf("expected context cancellation error on hanging ASR")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected prompt cancellation of established ASR socket, took %v", elapsed)
	}
	hangASR.Store(false)

	results["asr_transcript"] = transcript
	results["placeholder_cache_hit"] = true
	results["partial_drop_rejected"] = true
	results["ctx_cancel_prompt"] = true
}

func TestHAGuardAllowedEntitiesBlocksUnlistedExposedEntities(t *testing.T) {
	results := writeArtifact(t, "DomainRuleConfig.AllowedEntities blocks exposed entities outside explicit allowlist", map[string]any{})
	h := newTestHub(t, hubOptions{
		configure: func(cfg *config.Bundle) {
			cfg.HAPolicy.DomainRules["switch"] = config.DomainRuleConfig{
				AllowedServices: []string{"turn_on", "turn_off"},
				AllowedEntities: []string{"switch.living_purifier_power"},
			}
		},
	})
	h.home.SetEntity(homebus.EntityState{EntityID: "switch.living_purifier_power", State: "off", AreaID: "living_room"}, true)
	h.home.SetEntity(homebus.EntityState{EntityID: "switch.wall_relay_kitchen", State: "on", AreaID: "kitchen"}, true)

	allowedRes, allowedCalls, _ := h.executeAudited(t, sofa, adult, tools.ToolCall{
		CallID: "allow-sw", Name: "ha_call_service",
		Arguments: json.RawMessage(`{"domain":"switch","service":"turn_on","entity_ids":["switch.living_purifier_power"]}`),
	})
	if allowedRes.Denied || len(allowedCalls) != 1 {
		t.Fatalf("expected allowlisted switch to succeed, got res=%+v calls=%+v", allowedRes, allowedCalls)
	}

	deniedRes, deniedCalls, _ := h.executeAudited(t, sofa, adult, tools.ToolCall{
		CallID: "deny-sw", Name: "ha_call_service",
		Arguments: json.RawMessage(`{"domain":"switch","service":"turn_off","entity_ids":["switch.wall_relay_kitchen"]}`),
	})
	if !deniedRes.Denied || deniedRes.RuleID != "deny.entity_not_allowlisted" || len(deniedCalls) != 0 {
		t.Fatalf("expected unlisted exposed switch to be denied with deny.entity_not_allowlisted, got res=%+v calls=%+v", deniedRes, deniedCalls)
	}
	results["allow_rule"] = allowedRes.RuleID
	results["deny_rule"] = deniedRes.RuleID
}
