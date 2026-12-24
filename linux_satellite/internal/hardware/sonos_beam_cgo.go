//go:build linux && cgo

package hardware

/*
#cgo LDFLAGS: -ldl -lm
#include <stdlib.h>
#include "sonos_beam.h"
*/
import "C"

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/config"
)

// DefaultSonosBeamALSAConfig unlocks concurrent capture of UL2 8-ch playback reference
// (hw:0,5) and stock sonos_mic_rx (hw:0,10) by disabling the shared CM0_Bypass_Switch lock.
func DefaultSonosBeamALSAConfig(refPCMName string) string {
	if refPCMName == "" {
		refPCMName = "family_agent_ref"
	}
	return fmt.Sprintf(`</usr/share/alsa/alsa.conf>

pcm.%s {
    type hooks
    slave.pcm "hw:0,5"
    hooks.0 {
        type ctl_elems
        hook_args [
            { name 'O34 I32 Switch' preserve true lock true value true }
            { name 'O35 I33 Switch' preserve true lock true value true }
            { name 'O36 I34 Switch' preserve true lock true value true }
            { name 'O37 I35 Switch' preserve true lock true value true }
            { name 'O38 I36 Switch' preserve true lock true value true }
            { name 'O39 I37 Switch' preserve true lock true value true }
            { name 'O40 I38 Switch' preserve true lock true value true }
            { name 'O41 I39 Switch' preserve true lock true value true }
            { name 'O42 I22 Switch' preserve true lock true value true }
            { name 'O43 I23 Switch' preserve true lock true value true }
            { name 'O44 I24 Switch' preserve true lock true value true }
            { name 'O45 I25 Switch' preserve true lock true value true }
            { name 'O46 I26 Switch' preserve true lock true value true }
            { name 'O47 I27 Switch' preserve true lock true value true }
            { name 'O48 I28 Switch' preserve true lock true value true }
            { name 'O49 I29 Switch' preserve true lock true value true }
            { name 'CM0_Bypass_Switch' preserve true lock false value false }
        ]
    }
}
`, refPCMName)
}

// BeamFrameStats carries per-frame DSP diagnostics for --probe-afe verification.
type BeamFrameStats struct {
	RawMicRMS  [4]float32
	RefRMS     [5]float32
	AFEOutRMS  [5]float32
	AFEOutPeak [5]float32
	AFEProcUS  uint64
	Xruns      uint64
}

// SonosBeamSource captures synchronized 4-mic + 5-driver reference audio on Sonos Beam Gen2 (S31)
// and processes every 16 ms block through the stock /lib/libsveafe.so + /opt/conf/afe-35-1.nnef.tgz.
type SonosBeamSource struct {
	cfg           config.AudioConfig
	ctx           *C.sonos_beam_ctx_t
	frameSamples  int
	numOutputs    int
	voiceChannels []int
	snrChannels   []int
	planesBuf     []int16

	mu           sync.Mutex
	closed       bool
	lastMutePoll time.Time
	cachedMuted  bool
	lastStats    BeamFrameStats
}

func NewSonosBeamSource(cfg config.AudioConfig) (*SonosBeamSource, error) {
	if cfg.ALSAConfigPath != "" {
		if _, err := os.Stat(cfg.ALSAConfigPath); os.IsNotExist(err) {
			content := DefaultSonosBeamALSAConfig(cfg.RefDevice)
			if err := os.WriteFile(cfg.ALSAConfigPath, []byte(content), 0o600); err != nil {
				return nil, fmt.Errorf("write ALSA config %q: %w", cfg.ALSAConfigPath, err)
			}
		}
	}

	if cfg.AutoUnmuteOnStart {
		if muted, ok := readMicctlMuted(cfg.MicctlProcPath); ok && muted {
			var errBuf [256]C.char
			cDev := C.CString(cfg.MicctlDevice)
			rc := C.sonos_beam_toggle_micctl(cDev, &errBuf[0], C.size_t(len(errBuf)))
			C.free(unsafe.Pointer(cDev))
			if rc != 0 {
				slog.Warn("auto_unmute_on_start failed", "error", C.GoString(&errBuf[0]))
			} else {
				slog.Info("unmuted hardware mic via /dev/micctl")
			}
		}
	}

	cAlsaLib := C.CString(cfg.ALSALibraryPath)
	cAlsaCfg := C.CString(cfg.ALSAConfigPath)
	cMicDev := C.CString(cfg.MicDevice)
	cRefDev := C.CString(cfg.RefDevice)
	cAFELib := C.CString(cfg.AFELibraryPath)
	cAFEModel := C.CString(cfg.AFEModelPath)
	defer func() {
		C.free(unsafe.Pointer(cAlsaLib))
		C.free(unsafe.Pointer(cAlsaCfg))
		C.free(unsafe.Pointer(cMicDev))
		C.free(unsafe.Pointer(cRefDev))
		C.free(unsafe.Pointer(cAFELib))
		C.free(unsafe.Pointer(cAFEModel))
	}()

	var p C.sonos_beam_params_t
	p.alsa_lib_path = cAlsaLib
	p.alsa_config_path = cAlsaCfg
	p.mic_device = cMicDev
	p.ref_device = cRefDev
	p.mic_rate = C.uint(cfg.MicRate)
	p.mic_channels = C.uint(cfg.MicChannels)
	p.mic_period = C.uint(cfg.MicPeriodFrames)
	p.mic_buffer = C.uint(cfg.MicBufferFrames)
	p.ref_rate = C.uint(cfg.RefRate)
	p.ref_channels = C.uint(cfg.RefChannels)
	for i := range 5 {
		p.ref_channel_map[i] = C.int(cfg.RefChannelMap[i])
	}
	p.afe_lib_path = cAFELib
	p.afe_model_path = cAFEModel
	p.output_scale = C.float(cfg.AFEOutputScale)

	var handle *C.sonos_beam_ctx_t
	var errBuf [512]C.char
	if rc := C.sonos_beam_open(&p, &handle, &errBuf[0], C.size_t(len(errBuf))); rc != 0 {
		return nil, fmt.Errorf("open sonos beam audio/AFE: %s", C.GoString(&errBuf[0]))
	}

	frameSamples := int(C.sonos_beam_frame_samples(handle))
	numOutputs := int(C.sonos_beam_num_outputs(handle))
	slog.Info("opened Sonos Beam Gen2 dual-capture + libsveafe",
		"mic_rate", uint32(C.sonos_beam_actual_mic_rate(handle)),
		"ref_rate", uint32(C.sonos_beam_actual_ref_rate(handle)),
		"frame_samples", frameSamples,
		"afe_outputs", numOutputs)

	voiceChs := make([]int, 0, len(cfg.AFEVoiceChannels))
	for _, ch := range cfg.AFEVoiceChannels {
		if ch >= 0 && ch < numOutputs {
			voiceChs = append(voiceChs, ch)
		}
	}
	if len(voiceChs) == 0 {
		voiceChs = []int{0}
	}
	snrChs := make([]int, 0, len(cfg.AFESNRChannels))
	for _, ch := range cfg.AFESNRChannels {
		if ch >= 0 && ch < numOutputs {
			snrChs = append(snrChs, ch)
		}
	}

	muted, _ := readMicctlMuted(cfg.MicctlProcPath)
	return &SonosBeamSource{
		cfg:           cfg,
		ctx:           handle,
		frameSamples:  frameSamples,
		numOutputs:    numOutputs,
		voiceChannels: voiceChs,
		snrChannels:   snrChs,
		planesBuf:     make([]int16, frameSamples*numOutputs),
		lastMutePoll:  time.Now(),
		cachedMuted:   muted,
	}, nil
}

func (s *SonosBeamSource) BeamCount() int { return len(s.voiceChannels) }

func (s *SonosBeamSource) LastStats() BeamFrameStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastStats
}

func (s *SonosBeamSource) ReadFrame(ctx context.Context) (Frame, error) {
	if err := ctx.Err(); err != nil {
		return Frame{}, err
	}
	s.mu.Lock()
	if s.closed || s.ctx == nil {
		s.mu.Unlock()
		return Frame{}, os.ErrClosed
	}
	handle := s.ctx
	s.mu.Unlock()

	var st C.sonos_beam_stats_t
	var errBuf [256]C.char
	rc := C.sonos_beam_read_frame(handle, (*C.int16_t)(unsafe.Pointer(&s.planesBuf[0])), &st, &errBuf[0], C.size_t(len(errBuf)))
	if rc != 0 {
		return Frame{}, fmt.Errorf("sonos_beam_read_frame: %s", C.GoString(&errBuf[0]))
	}

	N := s.frameSamples
	beams := make([][]int16, len(s.voiceChannels))
	for bi, ch := range s.voiceChannels {
		out := make([]int16, N)
		copy(out, s.planesBuf[ch*N:(ch+1)*N])
		beams[bi] = out
	}

	var snrPCM []int16
	if len(s.snrChannels) == 1 {
		ch := s.snrChannels[0]
		snrPCM = make([]int16, N)
		copy(snrPCM, s.planesBuf[ch*N:(ch+1)*N])
	} else if len(s.snrChannels) > 1 {
		// Average the AEC-only channels to reduce per-mic spatial variance while preserving linear SNR.
		snrPCM = make([]int16, N)
		inv := int32(len(s.snrChannels))
		for i := range N {
			var sum int32
			for _, ch := range s.snrChannels {
				sum += int32(s.planesBuf[ch*N+i])
			}
			snrPCM[i] = int16(sum / inv)
		}
	}

	now := time.Now()
	s.mu.Lock()
	if now.Sub(s.lastMutePoll) >= 200*time.Millisecond {
		if m, ok := readMicctlMuted(s.cfg.MicctlProcPath); ok {
			s.cachedMuted = m
		}
		s.lastMutePoll = now
	}
	muted := s.cachedMuted
	for i := range 4 {
		s.lastStats.RawMicRMS[i] = float32(st.raw_mic_rms[i])
	}
	for i := range 5 {
		s.lastStats.RefRMS[i] = float32(st.ref_rms[i])
		s.lastStats.AFEOutRMS[i] = float32(st.afe_out_rms[i])
		s.lastStats.AFEOutPeak[i] = float32(st.afe_out_peak[i])
	}
	s.lastStats.AFEProcUS = uint64(st.afe_proc_us)
	s.lastStats.Xruns = uint64(st.xruns)
	s.mu.Unlock()

	return Frame{
		VoiceBeams: beams,
		SNRPCM:     snrPCM,
		Muted:      muted,
	}, nil
}

func (s *SonosBeamSource) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	handle := s.ctx
	s.ctx = nil
	s.mu.Unlock()
	if handle != nil {
		C.sonos_beam_close(handle)
	}
	return nil
}

func readMicctlMuted(procPath string) (muted bool, ok bool) {
	if procPath == "" {
		return false, false
	}
	raw, err := os.ReadFile(procPath)
	if err != nil {
		return false, false
	}
	text := strings.ToLower(string(raw))
	if strings.Contains(text, "mute state: on") {
		return true, true
	}
	if strings.Contains(text, "mute state: off") {
		return false, true
	}
	return false, false
}
