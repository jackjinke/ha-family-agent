package playback

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	SampleRate    = 16000
	Channels      = 1
	BitsPerSample = 16
	BytesPerSec   = SampleRate * Channels * (BitsPerSample / 8)
)

// StreamingWAVHeader returns a 44-byte RIFF/WAVE header with unknown data size (0xFFFFFFFF)
// suitable for HTTP Transfer-Encoding: chunked streaming playback.
func StreamingWAVHeader(sampleRate, channels, bitsPerSample uint32) [44]byte {
	var h [44]byte
	copy(h[0:4], "RIFF")
	binary.LittleEndian.PutUint32(h[4:8], 0xFFFFFFFF)
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	binary.LittleEndian.PutUint32(h[16:20], 16)
	binary.LittleEndian.PutUint16(h[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(h[22:24], uint16(channels))
	binary.LittleEndian.PutUint32(h[24:28], sampleRate)
	blockAlign := channels * (bitsPerSample / 8)
	binary.LittleEndian.PutUint32(h[28:32], sampleRate*blockAlign)
	binary.LittleEndian.PutUint16(h[32:34], uint16(blockAlign))
	binary.LittleEndian.PutUint16(h[34:36], uint16(bitsPerSample))
	copy(h[36:40], "data")
	binary.LittleEndian.PutUint32(h[40:44], 0xFFFFFFFF)
	return h
}

// WrapFixedWAV wraps a complete 16 kHz mono PCM16 payload with exact RIFF/data sizes.
func WrapFixedWAV(pcm []byte) []byte {
	out := make([]byte, 44+len(pcm))
	h := StreamingWAVHeader(SampleRate, Channels, BitsPerSample)
	binary.LittleEndian.PutUint32(h[4:8], uint32(36+len(pcm)))
	binary.LittleEndian.PutUint32(h[40:44], uint32(len(pcm)))
	copy(out[:44], h[:])
	copy(out[44:], pcm)
	return out
}

// ParsePCM16WAV validates a 16 kHz mono 16-bit PCM WAV container and returns the raw PCM16 slice.
func ParsePCM16WAV(wav []byte) ([]byte, error) {
	if len(wav) < 44 || !bytes.Equal(wav[0:4], []byte("RIFF")) || !bytes.Equal(wav[8:12], []byte("WAVE")) {
		return nil, errors.New("not a RIFF/WAVE file")
	}
	var fmtOK bool
	for off := 12; off+8 <= len(wav); {
		tag := wav[off : off+4]
		size := int(binary.LittleEndian.Uint32(wav[off+4 : off+8]))
		off += 8
		if size < 0 || size > len(wav)-off {
			return nil, errors.New("truncated WAV chunk")
		}
		if bytes.Equal(tag, []byte("fmt ")) {
			if size < 16 {
				return nil, errors.New("short WAV fmt chunk")
			}
			audioFmt := binary.LittleEndian.Uint16(wav[off : off+2])
			ch := binary.LittleEndian.Uint16(wav[off+2 : off+4])
			rate := binary.LittleEndian.Uint32(wav[off+4 : off+8])
			align := binary.LittleEndian.Uint16(wav[off+12 : off+14])
			bits := binary.LittleEndian.Uint16(wav[off+14 : off+16])
			if audioFmt != 1 || ch != Channels || rate != SampleRate || align != 2 || bits != BitsPerSample {
				return nil, fmt.Errorf("expected 16 kHz mono PCM16 WAV, got fmt=%d ch=%d rate=%d bits=%d", audioFmt, ch, rate, bits)
			}
			fmtOK = true
		} else if bytes.Equal(tag, []byte("data")) {
			if !fmtOK {
				return nil, errors.New("WAV data chunk before fmt chunk")
			}
			if size == 0 || size%2 != 0 {
				return nil, errors.New("invalid WAV PCM16 data length")
			}
			return wav[off : off+size], nil
		}
		off += size + (size & 1)
	}
	return nil, errors.New("WAV missing data chunk")
}

// ScalePCM16 scales little-endian 16-bit signed PCM by gain into dst (grown if needed).
func ScalePCM16(dst, src []byte, gain float64) []byte {
	n := len(src) &^ 1
	if cap(dst) < n {
		dst = make([]byte, n)
	} else {
		dst = dst[:n]
	}
	if gain == 1.0 {
		copy(dst, src[:n])
		return dst
	}
	for i := 0; i < n; i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(src[i:i+2]))) * gain
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(dst[i:i+2], uint16(int16(s)))
	}
	return dst
}
