package speech

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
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
	for key := range p.cache.phrases {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, _, ok := p.cache.cached(key); ok {
			continue
		}
		if !filepath.IsLocal(key) || filepath.Base(key) != key {
			return fmt.Errorf("invalid Placeholder cache key %q", key)
		}
		wav, err := os.ReadFile(filepath.Join(p.cacheDir, key+".wav"))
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
		if err := writePlaceholderWAV(ctx, filepath.Join(p.cacheDir, key+".wav"), wav); err != nil {
			return fmt.Errorf("save Placeholder %q: %w", key, err)
		}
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
