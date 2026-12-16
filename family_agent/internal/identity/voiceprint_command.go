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
	maxVoiceprintOutput      = 128 * 1024
)

// CommandONNXEmbedder delegates embedding extraction to a local executable.
// Its stdin receives {"pcm16_b64":"...","sample_rate":16000}; stdout must return
// {"embedding":[...]} and may include a model_version to attest the loaded model.
// When args includes "--daemon", one persistent worker is kept alive and queried
// with newline-delimited JSON to avoid per-call ONNX runtime initialization.
type CommandONNXEmbedder struct {
	modelVersion string
	command      string
	args         []string
	daemonMode   bool

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

func NewCommandONNXEmbedder(modelVersion, command string, args ...string) *CommandONNXEmbedder {
	cloned := slices.Clone(args)
	return &CommandONNXEmbedder{
		modelVersion: strings.TrimSpace(modelVersion),
		command:      strings.TrimSpace(command),
		args:         cloned,
		daemonMode:   slices.Contains(cloned, "--daemon"),
	}
}

func (e *CommandONNXEmbedder) ModelVersion() string { return e.modelVersion }

func (e *CommandONNXEmbedder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resetDaemonLocked()
	return nil
}

func (e *CommandONNXEmbedder) resetDaemonLocked() {
	if e.stdin != nil {
		_ = e.stdin.Close()
		e.stdin = nil
	}
	if e.cmd != nil {
		if e.cmd.Process != nil {
			_ = e.cmd.Process.Kill()
		}
		_ = e.cmd.Wait()
		e.cmd = nil
	}
	e.stdout = nil
}

func (e *CommandONNXEmbedder) ensureDaemonLocked() error {
	if e.cmd != nil {
		return nil
	}
	cmd := exec.Command(e.command, e.args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	e.cmd = cmd
	e.stdin = stdin
	e.stdout = bufio.NewReaderSize(stdout, maxVoiceprintOutput)
	return nil
}

func (e *CommandONNXEmbedder) callDaemon(ctx context.Context, payload []byte) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.ensureDaemonLocked(); err != nil {
		return nil, err
	}
	type readResult struct {
		line []byte
		err  error
	}
	done := make(chan readResult, 1)
	stdin, stdout := e.stdin, e.stdout
	go func() {
		if _, err := stdin.Write(append(payload, '\n')); err != nil {
			done <- readResult{err: err}
			return
		}
		line, err := stdout.ReadBytes('\n')
		if len(line) > maxVoiceprintOutput {
			done <- readResult{err: errors.New("ONNX helper output exceeds size limit")}
			return
		}
		done <- readResult{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		e.resetDaemonLocked()
		return nil, ctx.Err()
	case res := <-done:
		if res.err != nil {
			e.resetDaemonLocked()
			return nil, res.err
		}
		return bytes.TrimSpace(res.line), nil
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
