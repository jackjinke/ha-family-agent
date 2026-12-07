// Package speech provides speech recognition, synthesis, and local Placeholder audio.
package speech

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// StreamingSynthesizer is optionally implemented by speech providers that can
// emit incremental 16 kHz mono PCM16 WAV chunks before full synthesis finishes.
type StreamingSynthesizer interface {
	SynthesizeStream(ctx context.Context, text string, pace string, onChunk func(wav16k []byte) error) error
}

// Provider transcribes 16 kHz mono PCM16 and synthesizes WAV audio. Callers
// must treat returned WAV bytes as read-only because they may be shared.
type Provider interface {
	Transcribe(ctx context.Context, audioPCM16 []byte, language string) (string, error)
	Synthesize(ctx context.Context, text string, pace string) ([]byte, error)
	CachedPlaceholder(key string) (wav []byte, text string, ok bool)
	PlaceholderText(key string) (string, bool)
	WarmPlaceholders(ctx context.Context) error
}

const (
	speechSampleRate = 16000
	wavHeaderSize    = 44
)

// WrapPCM16AsWAV adds a RIFF/WAVE header to mono, little-endian PCM16 at the
// given sample rate. An incomplete final sample is zero-padded.
func WrapPCM16AsWAV(pcm []byte, sampleRate int) []byte {
	wav := newPCM16WAV(len(pcm)+len(pcm)%2, sampleRate)
	copy(wav[wavHeaderSize:], pcm)
	return wav
}

// IsWAV reports whether b starts with the RIFF/WAVE signature.
func IsWAV(b []byte) bool {
	return len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

func newPCM16WAV(pcmSize, sampleRate int) []byte {
	wav := make([]byte, wavHeaderSize+pcmSize)
	header := pcm16WAVHeader(pcmSize, sampleRate)
	copy(wav, header[:])
	return wav
}

func pcm16WAVHeader(pcmSize, sampleRate int) [wavHeaderSize]byte {
	var header [wavHeaderSize]byte
	copy(header[:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(pcmSize)+36)
	copy(header[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1) // PCM format
	binary.LittleEndian.PutUint16(header[22:24], 1) // mono
	binary.LittleEndian.PutUint32(header[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(header[28:32], uint32(sampleRate)*2)
	binary.LittleEndian.PutUint16(header[32:34], 2) // bytes per frame
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(pcmSize))
	return header
}

type placeholderCache struct {
	phrases map[string]string // immutable after construction

	mu     sync.RWMutex
	byKey  map[string][]byte
	byText map[string][]byte
}

func newPlaceholderCache(phrases map[string]string) placeholderCache {
	return placeholderCache{
		phrases: maps.Clone(phrases),
		byKey:   make(map[string][]byte, len(phrases)),
		byText:  make(map[string][]byte, len(phrases)),
	}
}

func (c *placeholderCache) cached(key string) ([]byte, string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	wav, ok := c.byKey[key]
	if !ok {
		return nil, "", false
	}
	return wav, c.phrases[key], true
}

func (c *placeholderCache) text(key string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	text, ok := c.phrases[key]
	return text, ok
}

func (c *placeholderCache) audioForText(text string) ([]byte, bool) {
	text = strings.TrimSpace(text)
	c.mu.RLock()
	defer c.mu.RUnlock()
	wav, ok := c.byText[text]
	return wav, ok
}

func (c *placeholderCache) store(key string, wav []byte) {
	text := strings.TrimSpace(c.phrases[key])
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byKey[key] = wav
	c.byText[text] = wav
}

// PlaceholderCacheFilename returns a content-addressed WAV filename for a
// placeholder key so changes to phrase text, TTS model, or voice invalidate
// stale disk audio automatically.
func PlaceholderCacheFilename(key, model, voice, text string) string {
	sum := sha256.Sum256([]byte(model + "\x00" + voice + "\x00" + strings.TrimSpace(text)))
	return key + "-" + hex.EncodeToString(sum[:6]) + ".wav"
}

func cleanStalePlaceholderWAVs(dir, key, keepFilename string) {
	if dir == "" {
		return
	}
	legacy := key + ".wav"
	if legacy != keepFilename {
		_ = os.Remove(filepath.Join(dir, legacy))
	}
	matches, err := filepath.Glob(filepath.Join(dir, key+"-*.wav"))
	if err != nil {
		return
	}
	for _, match := range matches {
		if filepath.Base(match) != keepFilename {
			_ = os.Remove(match)
		}
	}
}
