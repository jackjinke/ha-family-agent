//go:build !linux || !cgo

package hardware

import (
	"errors"

	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/config"
)

func NewSonosBeamSource(config.AudioConfig) (AudioSource, error) {
	return nil, errors.New("sonos_beam_gen2 backend requires Linux with CGO enabled")
}
