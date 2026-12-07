package speech

import (
	"encoding/binary"
	"errors"
	"math"
)

const maxWAVPCMSize = min(math.MaxUint32-(wavHeaderSize-8), math.MaxInt-wavHeaderSize)

type wavPCM struct {
	data        []byte
	sampleRate  int64
	channels    int
	sampleBytes int
	frameBytes  int
}

// NormalizeWAVTo16kMonoPCM16 converts 8- or 16-bit PCM WAV to a canonical
// 16 kHz mono PCM16 WAV. Non-WAV input is treated as raw 16 kHz mono PCM16.
// A canonical input is returned unchanged and shares the input storage.
func NormalizeWAVTo16kMonoPCM16(wav []byte) ([]byte, error) {
	if !IsWAV(wav) {
		if uint64(len(wav))+uint64(len(wav)%2) > maxWAVPCMSize {
			return nil, errors.New("raw PCM audio exceeds WAV size limit")
		}
		return WrapPCM16AsWAV(wav, speechSampleRate), nil
	}
	pcm, err := parsePCMWAV(wav)
	if err != nil {
		return nil, err
	}
	if pcm.isPlaybackFormat() {
		// An exact header-sized gap leaves no room for metadata, extended
		// format fields, or trailing bytes; check the chunk order as well.
		if len(wav)-len(pcm.data) == wavHeaderSize && string(wav[12:16]) == "fmt " {
			return wav, nil
		}
		return WrapPCM16AsWAV(pcm.data, speechSampleRate), nil
	}

	frames := int64(len(pcm.data) / pcm.frameBytes)
	outFrames := (frames*speechSampleRate + pcm.sampleRate - 1) / pcm.sampleRate
	if outFrames*2 > maxWAVPCMSize {
		return nil, errors.New("resampled audio exceeds WAV size limit")
	}
	out := newPCM16WAV(int(outFrames)*2, speechSampleRate)
	payload := out[wavHeaderSize:]
	for i := int64(0); i < outFrames; i++ {
		pos := i * pcm.sampleRate
		index, fraction := pos/speechSampleRate, pos%speechSampleRate
		sum := pcm.frameSum(int(index))
		divisor := int64(pcm.channels)
		if fraction != 0 && index+1 < frames {
			next := pcm.frameSum(int(index + 1))
			sum = sum*(speechSampleRate-fraction) + next*fraction
			divisor *= speechSampleRate
		}
		binary.LittleEndian.PutUint16(payload[int(i)*2:], uint16(int16(sum/divisor)))
	}
	return out, nil
}

// StripWAVHeader returns a view of the PCM payload of a 16 kHz mono PCM16 WAV.
// Other encodings must be normalized first.
func StripWAVHeader(wav []byte) ([]byte, error) {
	if !IsWAV(wav) {
		return nil, errors.New("audio is not WAV")
	}
	pcm, err := parsePCMWAV(wav)
	if err != nil {
		return nil, err
	}
	if !pcm.isPlaybackFormat() {
		return nil, errors.New("WAV audio is not 16 kHz mono PCM16")
	}
	return pcm.data, nil
}

func parsePCMWAV(wav []byte) (wavPCM, error) {
	le := binary.LittleEndian
	size := uint64(le.Uint32(wav[4:8])) + 8
	if size < 12 || size > uint64(len(wav)) {
		return wavPCM{}, errors.New("invalid WAV size")
	}
	var format, data []byte
	for rest := wav[12:int(size)]; len(rest) > 0; {
		if len(rest) < 8 {
			return wavPCM{}, errors.New("truncated WAV chunk header")
		}
		length := uint64(le.Uint32(rest[4:8]))
		padded := length + length%2
		if padded > uint64(len(rest)-8) {
			return wavPCM{}, errors.New("truncated WAV chunk")
		}
		end := 8 + int(length)
		switch string(rest[:4]) {
		case "fmt ":
			if format != nil {
				return wavPCM{}, errors.New("duplicate WAV format chunk")
			}
			format = rest[8:end]
		case "data":
			if data != nil {
				return wavPCM{}, errors.New("duplicate WAV data chunk")
			}
			data = rest[8:end:end]
		}
		rest = rest[8+int(padded):]
	}
	if len(format) < 16 || data == nil {
		return wavPCM{}, errors.New("WAV requires format and data chunks")
	}
	bits := le.Uint16(format[14:16])
	if le.Uint16(format[:2]) != 1 || (bits != 8 && bits != 16) {
		return wavPCM{}, errors.New("WAV audio must be 8-bit or 16-bit PCM")
	}
	pcm := wavPCM{
		data:        data,
		sampleRate:  int64(le.Uint32(format[4:8])),
		channels:    int(le.Uint16(format[2:4])),
		sampleBytes: int(bits) / 8,
	}
	pcm.frameBytes = pcm.channels * pcm.sampleBytes
	if pcm.sampleRate == 0 || pcm.channels == 0 ||
		int(le.Uint16(format[12:14])) != pcm.frameBytes ||
		int64(le.Uint32(format[8:12])) != pcm.sampleRate*int64(pcm.frameBytes) ||
		len(data)%pcm.frameBytes != 0 {
		return wavPCM{}, errors.New("invalid PCM frame layout in WAV")
	}
	return pcm, nil
}

func (p wavPCM) isPlaybackFormat() bool {
	return p.sampleRate == speechSampleRate && p.channels == 1 && p.sampleBytes == 2
}

func (p wavPCM) frameSum(index int) int64 {
	start := index * p.frameBytes
	frame := p.data[start : start+p.frameBytes]
	var sum int64
	if p.sampleBytes == 1 {
		for _, sample := range frame {
			sum += (int64(sample) - 128) << 8
		}
	} else {
		for len(frame) > 0 {
			sum += int64(int16(binary.LittleEndian.Uint16(frame)))
			frame = frame[2:]
		}
	}
	return sum
}
