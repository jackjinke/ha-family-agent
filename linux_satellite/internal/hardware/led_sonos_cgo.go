//go:build cgo && linux

package hardware

/*
#cgo LDFLAGS: -ldl
#include <stdlib.h>
#include "sonos_ledmgr.h"
*/
import "C"

import (
	"fmt"
	"log/slog"
	"sync"
	"unsafe"
)

// SonosLedmgrSink drives the Sonos Beam Gen2 front RGBW status LED (IS31FL3195)
// through sonosledmgrd via runtime-loaded libsonos_dsmf_sonos-led-manager_c.so.1.
// Calls are coalesced onto a background goroutine so real-time audio never blocks.
type SonosLedmgrSink struct {
	ctx      *C.sonos_ledmgr_ctx_t
	idleMode string

	mu        sync.Mutex
	closed    bool
	hasState  bool
	desired   LEDState
	notifyCh  chan struct{}
	doneCh    chan struct{}
}

func NewSonosLedmgrSink(libraryPath, idleMode string) (*SonosLedmgrSink, error) {
	cLib := C.CString(libraryPath)
	defer C.free(unsafe.Pointer(cLib))

	var ctx *C.sonos_ledmgr_ctx_t
	errBuf := make([]C.char, 256)
	if rc := C.sonos_ledmgr_open(cLib, &ctx, &errBuf[0], C.size_t(len(errBuf))); rc != 0 {
		return nil, fmt.Errorf("sonos ledmgr open: %s", C.GoString(&errBuf[0]))
	}
	if idleMode == "" {
		idleMode = "off"
	}
	s := &SonosLedmgrSink{
		ctx:      ctx,
		idleMode: idleMode,
		notifyCh: make(chan struct{}, 1),
		doneCh:   make(chan struct{}),
	}
	go s.runLoop()
	return s, nil
}

func (s *SonosLedmgrSink) SetState(state LEDState) {
	s.mu.Lock()
	if s.closed || (s.hasState && s.desired == state) {
		s.mu.Unlock()
		return
	}
	s.hasState = true
	s.desired = state
	s.mu.Unlock()

	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
}

func (s *SonosLedmgrSink) runLoop() {
	defer close(s.doneCh)
	var applied LEDState
	var hasApplied bool

	for {
		<-s.notifyCh
		for {
			s.mu.Lock()
			closed := s.closed
			hasState := s.hasState
			desired := s.desired
			s.mu.Unlock()
			if closed {
				return
			}
			if !hasState || (hasApplied && desired == applied) {
				break
			}
			if err := s.applyPattern(SonosPatternForState(desired, s.idleMode)); err != nil {
				slog.Warn("sonos ledmgr set pattern failed", "state", desired.String(), "error", err)
				break
			}
			applied = desired
			hasApplied = true
		}
	}
}

func (s *SonosLedmgrSink) applyPattern(p SonosLEDPattern) error {
	if len(p.Steps) == 0 || len(p.Steps) > 8 {
		return fmt.Errorf("invalid LED pattern step count %d", len(p.Steps))
	}
	var req C.sonos_ledmgr_pattern_req_t
	req.repeats = C.uint32_t(p.Repeats)
	req.num_steps = C.uint32_t(len(p.Steps))
	req.steps_count = C.uint32_t(len(p.Steps))
	for i, st := range p.Steps {
		req.steps[i] = C.sonos_ledmgr_step_t{
			r:         C.uint32_t(st.R),
			g:         C.uint32_t(st.G),
			b:         C.uint32_t(st.B),
			hold_time: C.uint32_t(st.HoldMS),
			fade:      C.uint32_t(st.FadeMS),
		}
	}
	errBuf := make([]C.char, 256)
	if rc := C.sonos_ledmgr_execute_pattern(s.ctx, &req, &errBuf[0], C.size_t(len(errBuf))); rc != 0 {
		return fmt.Errorf("%s", C.GoString(&errBuf[0]))
	}
	return nil
}

func (s *SonosLedmgrSink) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
	<-s.doneCh

	if s.ctx != nil {
		C.sonos_ledmgr_close(s.ctx, 1)
		s.ctx = nil
	}
	return nil
}
