package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/config"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/hardware"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/nodelink"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/playback"
	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/wake"
)

func main() {
	cfgPath := flag.String("config", "", "Path to satellite YAML configuration file")
	checkOnly := flag.Bool("check-config", false, "Validate configuration and exit")
	probeAFE := flag.Duration("probe-afe", 0, "Run non-destructive live AFE/wake diagnostic for this duration (e.g. 5s) and exit")
	probeClip := flag.String("probe-audioclip", "", "Play a local 16 kHz mono WAV through Sonos AudioClip and exit")
	probeLED := flag.Bool("probe-led", false, "Cycle Sonos status LED patterns (listening/thinking/responding/warn/offline/idle) and restore stock baseline")
	logLevel := flag.String("log-level", "info", "Log level: debug, info, warn, error")
	logFile := flag.String("log-file", "", "Optional size-capped rotating log file path for Go logs (separates from C library stdout/stderr)")
	logMaxBytes := flag.Int64("log-max-bytes", 512*1024, "Max bytes per log file before rotating to <log-file>.1")
	flag.Parse()

	closeLog := configureLogging(*logLevel, *logFile, *logMaxBytes)
	defer closeLog()
	if *cfgPath == "" {
		slog.Error("-config is required")
		os.Exit(2)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		slog.Error("load config failed", "error", err)
		os.Exit(1)
	}
	if *checkOnly {
		fmt.Printf("OK: node=%s board=%s audio=%s playback=%s\n",
			cfg.Node.NodeID, cfg.Node.Board, cfg.Audio.Backend, cfg.Playback.Backend)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *probeClip != "" {
		if err := runProbeAudioClip(ctx, cfg, *probeClip); err != nil {
			slog.Error("probe-audioclip failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if *probeLED {
		if err := runProbeLED(ctx, cfg); err != nil {
			slog.Error("probe-led failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if *probeAFE > 0 {
		if err := runProbeAFE(ctx, cfg, *probeAFE); err != nil {
			slog.Error("probe-afe failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := runDaemon(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("satellite exited with error", "error", err)
		os.Exit(1)
	}
}

type rotatingFileWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	f        *os.File
	size     int64
}

func newRotatingFileWriter(path string, maxBytes int64) (*rotatingFileWriter, error) {
	if maxBytes <= 0 {
		maxBytes = 512 * 1024
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	var sz int64
	if st, err := f.Stat(); err == nil {
		sz = st.Size()
	}
	return &rotatingFileWriter{path: path, maxBytes: maxBytes, f: f, size: sz}, nil
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, os.ErrClosed
	}
	if w.size+int64(len(p)) > w.maxBytes && w.size > 0 {
		_ = w.f.Close()
		_ = os.Rename(w.path, w.path+".1")
		f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			w.f = nil
			return 0, err
		}
		w.f = f
		w.size = 0
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

func configureLogging(level, logFile string, maxBytes int64) func() {
	lvl := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	var out io.Writer = os.Stderr
	cleanup := func() {}
	if path := strings.TrimSpace(logFile); path != "" {
		if rw, err := newRotatingFileWriter(path, maxBytes); err == nil {
			out = rw
			cleanup = func() { _ = rw.Close() }
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: lvl})))
	return cleanup
}

func openAudioSource(cfg config.AudioConfig) (hardware.AudioSource, error) {
	switch cfg.Backend {
	case "sonos_beam_gen2":
		return hardware.NewSonosBeamSource(cfg)
	case "wav":
		return hardware.NewWAVSource(cfg.WAVPath, 256, true)
	default:
		return nil, fmt.Errorf("audio backend %q not implemented in this build", cfg.Backend)
	}
}

func openLEDSink(cfg config.LEDConfig) hardware.LEDSink {
	switch cfg.Backend {
	case "sonos_ledmgr":
		led, err := hardware.NewSonosLedmgrSink(cfg.LibraryPath, cfg.IdleMode)
		if err != nil {
			slog.Warn("sonos_ledmgr LED open failed; falling back to read-only LED sink", "error", err)
			return hardware.NewSonosReadOnlyLEDSink("")
		}
		slog.Info("opened Sonos sonosledmgrd LED sink", "idle_mode", cfg.IdleMode)
		return led
	case "sonos_ledmgr_readonly":
		return hardware.NewSonosReadOnlyLEDSink("")
	default:
		return hardware.NoopLEDSink{}
	}
}

func runProbeLED(ctx context.Context, cfg config.Config) error {
	led, err := hardware.NewSonosLedmgrSink(cfg.LED.LibraryPath, cfg.LED.IdleMode)
	if err != nil {
		return err
	}
	defer func() {
		_ = led.Close()
		ro := hardware.NewSonosReadOnlyLEDSink("")
		fmt.Printf("PROBE_LED restored:\n%s\n", ro.ReadStatus())
	}()

	ro := hardware.NewSonosReadOnlyLEDSink("")
	states := []hardware.LEDState{
		hardware.LEDListening,
		hardware.LEDThinking,
		hardware.LEDResponding,
		hardware.LEDWarn,
		hardware.LEDOffline,
		hardware.LEDIdle,
	}
	for _, st := range states {
		led.SetState(st)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1200 * time.Millisecond):
		}
		fmt.Printf("PROBE_LED state=%s status=%s\n", st.String(), strings.ReplaceAll(ro.ReadStatus(), "\n", " "))
	}
	return nil
}

func openPlaybackSink(cfg config.PlaybackConfig) (playback.Sink, error) {
	cues, err := playback.LoadCues(cfg.Cues)
	if err != nil {
		return nil, err
	}
	switch cfg.Backend {
	case "sonos_audioclip":
		return playback.NewSonosAudioClipSink(playback.SonosAudioClipConfig{
			InfoURL:          cfg.InfoURL,
			APIBaseURL:       cfg.APIBaseURL,
			APIKey:           cfg.APIKey,
			AppID:            cfg.AppID,
			PlayerID:         cfg.PlayerID,
			StreamBindAddr:   cfg.StreamBindAddr,
			StreamPublicHost: cfg.StreamPublicHost,
			TTSGain:          cfg.TTSGain,
			CueGain:          cfg.CueGain,
			Cues:             cues,
		})
	case "noop":
		return playback.NewNoopSink(cues), nil
	default:
		return nil, fmt.Errorf("unsupported playback backend %q", cfg.Backend)
	}
}

func openWakeDetector(cfg config.WakeConfig, beams int) (*wake.MultiBeamDetector, error) {
	if cfg.ModelPath == "" {
		return nil, errors.New("wake.model_path is required")
	}
	var bank []byte
	if cfg.PersonalBankPath != "" {
		var err error
		bank, err = os.ReadFile(cfg.PersonalBankPath)
		if err != nil {
			return nil, fmt.Errorf("read personal_bank_path %q: %w", cfg.PersonalBankPath, err)
		}
	}
	backends := make([]wake.Backend, beams)
	for i := range beams {
		b, err := wake.NewTFLMBackendFromFile(cfg.ModelPath, cfg.TensorArenaBytes)
		if err != nil {
			for j := range i {
				_ = backends[j].Close()
			}
			return nil, err
		}
		backends[i] = b
	}
	det, err := wake.NewMultiBeamDetector(
		backends,
		cfg.QuantizedCutoff(),
		uint8(cfg.CandidateCutoff),
		cfg.SlidingWindowSize,
		bank,
	)
	if err != nil {
		for _, b := range backends {
			_ = b.Close()
		}
		return nil, err
	}
	return det, nil
}

func runProbeAudioClip(ctx context.Context, cfg config.Config, wavPath string) error {
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		return err
	}
	pcm, err := playback.ParsePCM16WAV(raw)
	if err != nil {
		return err
	}
	sink, err := openPlaybackSink(cfg.Playback)
	if err != nil {
		return err
	}
	defer func() { _ = sink.Close() }()

	t0 := time.Now()
	st, err := sink.StartStream(ctx, cfg.Playback.CuePriority, 100)
	if err != nil {
		return err
	}
	for off := 0; off < len(pcm); off += 3200 {
		end := min(len(pcm), off+3200)
		if err := st.WritePCM16(pcm[off:end]); err != nil {
			return err
		}
	}
	if err := st.Finish(ctx); err != nil {
		return err
	}
	fmt.Printf("OK: played %d PCM bytes (%.2fs) via AudioClip in %dms\n",
		len(pcm), float64(len(pcm))/float64(playback.BytesPerSec), time.Since(t0).Milliseconds())
	return nil
}

func runProbeAFE(ctx context.Context, cfg config.Config, dur time.Duration) error {
	src, err := openAudioSource(cfg.Audio)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	var det *wake.MultiBeamDetector
	if cfg.Wake.ModelPath != "" {
		det, err = openWakeDetector(cfg.Wake, src.BeamCount())
		if err != nil {
			return fmt.Errorf("open wake detector: %w", err)
		}
		defer func() { _ = det.Close() }()
	}

	probeCtx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()

	var (
		frames        int
		sumProcUS     uint64
		maxProcUS     uint64
		sumMic        [4]float64
		sumRef        [5]float64
		sumOut        [5]float64
		peakOut       [5]float32
		mutedFrames   int
		wakeEvents    int
		maxWakeProb   uint8
		lastXruns     uint64
	)
	type statsProvider interface{ LastStats() hardware.BeamFrameStats }
	sp, hasStats := src.(statsProvider)

	for {
		frame, err := src.ReadFrame(probeCtx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		frames++
		if frame.Muted {
			mutedFrames++
		}
		if hasStats {
			st := sp.LastStats()
			sumProcUS += st.AFEProcUS
			if st.AFEProcUS > maxProcUS {
				maxProcUS = st.AFEProcUS
			}
			lastXruns = st.Xruns
			for i := range 4 {
				sumMic[i] += float64(st.RawMicRMS[i])
			}
			for i := range 5 {
				sumRef[i] += float64(st.RefRMS[i])
				sumOut[i] += float64(st.AFEOutRMS[i])
				if st.AFEOutPeak[i] > peakOut[i] {
					peakOut[i] = st.AFEOutPeak[i]
				}
			}
		}
		if det != nil {
			ev, hit, err := det.ProcessBeams(frame.VoiceBeams)
			if err != nil {
				return err
			}
			if hit {
				wakeEvents++
				if ev.Probability > maxWakeProb {
					maxWakeProb = ev.Probability
				}
				slog.Info("probe wake event", "frame", frames, "beam", ev.BeamIndex,
					"prob", ev.Probability, "candidate", ev.Candidate, "personal", ev.PersonalMatch)
			}
		}
	}
	if frames == 0 {
		return errors.New("no frames captured")
	}
	fmt.Printf("PROBE_AFE frames=%d muted=%d xruns=%d avg_afe_us=%d max_afe_us=%d rtf=%.3f wake_events=%d max_wake_prob=%d\n",
		frames, mutedFrames, lastXruns, sumProcUS/uint64(frames), maxProcUS,
		float64(sumProcUS)/float64(uint64(frames)*16000), wakeEvents, maxWakeProb)
	if hasStats {
		fmt.Printf("  raw_mic_rms = [%.5f, %.5f, %.5f, %.5f]\n",
			sumMic[0]/float64(frames), sumMic[1]/float64(frames), sumMic[2]/float64(frames), sumMic[3]/float64(frames))
		fmt.Printf("  ref_drv_rms = [%.5f, %.5f, %.5f, %.5f, %.5f]\n",
			sumRef[0]/float64(frames), sumRef[1]/float64(frames), sumRef[2]/float64(frames), sumRef[3]/float64(frames), sumRef[4]/float64(frames))
		fmt.Printf("  afe_out_rms = [%.5f, %.5f, %.5f | aec_only: %.5f, %.5f]\n",
			sumOut[0]/float64(frames), sumOut[1]/float64(frames), sumOut[2]/float64(frames), sumOut[3]/float64(frames), sumOut[4]/float64(frames))
		fmt.Printf("  afe_out_pk  = [%.5f, %.5f, %.5f | aec_only: %.5f, %.5f]\n",
			peakOut[0], peakOut[1], peakOut[2], peakOut[3], peakOut[4])
	}
	return nil
}

func runDaemon(ctx context.Context, cfg config.Config) error {
	src, err := openAudioSource(cfg.Audio)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	sink, err := openPlaybackSink(cfg.Playback)
	if err != nil {
		return err
	}
	defer func() { _ = sink.Close() }()

	led := openLEDSink(cfg.LED)
	defer func() { _ = led.Close() }()

	det, err := openWakeDetector(cfg.Wake, src.BeamCount())
	if err != nil {
		return err
	}
	defer func() { _ = det.Close() }()

	client, err := nodelink.NewClient(cfg, sink, led)
	if err != nil {
		return err
	}

	netCtx, cancelNet := context.WithCancel(ctx)
	defer cancelNet()
	netErrCh := make(chan error, 1)
	go func() {
		netErrCh <- client.Run(netCtx)
	}()

	slog.Info("family-agent Linux satellite running",
		"node_id", cfg.Node.NodeID, "board", cfg.Node.Board,
		"beams", src.BeamCount(), "local_cues", sink.LocalCues())

	const (
		bargeInArmDelay   = 150 * time.Millisecond
		idleRearmDelay    = 80 * time.Millisecond
		candidateHoldoff  = 180 * time.Millisecond
		postWakeResetHold = 250 * time.Millisecond
	)
	var (
		wasMuted           bool
		unmuteSettleFrames int
		wakeArmed          bool
		prevPhase          = nodelink.PhaseIdle
		armAfter           time.Time
		pendingCandidate   *wake.Event
		candidateDue       time.Time
	)
	resetWake := func(delay time.Duration) {
		det.Reset()
		wakeArmed = false
		pendingCandidate = nil
		if delay > 0 {
			armAfter = time.Now().Add(delay)
		} else {
			armAfter = time.Time{}
		}
	}

	for {
		frame, err := src.ReadFrame(ctx)
		if err != nil {
			cancelNet()
			<-netErrCh
			if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if frame.Muted {
			client.FeedAudio(frame.VoiceBeams, frame.SNRPCM, true)
			if !wasMuted {
				resetWake(0)
				wasMuted = true
			}
			continue
		}
		if wasMuted {
			wasMuted = false
			unmuteSettleFrames = 12 // ~192 ms settle after physical mic unmute
			resetWake(0)
		}
		if unmuteSettleFrames > 0 {
			unmuteSettleFrames--
			continue
		}
		client.FeedAudio(frame.VoiceBeams, frame.SNRPCM, false)

		now := time.Now()
		phase := client.Phase()
		canBarge := client.CanBargeIn()
		wakeEligible := phase == nodelink.PhaseIdle || phase == nodelink.PhaseClaiming || canBarge

		if !wakeEligible {
			if wakeArmed || pendingCandidate != nil {
				resetWake(0)
			}
			prevPhase = phase
			continue
		}

		// Reset TFLite Micro streaming state on every phase re-entry so a paused
		// detector can never replay the tail of an earlier wake utterance.
		if phase != prevPhase {
			if canBarge {
				resetWake(bargeInArmDelay)
			} else if phase == nodelink.PhaseIdle && prevPhase != nodelink.PhaseClaiming {
				resetWake(idleRearmDelay)
			} else if phase != nodelink.PhaseIdle {
				pendingCandidate = nil
			}
			prevPhase = phase
		}

		if pendingCandidate != nil {
			if phase != nodelink.PhaseIdle {
				pendingCandidate = nil
			} else if !now.Before(candidateDue) {
				cand := *pendingCandidate
				pendingCandidate = nil
				client.OnWake(cand)
				prevPhase = client.Phase()
			}
		}

		if !armAfter.IsZero() && now.Before(armAfter) {
			continue
		}
		wakeArmed = true

		ev, hit, err := det.ProcessBeams(frame.VoiceBeams)
		if err != nil {
			slog.Error("wake detector error", "error", err)
			resetWake(idleRearmDelay)
			continue
		}
		if !hit {
			continue
		}
		if ev.Candidate {
			if phase == nodelink.PhaseIdle && pendingCandidate == nil {
				c := ev
				pendingCandidate = &c
				candidateDue = now.Add(candidateHoldoff)
			}
			continue
		}
		pendingCandidate = nil
		if client.OnWake(ev) {
			// Clear all beams' TFLM streaming ring buffers and PersonalWake state immediately
			// so neither sibling beams nor residual conv activations can re-fire on the tail.
			resetWake(postWakeResetHold)
			prevPhase = client.Phase()
		}
	}
}
