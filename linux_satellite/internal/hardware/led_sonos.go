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
