//go:build !tflm

package wake

import "errors"

// NewTFLMBackendFromFile requires building with -tags tflm after compiling libwake_tflm.a.
func NewTFLMBackendFromFile(string, int) (Backend, error) {
	return nil, errors.New("TFLite Micro wake backend not compiled in (rebuild with -tags tflm)")
}

func NewTFLMBackend([]byte, int) (Backend, error) {
	return nil, errors.New("TFLite Micro wake backend not compiled in (rebuild with -tags tflm)")
}
