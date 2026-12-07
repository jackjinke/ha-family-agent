package speech

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// FakeBehavior controls the result and latency of uncached speech operations.
type FakeBehavior struct {
	Transcript      string
	Latency         time.Duration
	TranscribeError error
	SynthesizeError error
	SynthesizeWAV   []byte
}

// FakeProvider is an in-memory Provider for tests. Calls count method entries;
// CacheHits counts successful Placeholder lookups by key or synthesis text.
type FakeProvider struct {
	TranscribeCalls atomic.Int64
	SynthesizeCalls atomic.Int64
	CacheHits       atomic.Int64

	mu       sync.RWMutex
	behavior FakeBehavior
	cache    placeholderCache
	wav      []byte
}

var _ Provider = (*FakeProvider)(nil)

// NewFakeProvider preloads the given phrases, or the three standard
// Placeholders if none are supplied.
func NewFakeProvider(phrases map[string]string) *FakeProvider {
	if len(phrases) == 0 {
		phrases = map[string]string{
			"checking_info":   "好的，我帮你查一下。",
			"checking_device": "稍等，我看一下设备。",
			"thinking":        "嗯，我想一下。",
		}
	}
	p := &FakeProvider{
		cache: newPlaceholderCache(phrases),
		wav:   newPCM16WAV(speechSampleRate/100*2, speechSampleRate),
	}
	for key := range p.cache.phrases {
		p.cache.store(key, p.wav)
	}
	return p
}

// SetBehavior configures subsequent uncached calls.
func (p *FakeProvider) SetBehavior(behavior FakeBehavior) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.behavior = behavior
}

func (p *FakeProvider) Transcribe(ctx context.Context, _ []byte, _ string) (string, error) {
	p.TranscribeCalls.Add(1)
	behavior := p.currentBehavior()
	if err := waitForFakeSpeech(ctx, behavior.Latency); err != nil {
		return "", err
	}
	if behavior.TranscribeError != nil {
		return "", behavior.TranscribeError
	}
	return behavior.Transcript, nil
}

func (p *FakeProvider) Synthesize(ctx context.Context, text string, pace string) ([]byte, error) {
	wav, _, err := p.SynthesizeWithCacheStatus(ctx, text, pace)
	return wav, err
}

// SynthesizeWithCacheStatus reports whether synthesis served a cached Placeholder.
func (p *FakeProvider) SynthesizeWithCacheStatus(ctx context.Context, text, _ string) (wav []byte, hit bool, err error) {
	p.SynthesizeCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if cached, ok := p.cache.audioForText(text); ok {
		p.CacheHits.Add(1)
		return cached, true, nil
	}
	behavior := p.currentBehavior()
	if err := waitForFakeSpeech(ctx, behavior.Latency); err != nil {
		return nil, false, err
	}
	if behavior.SynthesizeError != nil {
		return nil, false, behavior.SynthesizeError
	}
	if len(behavior.SynthesizeWAV) > 0 {
		return behavior.SynthesizeWAV, false, nil
	}
	return p.wav, false, nil
}

func (p *FakeProvider) CachedPlaceholder(key string) ([]byte, string, bool) {
	wav, text, ok := p.cache.cached(key)
	if ok {
		p.CacheHits.Add(1)
	}
	return wav, text, ok
}

func (p *FakeProvider) PlaceholderText(key string) (string, bool) {
	return p.cache.text(key)
}

func (p *FakeProvider) WarmPlaceholders(ctx context.Context) error {
	return ctx.Err()
}

func (p *FakeProvider) currentBehavior() FakeBehavior {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.behavior
}

func waitForFakeSpeech(ctx context.Context, latency time.Duration) error {
	if err := ctx.Err(); err != nil || latency <= 0 {
		return err
	}
	timer := time.NewTimer(latency)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
