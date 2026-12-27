//go:build speaker_helper

// speaker-embed runs local Sherpa-ONNX models: a speaker embedding extractor
// (one-shot JSON on stdin or persistent NDJSON with --daemon) and, optionally in
// daemon mode, a SenseVoice offline recognizer for short wake-probe verification.
package main

/*
#cgo LDFLAGS: -lsherpa-onnx-c-api
#include <stdlib.h>
#include <sherpa-onnx/c-api/c-api.h>
*/
import "C"

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"unsafe"
)

const (
	sampleRate           = 16000
	maxSamples           = 60 * sampleRate
	maxTranscribeSamples = 15 * sampleRate
	minTranscribeSamples = 3 * sampleRate / 10 // 0.3 s
	maxRequestBytes      = (maxSamples*2+2)/3*4 + 2048
	maxModelBytes        = 512 * 1024 * 1024
	maxEmbeddingDim      = 4096
	energyFrame          = sampleRate / 50
	minActiveFrames      = 15
	strongFrameStd       = 0.005
	quietFrameStdFloor   = 0.0015
	quietSpeechOverNoise = 2.5
)

type cliConfig struct {
	daemon     bool
	modelPath  string
	modelSHA   string
	asrModel   string
	asrTokens  string
	asrSHA     string
	asrLang    string
	asrThreads int
	vadModel   string
	vadSHA     string
}

type helperRequest struct {
	Op                    string `json:"op,omitempty"`
	PCM16                 []byte `json:"pcm16_b64"`
	SampleRate            int    `json:"sample_rate"`
	TranscribeIfSilenceMS int    `json:"transcribe_if_silence_ms,omitempty"`
}

type endpointResult struct {
	SpeechDetected    bool   `json:"speech_detected"`
	SpeechMS          int    `json:"speech_ms"`
	LastSpeechEndMS   int    `json:"last_speech_end_ms"`
	TrailingSilenceMS int    `json:"trailing_silence_ms"`
	DurationMS        int    `json:"duration_ms"`
	Text              string `json:"text,omitempty"`
}

type helperEngine struct {
	extractor   *C.SherpaOnnxSpeakerEmbeddingExtractor
	dim         int
	spkVersion  string
	spkFile     *os.File
	recognizer  *C.SherpaOnnxOfflineRecognizer
	asrVersion  string
	asrFile     *os.File
	vad         *C.SherpaOnnxVoiceActivityDetector
	vadFile     *os.File
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parseArgs(args []string) (cliConfig, error) {
	cfg := cliConfig{asrLang: "zh", asrThreads: 2}
	var pos []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--daemon":
			cfg.daemon = true
		case "--asr-model":
			i++
			if i >= len(args) {
				return cfg, errors.New("--asr-model requires a path")
			}
			cfg.asrModel = args[i]
		case "--asr-tokens":
			i++
			if i >= len(args) {
				return cfg, errors.New("--asr-tokens requires a path")
			}
			cfg.asrTokens = args[i]
		case "--asr-sha256":
			i++
			if i >= len(args) {
				return cfg, errors.New("--asr-sha256 requires a digest")
			}
			cfg.asrSHA = args[i]
		case "--asr-lang":
			i++
			if i >= len(args) {
				return cfg, errors.New("--asr-lang requires a language code")
			}
			cfg.asrLang = args[i]
		case "--asr-threads":
			i++
			if i >= len(args) {
				return cfg, errors.New("--asr-threads requires an integer")
			}
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 || n > 8 {
				return cfg, errors.New("--asr-threads must be between 1 and 8")
			}
			cfg.asrThreads = n
		case "--vad-model":
			i++
			if i >= len(args) {
				return cfg, errors.New("--vad-model requires a path")
			}
			cfg.vadModel = args[i]
		case "--vad-sha256":
			i++
			if i >= len(args) {
				return cfg, errors.New("--vad-sha256 requires a digest")
			}
			cfg.vadSHA = args[i]
		default:
			if strings.HasPrefix(args[i], "--") {
				return cfg, fmt.Errorf("unknown flag %q", args[i])
			}
			pos = append(pos, args[i])
		}
	}
	if len(pos) != 2 {
		return cfg, errors.New("usage: embed [--daemon] /path/to/model.onnx sha256 [--asr-model m --asr-tokens t --asr-sha256 hex]")
	}
	cfg.modelPath, cfg.modelSHA = pos[0], pos[1]
	hasASR := cfg.asrModel != "" || cfg.asrTokens != "" || cfg.asrSHA != ""
	if hasASR && (cfg.asrModel == "" || cfg.asrTokens == "" || cfg.asrSHA == "") {
		return cfg, errors.New("--asr-model, --asr-tokens, and --asr-sha256 must be provided together")
	}
	if hasASR && !cfg.daemon {
		return cfg, errors.New("--asr-* flags require --daemon")
	}
	hasVAD := cfg.vadModel != "" || cfg.vadSHA != ""
	if hasVAD && (cfg.vadModel == "" || cfg.vadSHA == "") {
		return cfg, errors.New("--vad-model and --vad-sha256 must be provided together")
	}
	if hasVAD && !cfg.daemon {
		return cfg, errors.New("--vad-* flags require --daemon")
	}
	return cfg, nil
}

func run() error {
	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		return err
	}
	if !cfg.daemon {
		return runOneShot(cfg)
	}
	eng, err := newEngine(cfg)
	if err != nil {
		return err
	}
	defer eng.close()
	return runDaemon(eng)
}

func runOneShot(cfg cliConfig) error {
	input := &io.LimitedReader{R: os.Stdin, N: maxRequestBytes + 1}
	dec := json.NewDecoder(input)
	dec.DisallowUnknownFields()
	var req helperRequest
	if err := dec.Decode(&req); err != nil {
		return errors.New("invalid speaker embedding request")
	}
	if _, err := dec.Token(); err != io.EOF || input.N == 0 {
		return errors.New("trailing data or oversized speaker embedding request")
	}
	samples, err := validateAndSignal(req)
	if err != nil {
		return err
	}
	eng, err := newEngine(cfg)
	if err != nil {
		return err
	}
	defer eng.close()
	vec, err := eng.embed(samples)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Embedding    []float32 `json:"embedding"`
		ModelVersion string    `json:"model_version"`
	}{vec, eng.spkVersion})
}

func runDaemon(eng *helperEngine) error {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), maxRequestBytes)
	writer := bufio.NewWriter(os.Stdout)
	enc := json.NewEncoder(writer)
	writeErr := func(msg string) error {
		if err := enc.Encode(struct {
			Error string `json:"error"`
		}{msg}); err != nil {
			return err
		}
		return writer.Flush()
	}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		var req helperRequest
		if err := dec.Decode(&req); err != nil {
			if err := writeErr("invalid request JSON"); err != nil {
				return err
			}
			continue
		}
		if _, err := dec.Token(); err != io.EOF {
			if err := writeErr("trailing data in request"); err != nil {
				return err
			}
			continue
		}
		switch req.Op {
		case "ping":
			if err := enc.Encode(struct {
				OK           bool   `json:"ok"`
				ModelVersion string `json:"model_version"`
				ASRReady     bool   `json:"asr_ready"`
				VADReady     bool   `json:"vad_ready"`
			}{true, eng.spkVersion, eng.recognizer != nil, eng.vad != nil}); err != nil {
				return err
			}
			if err := writer.Flush(); err != nil {
				return err
			}
		case "", "embed":
			samples, err := validateAndSignal(req)
			if err != nil {
				if err := writeErr(err.Error()); err != nil {
					return err
				}
				continue
			}
			vec, err := eng.embed(samples)
			if err != nil {
				if err := writeErr(err.Error()); err != nil {
					return err
				}
				continue
			}
			if err := enc.Encode(struct {
				Embedding    []float32 `json:"embedding"`
				ModelVersion string    `json:"model_version"`
			}{vec, eng.spkVersion}); err != nil {
				return err
			}
			if err := writer.Flush(); err != nil {
				return err
			}
		case "transcribe":
			if eng.recognizer == nil {
				if err := writeErr("ASR model is not configured"); err != nil {
					return err
				}
				continue
			}
			samples, err := pcmForTranscribe(req)
			if err != nil {
				if err := writeErr(err.Error()); err != nil {
					return err
				}
				continue
			}
			text, err := eng.transcribe(samples)
			if err != nil {
				if err := writeErr(err.Error()); err != nil {
					return err
				}
				continue
			}
			if err := enc.Encode(struct {
				Text         string `json:"text"`
				ModelVersion string `json:"model_version"`
			}{text, eng.asrVersion}); err != nil {
				return err
			}
			if err := writer.Flush(); err != nil {
				return err
			}
		case "endpoint":
			if eng.vad == nil {
				if err := writeErr("VAD model is not configured"); err != nil {
					return err
				}
				continue
			}
			res, err := eng.checkEndpoint(req)
			if err != nil {
				if err := writeErr(err.Error()); err != nil {
					return err
				}
				continue
			}
			if err := enc.Encode(res); err != nil {
				return err
			}
			if err := writer.Flush(); err != nil {
				return err
			}
		default:
			if err := writeErr("unsupported op"); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func newEngine(cfg cliConfig) (*helperEngine, error) {
	eng := &helperEngine{}
	ok := false
	defer func() {
		if !ok {
			eng.close()
		}
	}()
	spkFile, spkDigest, err := checkedModel(cfg.modelPath, cfg.modelSHA)
	if err != nil {
		return nil, err
	}
	eng.spkFile = spkFile
	ver := C.GoString(C.SherpaOnnxGetVersionStr())
	eng.spkVersion = "sherpa-onnx-" + ver + ":sha256:" + spkDigest

	// Opening the verified file descriptor prevents substitution by a path rename.
	// The operator keeps the model itself read-only to the runtime.
	modelName := C.CString("/proc/self/fd/" + strconv.FormatUint(uint64(spkFile.Fd()), 10))
	defer C.free(unsafe.Pointer(modelName))
	cpu := C.CString("cpu")
	defer C.free(unsafe.Pointer(cpu))
	spkCfg := C.SherpaOnnxSpeakerEmbeddingExtractorConfig{model: modelName, num_threads: 1, provider: cpu}
	eng.extractor = C.SherpaOnnxCreateSpeakerEmbeddingExtractor(&spkCfg)
	if eng.extractor == nil {
		return nil, errors.New("cannot initialize local speaker model")
	}
	eng.dim = int(C.SherpaOnnxSpeakerEmbeddingExtractorDim(eng.extractor))
	if eng.dim < 2 || eng.dim > maxEmbeddingDim {
		return nil, errors.New("invalid speaker model output dimension")
	}

	if cfg.asrModel != "" {
		asrFile, asrDigest, err := checkedModel(cfg.asrModel, cfg.asrSHA)
		if err != nil {
			return nil, fmt.Errorf("asr model: %w", err)
		}
		eng.asrFile = asrFile
		eng.asrVersion = "sherpa-onnx-" + ver + ":sha256:" + asrDigest

		asrName := C.CString("/proc/self/fd/" + strconv.FormatUint(uint64(asrFile.Fd()), 10))
		defer C.free(unsafe.Pointer(asrName))
		tokensName := C.CString(cfg.asrTokens)
		defer C.free(unsafe.Pointer(tokensName))
		lang := C.CString(cfg.asrLang)
		defer C.free(unsafe.Pointer(lang))
		decMethod := C.CString("greedy_search")
		defer C.free(unsafe.Pointer(decMethod))

		var rCfg C.SherpaOnnxOfflineRecognizerConfig
		rCfg.feat_config.sample_rate = sampleRate
		rCfg.feat_config.feature_dim = 80
		rCfg.model_config.sense_voice.model = asrName
		rCfg.model_config.sense_voice.language = lang
		rCfg.model_config.sense_voice.use_itn = 0
		rCfg.model_config.tokens = tokensName
		rCfg.model_config.num_threads = C.int32_t(cfg.asrThreads)
		rCfg.model_config.provider = cpu
		rCfg.decoding_method = decMethod
		eng.recognizer = C.SherpaOnnxCreateOfflineRecognizer(&rCfg)
		if eng.recognizer == nil {
			return nil, errors.New("cannot initialize local ASR model")
		}
	}
	if cfg.vadModel != "" {
		vadFile, _, err := checkedModel(cfg.vadModel, cfg.vadSHA)
		if err != nil {
			return nil, fmt.Errorf("vad model: %w", err)
		}
		eng.vadFile = vadFile
		vadName := C.CString("/proc/self/fd/" + strconv.FormatUint(uint64(vadFile.Fd()), 10))
		defer C.free(unsafe.Pointer(vadName))

		var vCfg C.SherpaOnnxVadModelConfig
		vCfg.silero_vad.model = vadName
		vCfg.silero_vad.threshold = 0.38
		vCfg.silero_vad.min_silence_duration = 0.25
		vCfg.silero_vad.min_speech_duration = 0.25
		vCfg.silero_vad.window_size = 512
		vCfg.silero_vad.max_speech_duration = 15.0
		vCfg.sample_rate = sampleRate
		vCfg.num_threads = 1
		vCfg.provider = cpu
		vCfg.debug = 0
		eng.vad = C.SherpaOnnxCreateVoiceActivityDetector(&vCfg, 30.0)
		if eng.vad == nil {
			return nil, errors.New("cannot initialize local VAD model")
		}
	}
	ok = true
	return eng, nil
}

func (e *helperEngine) close() {
	if e.vad != nil {
		C.SherpaOnnxDestroyVoiceActivityDetector(e.vad)
		e.vad = nil
	}
	if e.vadFile != nil {
		_ = e.vadFile.Close()
		e.vadFile = nil
	}
	if e.recognizer != nil {
		C.SherpaOnnxDestroyOfflineRecognizer(e.recognizer)
		e.recognizer = nil
	}
	if e.asrFile != nil {
		_ = e.asrFile.Close()
		e.asrFile = nil
	}
	if e.extractor != nil {
		C.SherpaOnnxDestroySpeakerEmbeddingExtractor(e.extractor)
		e.extractor = nil
	}
	if e.spkFile != nil {
		_ = e.spkFile.Close()
		e.spkFile = nil
	}
}

func (e *helperEngine) embed(samples []float32) ([]float32, error) {
	stream := C.SherpaOnnxSpeakerEmbeddingExtractorCreateStream(e.extractor)
	if stream == nil {
		return nil, errors.New("cannot create speaker model input stream")
	}
	defer C.SherpaOnnxDestroyOnlineStream(stream)
	C.SherpaOnnxOnlineStreamAcceptWaveform(stream, sampleRate, (*C.float)(unsafe.Pointer(&samples[0])), C.int32_t(len(samples)))
	C.SherpaOnnxOnlineStreamInputFinished(stream)
	if C.SherpaOnnxSpeakerEmbeddingExtractorIsReady(e.extractor, stream) == 0 {
		return nil, errors.New("speaker model did not receive sufficient audio")
	}
	out := C.SherpaOnnxSpeakerEmbeddingExtractorComputeEmbedding(e.extractor, stream)
	if out == nil {
		return nil, errors.New("speaker model produced no embedding")
	}
	defer C.SherpaOnnxSpeakerEmbeddingExtractorDestroyEmbedding(out)
	raw := unsafe.Slice((*float32)(unsafe.Pointer(out)), e.dim)
	vec := make([]float32, e.dim)
	copy(vec, raw)
	var energy float64
	for _, value := range vec {
		energy += float64(value) * float64(value)
	}
	if energy == 0 || math.IsNaN(energy) || math.IsInf(energy, 0) {
		return nil, errors.New("speaker model produced an invalid embedding")
	}
	return vec, nil
}

func (e *helperEngine) transcribe(samples []float32) (string, error) {
	stream := C.SherpaOnnxCreateOfflineStream(e.recognizer)
	if stream == nil {
		return "", errors.New("cannot create ASR stream")
	}
	defer C.SherpaOnnxDestroyOfflineStream(stream)
	C.SherpaOnnxAcceptWaveformOffline(stream, sampleRate, (*C.float)(unsafe.Pointer(&samples[0])), C.int32_t(len(samples)))
	C.SherpaOnnxDecodeOfflineStream(e.recognizer, stream)
	res := C.SherpaOnnxGetOfflineStreamResult(stream)
	if res == nil {
		return "", errors.New("ASR model produced no result")
	}
	defer C.SherpaOnnxDestroyOfflineRecognizerResult(res)
	if res.text == nil {
		return "", nil
	}
	return strings.TrimSpace(C.GoString(res.text)), nil
}

// checkEndpoint runs hardware-agnostic causal AGC + Silero VAD v5 across raw
// 16 kHz PCM16, and optionally runs local SenseVoice ASR in the same round-trip
// when trailing silence crosses transcribe_if_silence_ms.
func (e *helperEngine) checkEndpoint(req helperRequest) (endpointResult, error) {
	if req.SampleRate != sampleRate || len(req.PCM16)%2 != 0 || len(req.PCM16) < minTranscribeSamples*2 || len(req.PCM16) > maxTranscribeSamples*2 {
		return endpointResult{}, errors.New("expected 0.3–15 seconds of 16 kHz mono PCM16")
	}
	const win = 512 // 32 ms at 16 kHz (Silero VAD v5 native window)
	n := len(req.PCM16) / 2
	nChunks := n / win
	if nChunks == 0 {
		return endpointResult{DurationMS: n * 1000 / sampleRate}, nil
	}

	C.SherpaOnnxVoiceActivityDetectorReset(e.vad)
	envPeak := 0.015
	mainSpeechPeakDB := -90.0
	speechFrames := 0
	lastSpeechEndMS := 0
	var chunk [win]float32

	for ci := range nChunks {
		base := ci * win
		var sumSq, cPeak float64
		for j := range win {
			v := float64(int16(binary.LittleEndian.Uint16(req.PCM16[(base+j)*2:]))) / 32768.0
			chunk[j] = float32(v)
			sumSq += v * v
			if a := math.Abs(v); a > cPeak {
				cPeak = a
			}
		}
		rms := math.Sqrt(sumSq/win + 1e-10)
		db := 20.0 * math.Log10(rms+1e-10)
		if cPeak > envPeak {
			envPeak = 0.35*cPeak + 0.65*envPeak
		} else {
			envPeak = math.Max(0.012, 0.996*envPeak)
		}
		gain := math.Min(0.35/math.Max(envPeak, 0.012), 18.0)
		atten := 1.0
		// Gently suppress very quiet far-background noise (>24 dB below active speaker).
		if speechFrames >= 12 && db < mainSpeechPeakDB-24.0 {
			atten = 0.25
		}
		scale := gain * atten
		for j := range win {
			s := float64(chunk[j]) * scale
			if s > 1.0 {
				s = 1.0
			} else if s < -1.0 {
				s = -1.0
			}
			chunk[j] = float32(s)
		}
		C.SherpaOnnxVoiceActivityDetectorAcceptWaveform(e.vad, (*C.float)(unsafe.Pointer(&chunk[0])), win)
		if C.SherpaOnnxVoiceActivityDetectorDetected(e.vad) != 0 {
			speechFrames++
			if db > mainSpeechPeakDB {
				mainSpeechPeakDB = db
			}
			lastSpeechEndMS = (ci + 1) * 32
		}
	}

	durMS := nChunks * 32
	speechMS := speechFrames * 32
	res := endpointResult{
		SpeechDetected:  speechFrames > 0,
		SpeechMS:        speechMS,
		LastSpeechEndMS: lastSpeechEndMS,
		DurationMS:      durMS,
	}
	if res.SpeechDetected && durMS > lastSpeechEndMS {
		res.TrailingSilenceMS = durMS - lastSpeechEndMS
	}
	if req.TranscribeIfSilenceMS > 0 && res.SpeechDetected && res.SpeechMS >= 550 &&
		res.TrailingSilenceMS >= req.TranscribeIfSilenceMS && e.recognizer != nil {
		if samples, err := pcmForTranscribe(req); err == nil {
			if txt, err := e.transcribe(samples); err == nil {
				res.Text = txt
			}
		}
	}
	return res, nil
}

func validateAndSignal(req helperRequest) ([]float32, error) {
	if req.SampleRate != sampleRate || len(req.PCM16)%2 != 0 || len(req.PCM16) < sampleRate*2 || len(req.PCM16) > maxSamples*2 {
		return nil, errors.New("expected 1–60 seconds of 16 kHz mono PCM16")
	}
	return signal(req.PCM16)
}

func pcmForTranscribe(req helperRequest) ([]float32, error) {
	if req.SampleRate != sampleRate || len(req.PCM16)%2 != 0 || len(req.PCM16) < minTranscribeSamples*2 || len(req.PCM16) > maxTranscribeSamples*2 {
		return nil, errors.New("expected 0.3–15 seconds of 16 kHz mono PCM16")
	}
	n := len(req.PCM16) / 2
	samples := make([]float32, n)
	var peak float64
	for i := range samples {
		v := float64(int16(binary.LittleEndian.Uint16(req.PCM16[i*2:]))) / 32768
		samples[i] = float32(v)
		if a := math.Abs(v); a > peak {
			peak = a
		}
	}
	if peak < 1e-4 {
		return nil, errors.New("insufficient non-silent audio")
	}
	gain := math.Min(0.8/peak, 30.0)
	if gain > 1.01 {
		for i := range samples {
			samples[i] = float32(float64(samples[i]) * gain)
		}
	}
	return samples, nil
}

func signal(pcm []byte) ([]float32, error) {
	samples := make([]float32, len(pcm)/2)
	frameStds := make([]float64, 0, len(samples)/energyFrame)
	var sum, squares float64
	for i := range samples {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768
		samples[i] = float32(v)
		sum += v
		squares += v * v
		if (i+1)%energyFrame == 0 {
			mean := sum / energyFrame
			variance := squares/energyFrame - mean*mean
			if variance < 0 {
				variance = 0
			}
			frameStds = append(frameStds, math.Sqrt(variance))
			sum, squares = 0, 0
		}
	}
	if len(frameStds) < minActiveFrames {
		return nil, errors.New("insufficient non-silent audio for speaker embedding")
	}
	sortedStds := make([]float64, len(frameStds))
	copy(sortedStds, frameStds)
	sort.Float64s(sortedStds)
	// Accept either loud direct speech (strongFrameStd) or far-field speech standing
	// clearly above the clip's own 20th-percentile background floor.
	adaptiveFloor := math.Max(quietFrameStdFloor, sortedStds[len(sortedStds)/5]*quietSpeechOverNoise)
	active := 0
	for _, std := range frameStds {
		if std >= strongFrameStd || std >= adaptiveFloor {
			active++
		}
	}
	if active < minActiveFrames {
		return nil, errors.New("insufficient non-silent audio for speaker embedding")
	}
	return samples, nil
}

func checkedModel(path, expected string) (*os.File, string, error) {
	if _, err := hex.DecodeString(expected); err != nil || len(expected) != sha256.Size*2 {
		return nil, "", errors.New("model SHA-256 must contain 64 hex digits")
	}
	model, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("open model: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = model.Close()
		}
	}()
	st, err := model.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() < 1 || st.Size() > maxModelBytes {
		return nil, "", errors.New("model must be a regular ONNX file below 512 MiB")
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(model, maxModelBytes+1)); err != nil || n != st.Size() {
		return nil, "", errors.New("cannot read complete model")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if digest != expected {
		return nil, "", errors.New("model SHA-256 mismatch")
	}
	ok = true
	return model, digest, nil
}
