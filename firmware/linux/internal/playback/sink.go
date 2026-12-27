package playback

import (
	"context"
	"fmt"
	"os"
	"slices"
)

// Stream represents one active audio output stream (e.g. a chunked WAV AudioClip).
type Stream interface {
	WritePCM16(pcm []byte) error
	// Finish closes the stream cleanly and waits until audio has drained at the speaker.
	Finish(ctx context.Context) error
	// Cancel aborts playback immediately (e.g. on fresh_wake barge-in).
	Cancel(ctx context.Context) error
}

// Sink delivers voice prompts, cues, and announcements to the host speaker.
type Sink interface {
	LocalCues() []string
	CuePCM(name string) ([]byte, bool)
	StartStream(ctx context.Context, priority string, volumePct int) (Stream, error)
	PlayCue(ctx context.Context, name, priority string, volumePct int) error
	Duck(ctx context.Context) error
	Unduck(ctx context.Context) error
	Close() error
}

// LoadCues reads and validates all configured 16 kHz mono PCM16 WAV local cues.
func LoadCues(paths map[string]string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(paths))
	for name, path := range paths {
		if path == "" {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read local cue %q (%s): %w", name, path, err)
		}
		pcm, err := ParsePCM16WAV(raw)
		if err != nil {
			return nil, fmt.Errorf("parse local cue %q (%s): %w", name, path, err)
		}
		out[name] = pcm
	}
	return out, nil
}

// NoopSink is an in-memory Sink used for dry runs and tests.
type NoopSink struct {
	cues map[string][]byte
}

func NewNoopSink(cues map[string][]byte) *NoopSink {
	return &NoopSink{cues: cues}
}

func (s *NoopSink) LocalCues() []string {
	keys := make([]string, 0, len(s.cues))
	for k := range s.cues {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (s *NoopSink) CuePCM(name string) ([]byte, bool) {
	p, ok := s.cues[name]
	return p, ok
}

func (s *NoopSink) StartStream(context.Context, string, int) (Stream, error) {
	return noopStream{}, nil
}

func (s *NoopSink) PlayCue(context.Context, string, string, int) error { return nil }
func (s *NoopSink) Duck(context.Context) error                         { return nil }
func (s *NoopSink) Unduck(context.Context) error                       { return nil }
func (s *NoopSink) Close() error                                       { return nil }

type noopStream struct{}

func (noopStream) WritePCM16([]byte) error       { return nil }
func (noopStream) Finish(context.Context) error  { return nil }
func (noopStream) Cancel(context.Context) error  { return nil }
