package identity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	voiceprintCommandTimeout = 5 * time.Second
	daemonStartupTimeout     = 15 * time.Second
	maxVoiceprintOutput      = 128 * 1024
)

type daemonResponse struct {
	line []byte
	err  error
}

type daemonRequest struct {
	ctx     context.Context
	payload []byte
	resp    chan daemonResponse
}

// CommandONNXEmbedder delegates embedding extraction to a local executable.
// Its stdin receives {"pcm16_b64":"...","sample_rate":16000}; stdout must return
// {"embedding":[...]} and may include a model_version to attest the loaded model.
// When args includes "--daemon", one persistent worker is kept alive and queried
// with newline-delimited JSON to avoid per-call ONNX runtime initialization.
type CommandONNXEmbedder struct {
	modelVersion   string
	command        string
	args           []string
	daemonMode     bool
	startupTimeout time.Duration
	hardTimeout    time.Duration

	mu      sync.Mutex
	closed  bool
	started bool
	reqCh   chan daemonRequest
	stopCh  chan struct{}
	doneCh  chan struct{}
}

func NewCommandONNXEmbedder(modelVersion, command string, args ...string) *CommandONNXEmbedder {
	cloned := slices.Clone(args)
	return &CommandONNXEmbedder{
		modelVersion:   strings.TrimSpace(modelVersion),
		command:        strings.TrimSpace(command),
		args:           cloned,
		daemonMode:     slices.Contains(cloned, "--daemon"),
		startupTimeout: daemonStartupTimeout,
		hardTimeout:    voiceprintCommandTimeout,
	}
}

func (e *CommandONNXEmbedder) ModelVersion() string { return e.modelVersion }

// Warmup starts the persistent --daemon worker asynchronously so ONNX model
// verification and initialization finish before the first latency-sensitive wake.
func (e *CommandONNXEmbedder) Warmup() {
	if !e.daemonMode || e.command == "" {
		return
	}
	_, _, _ = e.ensureWorker()
}

func (e *CommandONNXEmbedder) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	started := e.started
	stopCh := e.stopCh
	doneCh := e.doneCh
	e.mu.Unlock()
	if started {
		close(stopCh)
		<-doneCh
	}
	return nil
}

func (e *CommandONNXEmbedder) ensureWorker() (chan daemonRequest, chan struct{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, errors.New("ONNX daemon closed")
	}
	if !e.started {
		e.reqCh = make(chan daemonRequest)
		e.stopCh = make(chan struct{})
		e.doneCh = make(chan struct{})
		e.started = true
		go e.daemonLoop(e.reqCh, e.stopCh, e.doneCh)
	}
	return e.reqCh, e.stopCh, nil
}

type daemonProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

func (p *daemonProc) kill() {
	if p == nil {
		return
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
		p.stdin = nil
	}
	if p.cmd != nil {
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.cmd.Wait()
		p.cmd = nil
	}
	p.stdout = nil
}

func (p *daemonProc) roundTrip(payload []byte, timeout time.Duration, stopCh <-chan struct{}) ([]byte, error) {
	done := make(chan daemonResponse, 1)
	stdin, stdout := p.stdin, p.stdout
	go func() {
		wire := make([]byte, len(payload)+1)
		copy(wire, payload)
		wire[len(payload)] = '\n'
		if _, err := stdin.Write(wire); err != nil {
			done <- daemonResponse{err: err}
			return
		}
		line, err := stdout.ReadBytes('\n')
		if len(line) > maxVoiceprintOutput {
			done <- daemonResponse{err: errors.New("ONNX helper output exceeds size limit")}
			return
		}
		done <- daemonResponse{line: line, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, res.err
		}
		return bytes.TrimSpace(res.line), nil
	case <-timer.C:
		p.kill()
		<-done
		return nil, context.DeadlineExceeded
	case <-stopCh:
		p.kill()
		<-done
		return nil, errors.New("ONNX daemon closed")
	}
}

func (e *CommandONNXEmbedder) startDaemonProc(stopCh <-chan struct{}) (*daemonProc, error) {
	cmd := exec.Command(e.command, e.args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	proc := &daemonProc{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, maxVoiceprintOutput),
	}
	// Ping completes model SHA-256 verification and ONNX runtime startup once,
	// decoupled from short per-call deadlines (e.g. 800ms Stage-2 wake checks).
	if _, err := proc.roundTrip([]byte(`{"op":"ping"}`), e.startupTimeout, stopCh); err != nil {
		proc.kill()
		return nil, err
	}
	return proc, nil
}

func (e *CommandONNXEmbedder) daemonLoop(reqCh <-chan daemonRequest, stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	var proc *daemonProc
	defer func() {
		proc.kill()
	}()
	// Best-effort initial warm-up; if startup fails, keep serving requests so each
	// caller receives the startup error and can retry once files/models are ready.
	if p, err := e.startDaemonProc(stopCh); err == nil {
		proc = p
	}
	for {
		select {
		case <-stopCh:
			return
		case req := <-reqCh:
			if err := req.ctx.Err(); err != nil {
				req.resp <- daemonResponse{err: err}
				continue
			}
			if proc == nil {
				p, err := e.startDaemonProc(stopCh)
				if err != nil {
					req.resp <- daemonResponse{err: err}
					continue
				}
				proc = p
				if err := req.ctx.Err(); err != nil {
					req.resp <- daemonResponse{err: err}
					continue
				}
			}
			line, err := proc.roundTrip(req.payload, e.hardTimeout, stopCh)
			if err != nil {
				proc.kill()
				proc = nil
			}
			req.resp <- daemonResponse{line: line, err: err}
		}
	}
}

func (e *CommandONNXEmbedder) callDaemon(ctx context.Context, payload []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reqCh, stopCh, err := e.ensureWorker()
	if err != nil {
		return nil, err
	}
	req := daemonRequest{
		ctx:     ctx,
		payload: payload,
		resp:    make(chan daemonResponse, 1),
	}
	select {
	case reqCh <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-stopCh:
		return nil, errors.New("ONNX daemon closed")
	}
	select {
	case res := <-req.resp:
		return res.line, res.err
	case <-ctx.Done():
		// Caller deadline expired (e.g. short Stage-2 wake verify). Keep the
		// worker alive to finish draining this single line within hardTimeout
		// rather than killing and forcing a multi-second ONNX cold restart.
		return nil, ctx.Err()
	case <-stopCh:
		return nil, errors.New("ONNX daemon closed")
	}
}

func (e *CommandONNXEmbedder) Embed(ctx context.Context, pcm16k []byte) ([]float32, error) {
	if e.command == "" || e.modelVersion == "" || e.modelVersion == spectralModelVersion {
		return nil, errors.New("ONNX voiceprint requires a command and an explicit ONNX model version")
	}
	if err := validateVoiceprintPCM(pcm16k); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, voiceprintCommandTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(struct {
		PCM16      []byte `json:"pcm16_b64"`
		SampleRate int    `json:"sample_rate"`
	}{pcm16k, spectralSampleRate})
	if err != nil {
		return nil, err
	}
	var raw []byte
	if e.daemonMode {
		raw, err = e.callDaemon(ctx, payload)
		if err != nil {
			return nil, fmt.Errorf("ONNX voiceprint helper: %w", err)
		}
		var errEnv struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errEnv) == nil && errEnv.Error != "" {
			return nil, fmt.Errorf("ONNX voiceprint helper: %s", errEnv.Error)
		}
	} else {
		cmd := exec.CommandContext(ctx, e.command, e.args...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		cmd.Stdin = bytes.NewReader(payload)
		cmd.WaitDelay = 250 * time.Millisecond
		var stdout voiceprintOutput
		cmd.Stdout = &stdout
		// Do not propagate helper stderr: a broken helper could echo the request audio.
		runErr := cmd.Run()
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ONNX voiceprint helper: %w", err)
		}
		if runErr != nil {
			return nil, fmt.Errorf("ONNX voiceprint helper: %w", runErr)
		}
		raw = stdout.buffer.Bytes()
	}
	return decodeCommandVoiceprint(raw, e.modelVersion)
}

// Transcribe runs the optional offline ASR recognizer loaded inside a --daemon helper.
func (e *CommandONNXEmbedder) Transcribe(ctx context.Context, pcm16k []byte, expectedASRVersion string) (string, error) {
	if !e.daemonMode || e.command == "" {
		return "", errors.New("ONNX helper transcribe requires --daemon mode")
	}
	if len(pcm16k) < spectralSampleRate*2*3/10 || len(pcm16k)%2 != 0 {
		return "", errors.New("wake probe audio too short or misaligned")
	}
	payload, err := json.Marshal(struct {
		Op         string `json:"op"`
		PCM16      []byte `json:"pcm16_b64"`
		SampleRate int    `json:"sample_rate"`
	}{"transcribe", pcm16k, spectralSampleRate})
	if err != nil {
		return "", err
	}
	raw, err := e.callDaemon(ctx, payload)
	if err != nil {
		return "", fmt.Errorf("ONNX ASR helper: %w", err)
	}
	var resp struct {
		Text         string `json:"text"`
		ModelVersion string `json:"model_version"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", errors.New("invalid ONNX ASR response")
	}
	if resp.Error != "" {
		return "", fmt.Errorf("ONNX ASR helper: %s", resp.Error)
	}
	if expectedASRVersion != "" && resp.ModelVersion != expectedASRVersion {
		return "", errors.New("ONNX ASR helper used a different model version")
	}
	return resp.Text, nil
}

// EndpointResult holds Silero VAD timing and optional incremental ASR from the --daemon helper.
type EndpointResult struct {
	SpeechDetected    bool   `json:"speech_detected"`
	SpeechMS          int    `json:"speech_ms"`
	LastSpeechEndMS   int    `json:"last_speech_end_ms"`
	TrailingSilenceMS int    `json:"trailing_silence_ms"`
	DurationMS        int    `json:"duration_ms"`
	Text              string `json:"text"`
}

// CheckEndpoint queries the persistent --daemon helper's Silero VAD v5 (and optionally
// runs SenseVoice ASR inline when trailing silence >= transcribeIfSilenceMS).
func (e *CommandONNXEmbedder) CheckEndpoint(ctx context.Context, pcm16k []byte, transcribeIfSilenceMS int) (EndpointResult, error) {
	if !e.daemonMode || e.command == "" {
		return EndpointResult{}, errors.New("ONNX helper endpoint requires --daemon mode")
	}
	if len(pcm16k) < spectralSampleRate*2*3/10 || len(pcm16k)%2 != 0 {
		return EndpointResult{}, errors.New("endpoint audio too short or misaligned")
	}
	payload, err := json.Marshal(struct {
		Op                    string `json:"op"`
		PCM16                 []byte `json:"pcm16_b64"`
		SampleRate            int    `json:"sample_rate"`
		TranscribeIfSilenceMS int    `json:"transcribe_if_silence_ms,omitempty"`
	}{"endpoint", pcm16k, spectralSampleRate, transcribeIfSilenceMS})
	if err != nil {
		return EndpointResult{}, err
	}
	raw, err := e.callDaemon(ctx, payload)
	if err != nil {
		return EndpointResult{}, fmt.Errorf("ONNX endpoint helper: %w", err)
	}
	var resp struct {
		EndpointResult
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return EndpointResult{}, errors.New("invalid ONNX endpoint response")
	}
	if resp.Error != "" {
		return EndpointResult{}, fmt.Errorf("ONNX endpoint helper: %s", resp.Error)
	}
	return resp.EndpointResult, nil
}

type voiceprintOutput struct{ buffer bytes.Buffer }

func (out *voiceprintOutput) Write(p []byte) (int, error) {
	if len(p) > maxVoiceprintOutput-out.buffer.Len() {
		return 0, errors.New("ONNX voiceprint helper output exceeds size limit")
	}
	return out.buffer.Write(p)
}

func decodeCommandVoiceprint(output []byte, expectedVersion string) ([]float32, error) {
	dec := json.NewDecoder(bytes.NewReader(output))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("invalid ONNX voiceprint response object")
	}
	var vec commandEmbedding
	var hasVersion bool
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid ONNX voiceprint response field")
		}
		switch key {
		case "embedding":
			if vec != nil || dec.Decode(&vec) != nil {
				return nil, errors.New("invalid ONNX voiceprint embedding array")
			}
		case "model_version":
			var version string
			if hasVersion || dec.Decode(&version) != nil || version != expectedVersion {
				return nil, errors.New("ONNX voiceprint helper used a different model version")
			}
			hasVersion = true
		default:
			return nil, errors.New("unexpected ONNX voiceprint response field")
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return nil, errors.New("incomplete ONNX voiceprint response object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data in ONNX voiceprint response")
	}
	if strings.HasPrefix(expectedVersion, "sherpa-onnx-") && !hasVersion {
		return nil, errors.New("sherpa-onnx helper did not report its model version")
	}
	return normalizeL2(vec)
}

// Go's JSON decoder accepts null as a float32 without error. Reject it rather
// than silently introducing zeros into an embedding consumed as identity evidence.
type commandEmbedding []float32

func (v *commandEmbedding) UnmarshalJSON(data []byte) error {
	if len(data) < 3 || data[0] != '[' || data[len(data)-1] != ']' {
		return errors.New("expected nonempty embedding array")
	}
	data = data[1 : len(data)-1]
	for {
		number, rest, more := bytes.Cut(data, []byte{','})
		f, err := strconv.ParseFloat(string(bytes.TrimSpace(number)), 32)
		if err != nil || len(*v) == maxEmbeddingDim {
			return errors.New("invalid embedding component or dimension")
		}
		*v = append(*v, float32(f))
		if !more {
			return nil
		}
		data = rest
	}
}
