package speech

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
)

const defaultPlaceholderCacheDir = "/data/placeholders"

// MiMoProvider uses HTTP for recognition and synthesis and serves warmed
// Placeholders without contacting the upstream service.
type MiMoProvider struct {
	baseURL  string
	apiKey   string
	sttModel string
	ttsModel string
	ttsVoice string
	client   *http.Client
	cacheDir string
	cache    placeholderCache
	warming  chan struct{}
}

type mimoChatRequest struct {
	Model      string            `json:"model"`
	Messages   []mimoChatMessage `json:"messages"`
	ASROptions *mimoASROptions   `json:"asr_options,omitempty"`
	Audio      *mimoAudioOptions `json:"audio,omitempty"`
	Stream     bool              `json:"stream"`
}

type mimoChatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type mimoInputAudioPart struct {
	Type       string         `json:"type"`
	InputAudio mimoInputAudio `json:"input_audio"`
}

type mimoInputAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

type mimoASROptions struct {
	Language string `json:"language"`
}

type mimoAudioOptions struct {
	Format string `json:"format"`
	Voice  string `json:"voice"`
}

type mimoCompletionMessage struct {
	Content *string `json:"content"`
	Audio   struct {
		Data string `json:"data"`
	} `json:"audio"`
}

var _ Provider = (*MiMoProvider)(nil)

// NewMiMoProvider uses the hub's default Placeholder cache directory.
func NewMiMoProvider(cfg config.SpeechConfig, apiKey string, httpClient *http.Client) *MiMoProvider {
	return NewMiMoProviderWithCacheDir(cfg, apiKey, httpClient, defaultPlaceholderCacheDir)
}

// NewMiMoProviderWithCacheDir accepts the configured storage directory.
// A nil HTTP client uses http.DefaultClient.
func NewMiMoProviderWithCacheDir(cfg config.SpeechConfig, apiKey string, httpClient *http.Client, cacheDir string) *MiMoProvider {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if cacheDir == "" {
		cacheDir = defaultPlaceholderCacheDir
	}
	return &MiMoProvider{
		baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:   apiKey,
		sttModel: cmp.Or(cfg.STTModel, "mimo-v2.5-asr"),
		ttsModel: cmp.Or(cfg.TTSModel, "mimo-v2.5-tts"),
		ttsVoice: cmp.Or(cfg.TTSVoice, "mimo_default"),
		client:   httpClient,
		cacheDir: cacheDir,
		cache:    newPlaceholderCache(cfg.Placeholder.Phrases),
		warming:  make(chan struct{}, 1),
	}
}

func (p *MiMoProvider) Transcribe(ctx context.Context, audioPCM16 []byte, language string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	wav := audioPCM16
	if !IsWAV(wav) {
		if uint64(len(wav))+uint64(len(wav)%2) > maxWAVPCMSize {
			return "", errors.New("MiMo transcription audio exceeds WAV size limit")
		}
		wav = WrapPCM16AsWAV(wav, speechSampleRate)
	}

	lang := "auto"
	switch language = strings.ToLower(language); {
	case strings.HasPrefix(language, "zh"):
		lang = "zh"
	case strings.HasPrefix(language, "en"):
		lang = "en"
	}
	message, err := p.postCompletion(ctx, mimoChatRequest{
		Model: p.sttModel,
		Messages: []mimoChatMessage{{
			Role: "user",
			Content: []mimoInputAudioPart{{
				Type: "input_audio",
				InputAudio: mimoInputAudio{
					Data:   "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wav),
					Format: "wav",
				},
			}},
		}},
		ASROptions: &mimoASROptions{Language: lang},
	})
	if err != nil {
		return "", err
	}
	if message.Content == nil {
		return "", errors.New("MiMo transcription response is missing text")
	}
	return strings.TrimSpace(*message.Content), nil
}

func (p *MiMoProvider) Synthesize(ctx context.Context, text string, pace string) ([]byte, error) {
	wav, _, err := p.SynthesizeWithCacheStatus(ctx, text, pace)
	return wav, err
}

// SynthesizeWithCacheStatus reports whether synthesis served a cached Placeholder.
func (p *MiMoProvider) SynthesizeWithCacheStatus(ctx context.Context, text, pace string) (wav []byte, hit bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if cached, ok := p.cache.audioForText(text); ok {
		return cached, true, nil
	}
	wav, err = p.synthesizeUncached(ctx, text, pace)
	return wav, false, err
}

// SynthesizeStream streams 24 kHz mono PCM16 chunks from MiMo TTS, resamples
// them incrementally to 16 kHz mono PCM16 (exact 3:2 ratio), and invokes onChunk
// as soon as audio arrives so direct_ws satellites begin playback immediately.
func (p *MiMoProvider) SynthesizeStream(ctx context.Context, text, pace string, onChunk func(wav16k []byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cached, ok := p.cache.audioForText(text); ok {
		return onChunk(cached)
	}
	if pace == "clear_slow" {
		text = "<style>语速放慢、吐字清晰</style>" + text
	}
	body, err := json.Marshal(mimoChatRequest{
		Model:    p.ttsModel,
		Messages: []mimoChatMessage{{Role: "assistant", Content: text}},
		Audio:    &mimoAudioOptions{Format: "pcm16", Voice: p.ttsVoice},
		Stream:   true,
	})
	if err != nil {
		return fmt.Errorf("encode MiMo stream TTS request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create MiMo stream TTS request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("send MiMo stream TTS request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("MiMo stream TTS returned HTTP %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 2<<20)
	var carry []byte
	emitted := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(line[len("data:"):])
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Audio struct {
						Data string `json:"data"`
					} `json:"audio"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil || len(chunk.Choices) == 0 {
			continue
		}
		encoded := chunk.Choices[0].Delta.Audio.Data
		if encoded == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("decode MiMo stream TTS audio: %w", err)
		}
		pcm16k, rem := resample24kTo16kMonoPCM16(append(carry, raw...))
		carry = append(carry[:0], rem...)
		if len(pcm16k) == 0 {
			continue
		}
		emitted = true
		if err := onChunk(WrapPCM16AsWAV(pcm16k, speechSampleRate)); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read MiMo stream TTS response: %w", err)
	}
	if len(carry) >= 2 {
		// Flush final 1-2 remaining 24 kHz samples as one 16 kHz sample.
		emitted = true
		if err := onChunk(WrapPCM16AsWAV(carry[:2], speechSampleRate)); err != nil {
			return err
		}
	}
	if !emitted {
		return errors.New("MiMo stream TTS response contained no audio")
	}
	return nil
}

// resample24kTo16kMonoPCM16 downsamples 24 kHz mono PCM16 to 16 kHz mono PCM16
// in exact 3-sample -> 2-sample groups (6 input bytes -> 4 output bytes),
// returning any 0..5 trailing bytes to carry into the next streaming chunk.
func resample24kTo16kMonoPCM16(in []byte) (out []byte, rem []byte) {
	groups := len(in) / 6
	if groups == 0 {
		return nil, in
	}
	out = make([]byte, groups*4)
	le := binary.LittleEndian
	for g := 0; g < groups; g++ {
		s0 := int32(int16(le.Uint16(in[g*6:])))
		s1 := int32(int16(le.Uint16(in[g*6+2:])))
		s2 := int32(int16(le.Uint16(in[g*6+4:])))
		le.PutUint16(out[g*4:], uint16(int16(s0)))
		le.PutUint16(out[g*4+2:], uint16(int16((s1+s2)/2)))
	}
	return out, in[groups*6:]
}

func (p *MiMoProvider) synthesizeUncached(ctx context.Context, text, pace string) ([]byte, error) {
	if pace == "clear_slow" {
		text = "<style>语速放慢、吐字清晰</style>" + text
	}
	message, err := p.postCompletion(ctx, mimoChatRequest{
		Model:    p.ttsModel,
		Messages: []mimoChatMessage{{Role: "assistant", Content: text}},
		Audio:    &mimoAudioOptions{Format: "wav", Voice: p.ttsVoice},
	})
	if err != nil {
		return nil, err
	}
	if message.Audio.Data == "" {
		return nil, errors.New("MiMo synthesis response is missing audio data")
	}
	wav, err := base64.StdEncoding.DecodeString(message.Audio.Data)
	if err != nil {
		return nil, fmt.Errorf("decode MiMo speech audio: %w", err)
	}
	wav, err = NormalizeWAVTo16kMonoPCM16(wav)
	if err != nil {
		return nil, fmt.Errorf("normalize MiMo speech audio: %w", err)
	}
	return wav, nil
}

func (p *MiMoProvider) postCompletion(ctx context.Context, payload mimoChatRequest) (mimoCompletionMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return mimoCompletionMessage{}, fmt.Errorf("encode MiMo chat completion request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return mimoCompletionMessage{}, fmt.Errorf("create MiMo chat completion request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	resp, err := p.client.Do(req)
	if err != nil {
		return mimoCompletionMessage{}, fmt.Errorf("send MiMo chat completion request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return mimoCompletionMessage{}, fmt.Errorf("MiMo chat completion returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		Choices []struct {
			Message mimoCompletionMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return mimoCompletionMessage{}, fmt.Errorf("decode MiMo chat completion response: %w", err)
	}
	if len(result.Choices) == 0 {
		return mimoCompletionMessage{}, errors.New("MiMo chat completion response has no choices")
	}
	return result.Choices[0].Message, nil
}

func (p *MiMoProvider) CachedPlaceholder(key string) ([]byte, string, bool) {
	return p.cache.cached(key)
}

func (p *MiMoProvider) PlaceholderText(key string) (string, bool) {
	return p.cache.text(key)
}

// WarmPlaceholders loads local audio before contacting MiMo for missing files.
// When no API key is configured, missing files leave their phrases uncached.
func (p *MiMoProvider) WarmPlaceholders(ctx context.Context) error {
	select {
	case p.warming <- struct{}{}:
		defer func() { <-p.warming }()
	case <-ctx.Done():
		return ctx.Err()
	}

	var missing []string
	for key, phrase := range p.cache.phrases {
		if err := ctx.Err(); err != nil {
			return err
		}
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
		wav, err := os.ReadFile(filepath.Join(p.cacheDir, filename))
		if errors.Is(err, os.ErrNotExist) {
			if p.apiKey != "" {
				missing = append(missing, key)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("read Placeholder %q: %w", key, err)
		}
		wav, err = NormalizeWAVTo16kMonoPCM16(wav)
		if err != nil {
			return fmt.Errorf("read Placeholder %q: %w", key, err)
		}
		p.cache.store(key, wav)
	}
	if len(missing) == 0 {
		return ctx.Err()
	}
	if err := os.MkdirAll(p.cacheDir, 0700); err != nil {
		return fmt.Errorf("create Placeholder cache directory: %w", err)
	}
	for _, key := range missing {
		if err := ctx.Err(); err != nil {
			return err
		}
		text := p.cache.phrases[key]
		wav, ok := p.cache.audioForText(text)
		if !ok {
			var err error
			wav, err = p.synthesizeUncached(ctx, text, "normal")
			if err != nil {
				return fmt.Errorf("synthesize Placeholder %q: %w", key, err)
			}
		}
		filename := PlaceholderCacheFilename(key, p.ttsModel, p.ttsVoice, text)
		if err := writePlaceholderWAV(ctx, filepath.Join(p.cacheDir, filename), wav); err != nil {
			return fmt.Errorf("save Placeholder %q: %w", key, err)
		}
		cleanStalePlaceholderWAVs(p.cacheDir, key, filename)
		p.cache.store(key, wav)
	}
	return ctx.Err()
}

func writePlaceholderWAV(ctx context.Context, path string, wav []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".placeholder-*.wav")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	_, writeErr := file.Write(wav)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
