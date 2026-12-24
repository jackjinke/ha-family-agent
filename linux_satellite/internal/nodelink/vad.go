package nodelink

import (
	"encoding/binary"
	"math"
	"sync"
	"time"
)

const (
	SampleRate                 = 16000
	WindowSamples              = 320 // 20 ms at 16 kHz
	WindowBytes                = WindowSamples * 2
	WakeTailGuardWindows       = 6   // 120 ms ignore wake tail/click
	SpeechOnsetWindows         = 2   // 40 ms consecutive speech after wake
	FollowUpOnsetWindows       = 2   // 40 ms consecutive speech on follow-up
	StartSilenceWindowsFollowUp = 375 // 7.50 s wait during follow-up
	MaxCaptureWindows          = 750 // 15.0 s max single utterance
	ClaimBufCapacity           = 32000 // 1.0 s of 16 kHz mono PCM16
	FollowUpDiscardBytes       = 2560  // 80 ms of 16 kHz mono PCM16
	WakeProbeCapacity          = 1600 * 32 // 1.6 s of 16 kHz mono PCM16 (51200 bytes)
	WakeProbeMaxGap            = 250 * time.Millisecond
	RecentPeakWindows          = 40 // 800 ms at 20 ms/window
)

type VADState uint8

const (
	VADQuiet VADState = iota
	VADSpeech
	VADEnd
	VADWakeOnly
	VADNoSpeech
	VADOverflow
)

// CommandVAD matches firmware/components/proximity_wake/command_vad.h.
type CommandVAD struct {
	OnsetMargin    float32
	OnsetMinimum   float32
	KeepMargin     float32
	KeepMinimum    float32
	WakePause      uint32
	WakePauseMax   uint32
	MinEndSilence  uint32
}

func CommandVADPolicy(gentle bool) CommandVAD {
	if gentle {
		return CommandVAD{2.5, -64.0, 1.5, -67.0, 50, 65, 80}
	}
	return CommandVAD{4.5, -59.5, 3.5, -62.0, 35, 48, 0}
}

func (p CommandVAD) EndWindows(requestedMS uint32) uint32 {
	req := uint32(55)
	if requestedMS >= 500 && requestedMS <= 3000 {
		req = (requestedMS + 19) / 20
	}
	if p.MinEndSilence > req {
		return p.MinEndSilence
	}
	return req
}

// VADBandpass is a 1st-order 200 Hz - 3 kHz bandpass at 16 kHz for energy estimation only.
type VADBandpass struct {
	prevX float32
	hpY   float32
	lpY   float32
}

const (
	vadHPAlpha float32 = 0.9272060
	vadLPAlpha float32 = 0.5408727
)

func (b *VADBandpass) Process(x float32) float32 {
	b.hpY = vadHPAlpha * (b.hpY + x - b.prevX)
	b.prevX = x
	b.lpY += vadLPAlpha * (b.hpY - b.lpY)
	return b.lpY
}

// AudioObserver tracks idle noise/speech metrics and capture VAD identically to ESPHome ProximityWake,
// while optionally measuring acoustic-group SNR from an undistorted AEC-only rail.
type AudioObserver struct {
	mu sync.Mutex

	snrOffsetDB float32

	// Primary voice rail (used for command VAD and fallback SNR).
	voiceBP         VADBandpass
	voiceSquares    float64
	voiceSamples    int
	voiceNoiseFloor float32
	voiceSpeechRMS  float32
	recentDB        [RecentPeakWindows]float32
	recentIdx       int
	recentCount     int
	recentPeak      float32

	// Optional secondary AEC-only rail (used for truthful acoustic-group SNR).
	hasSNRRail     bool
	snrBP          VADBandpass
	snrSquares     float64
	snrSamples     int
	snrNoiseFloor  float32
	snrSpeechRMS   float32
	snrRecentDB    [RecentPeakWindows]float32
	snrRecentIdx   int
	snrRecentCount int
	snrRecentPeak  float32

	// Active capture VAD state.
	capturing        bool
	isFollowUp       bool
	gentleVAD        bool
	endSilenceWin    uint32
	captureWindows   uint32
	onsetWindows     uint32
	quietWindows     uint32
	keepRun          uint32
	heardSpeech      bool
	capturePeakDBFS  float32
	vadState         VADState
}

func NewAudioObserver(snrOffsetDB float64) *AudioObserver {
	return &AudioObserver{
		snrOffsetDB:     float32(snrOffsetDB),
		voiceNoiseFloor: -60.0,
		voiceSpeechRMS:  -90.0,
		recentPeak:      -60.0,
		snrNoiseFloor:   -60.0,
		snrSpeechRMS:    -90.0,
		snrRecentPeak:   -60.0,
		capturePeakDBFS: -90.0,
		endSilenceWin:   55,
	}
}

func (o *AudioObserver) StartCapture(isFollowUp, gentle bool, requestedVADMS uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.capturing = true
	o.isFollowUp = isFollowUp
	o.gentleVAD = gentle
	o.endSilenceWin = CommandVADPolicy(gentle).EndWindows(requestedVADMS)
	o.voiceSquares = 0
	o.voiceSamples = 0
	o.captureWindows = 0
	o.onsetWindows = 0
	o.quietWindows = 0
	o.keepRun = 0
	o.heardSpeech = false
	o.capturePeakDBFS = -90.0
	o.vadState = VADQuiet
}

func (o *AudioObserver) StopCapture() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.capturing = false
	o.voiceSquares = 0
	o.voiceSamples = 0
	o.recentIdx = 0
	o.recentCount = 0
	o.recentPeak = o.voiceNoiseFloor
	o.snrRecentIdx = 0
	o.snrRecentCount = 0
	o.snrRecentPeak = o.snrNoiseFloor
	o.vadState = VADQuiet
}

// ObserveSNRRail updates the AEC-only rail used for acoustic-group SNR reporting when idle.
func (o *AudioObserver) ObserveSNRRail(pcm []byte) {
	if len(pcm) < 2 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.capturing {
		return
	}
	o.hasSNRRail = true
	for i := 0; i+1 < len(pcm); i += 2 {
		s := float32(int16(binary.LittleEndian.Uint16(pcm[i : i+2])))
		y := o.snrBP.Process(s)
		o.snrSquares += float64(y) * float64(y)
		o.snrSamples++
		if o.snrSamples != WindowSamples {
			continue
		}
		energy := o.snrSquares / (float64(WindowSamples) * 32768.0 * 32768.0)
		if energy < 1e-9 {
			energy = 1e-9
		}
		dbfs := float32(10.0 * math.Log10(energy))
		o.snrSquares = 0
		o.snrSamples = 0
		rate := float32(0.002)
		if dbfs < o.snrNoiseFloor {
			rate = 0.025
		}
		o.snrNoiseFloor += rate * (dbfs - o.snrNoiseFloor)
		speechRate := float32(0.06)
		if dbfs > o.snrSpeechRMS {
			speechRate = 0.55
		}
		o.snrSpeechRMS += speechRate * (dbfs - o.snrSpeechRMS)
		o.pushSNRRecentPeakLocked(dbfs)
	}
}

// ObserveVoice feeds 16 kHz mono PCM16 into idle energy tracking or active capture VAD.
func (o *AudioObserver) ObserveVoice(pcm []byte, allowWakeOnly bool) VADState {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := 0; i+1 < len(pcm); i += 2 {
		s := float32(int16(binary.LittleEndian.Uint16(pcm[i : i+2])))
		y := o.voiceBP.Process(s)
		o.voiceSquares += float64(y) * float64(y)
		o.voiceSamples++
		if o.voiceSamples != WindowSamples {
			continue
		}
		energy := o.voiceSquares / (float64(WindowSamples) * 32768.0 * 32768.0)
		if energy < 1e-9 {
			energy = 1e-9
		}
		dbfs := float32(10.0 * math.Log10(energy))
		o.voiceSquares = 0
		o.voiceSamples = 0

		if !o.capturing {
			rate := float32(0.002)
			if dbfs < o.voiceNoiseFloor {
				rate = 0.025
			}
			o.voiceNoiseFloor += rate * (dbfs - o.voiceNoiseFloor)
			speechRate := float32(0.06)
			if dbfs > o.voiceSpeechRMS {
				speechRate = 0.55
			}
			o.voiceSpeechRMS += speechRate * (dbfs - o.voiceSpeechRMS)
			o.pushRecentPeakLocked(dbfs)
			continue
		}

		o.captureWindows++
		if dbfs > o.capturePeakDBFS {
			o.capturePeakDBFS = dbfs
		}
		guard := uint32(WakeTailGuardWindows)
		onsetNeeded := uint32(SpeechOnsetWindows)
		if o.isFollowUp {
			guard = 0
			onsetNeeded = FollowUpOnsetWindows
		}
		policy := CommandVADPolicy(o.gentleVAD)
		onsetThreshold := max(o.voiceNoiseFloor+policy.OnsetMargin, policy.OnsetMinimum)
		keepThreshold := max(o.voiceNoiseFloor+policy.KeepMargin, policy.KeepMinimum)
		if !o.heardSpeech {
			if o.captureWindows > guard && dbfs >= onsetThreshold {
				o.onsetWindows++
				if o.onsetWindows >= onsetNeeded {
					o.heardSpeech = true
					o.quietWindows = 0
					o.keepRun = 0
				}
			} else {
				o.onsetWindows = 0
			}
		} else {
			if dbfs >= keepThreshold {
				o.keepRun++
				if o.keepRun >= 2 {
					o.quietWindows = 0
				}
			} else {
				o.keepRun = 0
				o.quietWindows++
			}
		}

		vad := VADQuiet
		if o.heardSpeech {
			vad = VADSpeech
			if o.quietWindows >= o.endSilenceWin || o.captureWindows >= MaxCaptureWindows {
				vad = VADEnd
			}
		} else {
			hovering := o.onsetWindows > 0 || dbfs >= keepThreshold
			if allowWakeOnly && !o.isFollowUp && o.captureWindows >= policy.WakePause &&
				(!hovering || o.captureWindows >= policy.WakePauseMax) {
				vad = VADWakeOnly
			} else if o.isFollowUp && o.captureWindows >= StartSilenceWindowsFollowUp {
				vad = VADNoSpeech
			}
		}
		o.vadState = vad
		if vad == VADEnd || vad == VADWakeOnly || vad == VADNoSpeech {
			return vad
		}
	}
	return o.vadState
}

func (o *AudioObserver) pushRecentPeakLocked(dbfs float32) {
	o.recentDB[o.recentIdx] = dbfs
	o.recentIdx = (o.recentIdx + 1) % RecentPeakWindows
	if o.recentCount < RecentPeakWindows {
		o.recentCount++
	}
	peak := o.recentDB[0]
	for i := 1; i < o.recentCount; i++ {
		if o.recentDB[i] > peak {
			peak = o.recentDB[i]
		}
	}
	o.recentPeak = peak
}

func (o *AudioObserver) pushSNRRecentPeakLocked(dbfs float32) {
	o.snrRecentDB[o.snrRecentIdx] = dbfs
	o.snrRecentIdx = (o.snrRecentIdx + 1) % RecentPeakWindows
	if o.snrRecentCount < RecentPeakWindows {
		o.snrRecentCount++
	}
	peak := o.snrRecentDB[0]
	for i := 1; i < o.snrRecentCount; i++ {
		if o.snrRecentDB[i] > peak {
			peak = o.snrRecentDB[i]
		}
	}
	o.snrRecentPeak = peak
}

func (o *AudioObserver) HasRecentVoice(gentle bool) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	margin := float32(4.5)
	if gentle {
		margin = 3.5
	}
	if o.recentPeak >= max(o.voiceNoiseFloor+margin, -58.0) {
		return true
	}
	if o.hasSNRRail && o.snrRecentPeak >= max(o.snrNoiseFloor+margin, -58.0) {
		return true
	}
	return false
}

func (o *AudioObserver) RecentVoiceStats() (peakDB, floorDB float32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.hasSNRRail && (o.snrRecentPeak-o.snrNoiseFloor) > (o.recentPeak-o.voiceNoiseFloor) {
		return o.snrRecentPeak, o.snrNoiseFloor
	}
	return o.recentPeak, o.voiceNoiseFloor
}

// ClaimMetrics returns (speechRMSdB, noiseFloordB) for acoustic-group arbitration,
// preferring the undistorted AEC-only rail when populated.
func (o *AudioObserver) ClaimMetrics() (speechRMS, noiseFloor float64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.hasSNRRail {
		return float64(o.snrSpeechRMS + o.snrOffsetDB), float64(o.snrNoiseFloor)
	}
	return float64(o.voiceSpeechRMS + o.snrOffsetDB), float64(o.voiceNoiseFloor)
}

func (o *AudioObserver) CaptureStats() (noiseFloor, peak float32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.voiceNoiseFloor, o.capturePeakDBFS
}

// WakeProbeRing retains the trailing 1.6 s of 16 kHz mono PCM16 prior to wake detection.
type WakeProbeRing struct {
	mu        sync.Mutex
	listening bool
	buf       [WakeProbeCapacity]byte
	write     int
	valid     int
	lastAudio time.Time
	frozen    []byte
	now       func() time.Time
}

func NewWakeProbeRing() *WakeProbeRing {
	return &WakeProbeRing{now: time.Now}
}

func (r *WakeProbeRing) Listen(enabled bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listening == enabled {
		return
	}
	r.listening = enabled
	if !enabled {
		r.write = 0
		r.valid = 0
		r.lastAudio = time.Time{}
	}
}

func (r *WakeProbeRing) Feed(pcm []byte) {
	if len(pcm) < 2 {
		return
	}
	pcm = pcm[:len(pcm)&^1]
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.listening {
		return
	}
	now := r.now()
	if !r.lastAudio.IsZero() && now.Sub(r.lastAudio) > WakeProbeMaxGap {
		r.write = 0
		r.valid = 0
	}
	r.lastAudio = now
	if len(pcm) >= WakeProbeCapacity {
		copy(r.buf[:], pcm[len(pcm)-WakeProbeCapacity:])
		r.write = 0
		r.valid = WakeProbeCapacity
		return
	}
	first := min(len(pcm), WakeProbeCapacity-r.write)
	copy(r.buf[r.write:r.write+first], pcm[:first])
	if first < len(pcm) {
		copy(r.buf[:len(pcm)-first], pcm[first:])
	}
	r.write = (r.write + len(pcm)) % WakeProbeCapacity
	r.valid = min(WakeProbeCapacity, r.valid+len(pcm))
}

func (r *WakeProbeRing) Freeze(acousticWake bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = nil
	if !acousticWake || r.valid == 0 {
		return
	}
	if !r.lastAudio.IsZero() && r.now().Sub(r.lastAudio) > WakeProbeMaxGap {
		r.write = 0
		r.valid = 0
		return
	}
	out := make([]byte, r.valid)
	if r.valid == WakeProbeCapacity && r.write != 0 {
		n := copy(out, r.buf[r.write:])
		copy(out[n:], r.buf[:r.write])
	} else {
		start := (r.write + WakeProbeCapacity - r.valid) % WakeProbeCapacity
		first := min(r.valid, WakeProbeCapacity-start)
		copy(out[:first], r.buf[start:start+first])
		if first < r.valid {
			copy(out[first:], r.buf[:r.valid-first])
		}
	}
	r.frozen = out
}

func (r *WakeProbeRing) Take(granted bool) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.frozen
	r.frozen = nil
	if !granted {
		return nil
	}
	return out
}
