package hardware

import (
	"log/slog"
	"os"
	"strings"
)

// SonosReadOnlyLEDSink observes /proc/driver/ledctl0/status without claiming /dev/ledctl0,
// reserving the LED seam for future sonosledmgrd DSMF RPC integration.
type SonosReadOnlyLEDSink struct {
	statusPath string
	lastState  LEDState
}

func NewSonosReadOnlyLEDSink(statusPath string) *SonosReadOnlyLEDSink {
	if statusPath == "" {
		statusPath = "/proc/driver/ledctl0/status"
	}
	return &SonosReadOnlyLEDSink{statusPath: statusPath}
}

func (s *SonosReadOnlyLEDSink) SetState(state LEDState) {
	if state == s.lastState {
		return
	}
	s.lastState = state
	slog.Debug("satellite led state", "state", state.String())
}

func (s *SonosReadOnlyLEDSink) ReadStatus() string {
	raw, err := os.ReadFile(s.statusPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (s *SonosReadOnlyLEDSink) Close() error { return nil }

// SonosLEDStep describes one step in a sonosledmgrd LedSetLedExecutePatternRequest.
type SonosLEDStep struct {
	R, G, B uint8
	HoldMS  uint16
	FadeMS  uint16
}

// SonosLEDPattern holds 1..8 steps executed by sonosledmgrd on the IS31FL3195 front RGBW LED.
// Repeats == 0 loops continuously for multi-step patterns or holds steady for 1-step patterns.
type SonosLEDPattern struct {
	Repeats uint8
	Steps   []SonosLEDStep
}

// SonosPatternForState maps satellite states onto the Beam Gen2 front RGBW status LED,
// matching the color language of ESPHome satellites (cyan-blue listening, purple thinking,
// emerald-green responding, flashing red error, slow amber offline, dim red muted).
func SonosPatternForState(state LEDState, idleMode string) SonosLEDPattern {
	switch state {
	case LEDListening:
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 0, G: 180, B: 255, HoldMS: 350, FadeMS: 150},
				{R: 0, G: 55, B: 115, HoldMS: 200, FadeMS: 250},
			},
		}
	case LEDThinking:
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 180, G: 40, B: 255, HoldMS: 160, FadeMS: 140},
				{R: 32, G: 6, B: 52, HoldMS: 120, FadeMS: 140},
			},
		}
	case LEDResponding:
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 0, G: 220, B: 90, HoldMS: 320, FadeMS: 220},
				{R: 0, G: 48, B: 20, HoldMS: 180, FadeMS: 220},
			},
		}
	case LEDWarn:
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 220, G: 0, B: 0, HoldMS: 200, FadeMS: 40},
				{R: 0, G: 0, B: 0, HoldMS: 200, FadeMS: 40},
			},
		}
	case LEDOffline:
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 160, G: 55, B: 0, HoldMS: 350, FadeMS: 300},
				{R: 20, G: 6, B: 0, HoldMS: 350, FadeMS: 300},
			},
		}
	case LEDMuted:
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 64, G: 0, B: 0, HoldMS: 750, FadeMS: 300},
			},
		}
	default: // LEDIdle
		if strings.EqualFold(strings.TrimSpace(idleMode), "stock") {
			return SonosLEDPattern{
				Steps: []SonosLEDStep{
					{R: 0x4f, G: 0x4f, B: 0x4f, HoldMS: 750, FadeMS: 300},
				},
			}
		}
		return SonosLEDPattern{
			Steps: []SonosLEDStep{
				{R: 0, G: 0, B: 0, HoldMS: 750, FadeMS: 300},
			},
		}
	}
}
