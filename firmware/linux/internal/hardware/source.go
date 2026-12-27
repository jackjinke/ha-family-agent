// Package hardware provides audio capture, AFE, and LED adapters for Linux satellites.
package hardware

import "context"

// Frame is one synchronized 16 kHz audio block emitted by an AudioSource.
type Frame struct {
	// VoiceBeams holds 1..N processed 16 kHz mono PCM16 beams (e.g. Sonos MCWF ch0..ch2).
	VoiceBeams [][]int16
	// SNRPCM holds an optional undistorted AEC-only 16 kHz mono PCM16 stream (e.g. Sonos ch3/ch4)
	// for truthful acoustic-group SNR estimation. When empty, VoiceBeams[0] is used.
	SNRPCM []int16
	// Muted reports whether hardware microphone mute is currently engaged.
	Muted bool
}

// AudioSource streams real-time (or replayed) 16 kHz frames into the satellite loop.
type AudioSource interface {
	BeamCount() int
	ReadFrame(ctx context.Context) (Frame, error)
	Close() error
}

// LEDState maps satellite phases to host LED indications.
type LEDState uint8

const (
	LEDIdle LEDState = iota
	LEDListening
	LEDThinking
	LEDResponding
	LEDWarn
	LEDMuted
	LEDOffline
)

func (s LEDState) String() string {
	switch s {
	case LEDIdle:
		return "idle"
	case LEDListening:
		return "listening"
	case LEDThinking:
		return "thinking"
	case LEDResponding:
		return "responding"
	case LEDWarn:
		return "warn"
	case LEDMuted:
		return "muted"
	case LEDOffline:
		return "offline"
	default:
		return "unknown"
	}
}

// LEDSink reflects satellite state onto device LEDs (implemented without claiming /dev/ledctl0).
type LEDSink interface {
	SetState(state LEDState)
	Close() error
}

type NoopLEDSink struct{}

func (NoopLEDSink) SetState(LEDState) {}
func (NoopLEDSink) Close() error      { return nil }
