//go:build !cgo || !linux

package hardware

import "errors"

func NewSonosLedmgrSink(_, _ string) (LEDSink, error) {
	return nil, errors.New("sonos_ledmgr backend requires CGO on Linux")
}
