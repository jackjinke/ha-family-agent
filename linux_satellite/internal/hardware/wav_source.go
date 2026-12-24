package hardware

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"time"

	"github.com/jackjinke/ha-family-agent/linux_satellite/internal/playback"
)

// WAVSource replays a 16 kHz mono PCM16 WAV file in fixed-size frames (for offline E2E tests).
type WAVSource struct {
	pcm        []int16
	offset     int
	frameSize  int
	pace       time.Duration
	muted      bool
}

func NewWAVSource(path string, frameSize int, realtime bool) (*WAVSource, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pcmBytes, err := playback.ParsePCM16WAV(raw)
	if err != nil {
		return nil, err
	}
	samples := make([]int16, len(pcmBytes)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmBytes[2*i : 2*i+2]))
	}
	if frameSize <= 0 {
		frameSize = 256
	}
	var pace time.Duration
	if realtime {
		pace = time.Duration(frameSize) * time.Second / 16000
	}
	return &WAVSource{
		pcm:       samples,
		frameSize: frameSize,
		pace:      pace,
	}, nil
}

func (s *WAVSource) BeamCount() int { return 1 }

func (s *WAVSource) ReadFrame(ctx context.Context) (Frame, error) {
	if err := ctx.Err(); err != nil {
		return Frame{}, err
	}
	if s.offset >= len(s.pcm) {
		return Frame{}, io.EOF
	}
	if s.pace > 0 {
		t := time.NewTimer(s.pace)
		select {
		case <-ctx.Done():
			t.Stop()
			return Frame{}, ctx.Err()
		case <-t.C:
		}
	}
	end := min(len(s.pcm), s.offset+s.frameSize)
	chunk := make([]int16, end-s.offset)
	copy(chunk, s.pcm[s.offset:end])
	s.offset = end
	return Frame{
		VoiceBeams: [][]int16{chunk},
		SNRPCM:     chunk,
		Muted:      s.muted,
	}, nil
}

func (s *WAVSource) Close() error { return nil }
