package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
)

const (
	wsAudioChunkBytes         = 3200 // 100 ms of 16 kHz mono PCM16.
	defaultStreamingWSTimeout = 30 * time.Second
)

// StreamingWSProvider implements Provider over streaming WebSocket ASR/TTS endpoints
// while retaining the shared local WAV placeholder cache.
type StreamingWSProvider struct {
	baseURL  string
	apiKey   string
	sttModel string
	ttsModel string
	ttsVoice string
	cacheDir string
	dialer   *websocket.Dialer
	cache    placeholderCache
}

var _ Provider = (*StreamingWSProvider)(nil)

// NewStreamingWSProvider creates a streaming WebSocket speech adapter with optional disk placeholder cache.
func NewStreamingWSProvider(cfg config.SpeechConfig, apiKey, cacheDir string, dialer *websocket.Dialer) *StreamingWSProvider {
	if dialer == nil {
		dialer = &websocket.Dialer{
			Proxy:            http.ProxyFromEnvironment,
			HandshakeTimeout: 10 * time.Second,
		}
	}
	return &StreamingWSProvider{
		baseURL:  strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		apiKey:   apiKey,
		sttModel: cfg.STTModel,
		ttsModel: cfg.TTSModel,
		ttsVoice: cfg.TTSVoice,
		cacheDir: strings.TrimSpace(cacheDir),
		dialer:   dialer,
		cache:    newPlaceholderCache(cfg.Placeholder.Phrases),
	}
}

func (p *StreamingWSProvider) Transcribe(ctx context.Context, audioPCM16 []byte, language string) (string, error) {
	if len(audioPCM16) == 0 {
		return "", errors.New("empty audio input")
	}
	wsURL, err := p.endpointURL("/asr")
	if err != nil {
		return "", err
	}
	conn, _, err := p.dialer.DialContext(ctx, wsURL, p.authHeaders())
	if err != nil {
		return "", fmt.Errorf("dial streaming ASR %q: %w", wsURL, err)
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(defaultStreamingWSTimeout)
	}
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)
	startMsg := map[string]any{
		"type":        "start",
		"model":       p.sttModel,
		"language":    language,
		"sample_rate": speechSampleRate,
		"encoding":    "pcm16",
	}
	if err := conn.WriteJSON(startMsg); err != nil {
		return "", fmt.Errorf("send ASR start: %w", err)
	}
	pcm := audioPCM16
	if IsWAV(pcm) {
		var stripErr error
		pcm, stripErr = StripWAVHeader(pcm)
		if stripErr != nil {
			return "", fmt.Errorf("strip WAV header for streaming ASR: %w", stripErr)
		}
	}
	for off := 0; off < len(pcm); off += wsAudioChunkBytes {
		end := min(len(pcm), off+wsAudioChunkBytes)
		if err := conn.WriteMessage(websocket.BinaryMessage, pcm[off:end]); err != nil {
			return "", fmt.Errorf("stream ASR audio chunk: %w", err)
		}
	}
	if err := conn.WriteJSON(map[string]any{"type": "end"}); err != nil {
		return "", fmt.Errorf("send ASR end: %w", err)
	}

	var transcript string
	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("read ASR response before final event: %w", err)
		}
		var evt struct {
			Type  string `json:"type"`
			Text  string `json:"text"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(payload, &evt); err != nil {
			continue
		}
		switch evt.Type {
		case "partial":
			if strings.TrimSpace(evt.Text) != "" {
				transcript = evt.Text
			}
		case "final":
			if strings.TrimSpace(evt.Text) != "" {
				transcript = evt.Text
			}
			return strings.TrimSpace(transcript), nil
		case "error":
			return "", fmt.Errorf("streaming ASR error: %s", evt.Error)
		}
	}
}

func (p *StreamingWSProvider) Synthesize(ctx context.Context, text string, pace string) ([]byte, error) {
	wav, _, err := p.SynthesizeWithCacheStatus(ctx, text, pace)
	return wav, err
}

func (p *StreamingWSProvider) SynthesizeWithCacheStatus(ctx context.Context, text string, pace string) ([]byte, bool, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, false, errors.New("empty synthesis text")
	}
	if cached, ok := p.cache.audioForText(trimmed); ok {
		return cached, true, nil
	}
	wav, err := p.synthesizeRemote(ctx, trimmed, pace)
	if err != nil {
		return nil, false, err
	}
	return wav, false, nil
}

func (p *StreamingWSProvider) synthesizeRemote(ctx context.Context, text, pace string) ([]byte, error) {
	wsURL, err := p.endpointURL("/tts")
	if err != nil {
		return nil, err
	}
	conn, _, err := p.dialer.DialContext(ctx, wsURL, p.authHeaders())
	if err != nil {
		return nil, fmt.Errorf("dial streaming TTS %q: %w", wsURL, err)
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(defaultStreamingWSTimeout)
	}
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)
	reqMsg := map[string]any{
		"type":        "synthesize",
		"model":       p.ttsModel,
		"voice":       p.ttsVoice,
		"text":        text,
		"pace":        pace,
		"format":      "wav",
		"sample_rate": speechSampleRate,
	}
	if err := conn.WriteJSON(reqMsg); err != nil {
		return nil, fmt.Errorf("send TTS request: %w", err)
	}

	var buf bytes.Buffer
	completed := false
	for {
		msgType, payload, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("read TTS stream before done event: %w", err)
		}
		if msgType == websocket.BinaryMessage {
			buf.Write(payload)
			continue
		}
		var evt struct {
			Type  string `json:"type"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(payload, &evt); err != nil {
			continue
		}
		if evt.Type == "error" {
			return nil, fmt.Errorf("streaming TTS error: %s", evt.Error)
		}
		if evt.Type == "done" {
			completed = true
			break
		}
	}
	if !completed {
		return nil, errors.New("streaming TTS closed without done event")
	}
	raw := buf.Bytes()
	if len(raw) == 0 {
		return nil, errors.New("streaming TTS returned empty audio")
	}
	if IsWAV(raw) {
		return NormalizeWAVTo16kMonoPCM16(raw)
	}
	return WrapPCM16AsWAV(raw, speechSampleRate), nil
}

func (p *StreamingWSProvider) CachedPlaceholder(key string) ([]byte, string, bool) {
	return p.cache.cached(key)
}

func (p *StreamingWSProvider) PlaceholderText(key string) (string, bool) {
	return p.cache.text(key)
}

func (p *StreamingWSProvider) WarmPlaceholders(ctx context.Context) error {
	for key, phrase := range p.cache.phrases {
		if strings.TrimSpace(phrase) == "" {
			continue
		}
		if _, _, ok := p.cache.cached(key); ok {
			continue
		}
		if !filepath.IsLocal(key) || filepath.Base(key) != key {
			return fmt.Errorf("invalid Placeholder cache key %q", key)
		}
		filename := PlaceholderCacheFilename(key, p.ttsModel, p.ttsVoice, phrase)
		if p.cacheDir != "" {
			if raw, err := os.ReadFile(filepath.Join(p.cacheDir, filename)); err == nil {
				if wav, nerr := NormalizeWAVTo16kMonoPCM16(raw); nerr == nil {
					p.cache.store(key, wav)
					continue
				}
			}
		}
		wav, err := p.synthesizeRemote(ctx, phrase, "normal")
		if err != nil {
			return fmt.Errorf("warm placeholder %q: %w", key, err)
		}
		if p.cacheDir != "" {
			if err := os.MkdirAll(p.cacheDir, 0o700); err == nil {
				if err := writePlaceholderWAV(ctx, filepath.Join(p.cacheDir, filename), wav); err == nil {
					cleanStalePlaceholderWAVs(p.cacheDir, key, filename)
				}
			}
		}
		p.cache.store(key, wav)
	}
	return nil
}

func (p *StreamingWSProvider) endpointURL(suffix string) (string, error) {
	if p.baseURL == "" {
		return "", errors.New("streaming_ws speech base_url is empty")
	}
	u, err := url.Parse(p.baseURL)
	if err != nil {
		return "", fmt.Errorf("parse speech base_url: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported speech base_url scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	return u.String(), nil
}

func (p *StreamingWSProvider) authHeaders() http.Header {
	h := make(http.Header)
	if p.apiKey != "" {
		h.Set("Authorization", "Bearer "+p.apiKey)
	}
	return h
}
