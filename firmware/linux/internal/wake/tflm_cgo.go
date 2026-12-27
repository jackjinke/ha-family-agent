//go:build tflm

package wake

/*
#cgo CFLAGS: -I${SRCDIR}/native
#cgo amd64 LDFLAGS: -L${SRCDIR}/native/lib -lwake_tflm_amd64 -lstdc++ -lm
#cgo arm64 LDFLAGS: -L${SRCDIR}/native/lib -lwake_tflm_arm64 -lstdc++ -lm
#include "wake_tflm.h"
*/
import "C"

import (
	"fmt"
	"os"
	"sync"
	"unsafe"
)

// TFLMBackend runs the ESPHome-compatible micro_speech frontend and TFLite Micro
// streaming wake-word interpreter natively via CGO.
type TFLMBackend struct {
	mu    sync.Mutex
	ctx   *C.wake_tflm_ctx_t
	heads int
}

func NewTFLMBackendFromFile(modelPath string, arenaBytes int) (*TFLMBackend, error) {
	raw, err := os.ReadFile(modelPath)
	if err != nil {
		return nil, fmt.Errorf("read wake model %q: %w", modelPath, err)
	}
	return NewTFLMBackend(raw, arenaBytes)
}

func NewTFLMBackend(modelBytes []byte, arenaBytes int) (*TFLMBackend, error) {
	if len(modelBytes) == 0 {
		return nil, fmt.Errorf("empty wake model")
	}
	var ctx *C.wake_tflm_ctx_t
	var heads C.int
	var errBuf [256]C.char
	rc := C.wake_tflm_create(
		(*C.uint8_t)(unsafe.Pointer(&modelBytes[0])),
		C.size_t(len(modelBytes)),
		C.size_t(arenaBytes),
		&ctx,
		&heads,
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		return nil, fmt.Errorf("wake_tflm_create: %s", C.GoString(&errBuf[0]))
	}
	return &TFLMBackend{ctx: ctx, heads: int(heads)}, nil
}

func (b *TFLMBackend) Heads() int { return b.heads }

func (b *TFLMBackend) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx != nil {
		C.wake_tflm_reset(b.ctx)
	}
}

func (b *TFLMBackend) ProcessPCM16(pcm []int16) ([]FrameStep, error) {
	if len(pcm) == 0 {
		return nil, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx == nil {
		return nil, fmt.Errorf("wake backend closed")
	}
	maxSteps := len(pcm)/160 + 8
	cSteps := make([]C.wake_tflm_step_t, maxSteps)
	var count C.size_t
	var errBuf [256]C.char
	rc := C.wake_tflm_process(
		b.ctx,
		(*C.int16_t)(unsafe.Pointer(&pcm[0])),
		C.size_t(len(pcm)),
		&cSteps[0],
		C.size_t(maxSteps),
		&count,
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		return nil, fmt.Errorf("wake_tflm_process: %s", C.GoString(&errBuf[0]))
	}
	out := make([]FrameStep, int(count))
	for i := range int(count) {
		for j := range PersonalFeatures {
			out[i].Features[j] = int8(cSteps[i].features[j])
		}
		out[i].HasScore = cSteps[i].has_score != 0
		out[i].Heads = int(cSteps[i].heads)
		for h := range 3 {
			out[i].Scores[h] = uint8(cSteps[i].scores[h])
		}
	}
	return out, nil
}

func (b *TFLMBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx != nil {
		C.wake_tflm_destroy(b.ctx)
		b.ctx = nil
	}
	return nil
}
