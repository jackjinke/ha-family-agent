package wake

import (
	"encoding/binary"
	"errors"
	"math"
)

const (
	PersonalFeatures      = 40
	PersonalMaxTemplates  = 12
	PersonalSteps         = 16
	PersonalBands         = PersonalFeatures / 2
	PersonalTemplateBytes = PersonalSteps * PersonalBands
	PersonalRecordBytes   = PersonalTemplateBytes + 4
	personalHistory       = 48
)

var personalWidths = [...]int{30, 36, 42, 48}

// PersonalWake matches approved pronunciation templates on microWakeWord's 40-bin 10 ms
// quantized features (bit-compatible with firmware/esp32/components/wake_heads/personal_wake.h).
type PersonalWake struct {
	bank      []byte
	count     int
	pos       int
	available int
	stride    int
	latched   bool
	partial   [PersonalBands]int32
	history   [personalHistory][PersonalBands]int32
	scale     [PersonalMaxTemplates][PersonalSteps]float32
	cutoffs   [PersonalMaxTemplates]float32
}

// Configure validates and loads a frame-cosine-v1 pronunciation bank.
func (p *PersonalWake) Configure(bank []byte) error {
	p.Reset()
	p.count = 0
	p.bank = nil
	if len(bank) == 0 || len(bank) > PersonalMaxTemplates*PersonalRecordBytes || len(bank)%PersonalRecordBytes != 0 {
		return errors.New("invalid personal wake bank size")
	}
	count := len(bank) / PersonalRecordBytes
	cutOff := count * PersonalTemplateBytes
	for k := range count {
		bits := binary.LittleEndian.Uint32(bank[cutOff+k*4 : cutOff+(k+1)*4])
		c := math.Float32frombits(bits)
		if !(c > 0 && c < 1) {
			return errors.New("personal wake bank cutoff out of (0, 1)")
		}
		p.cutoffs[k] = c
		for t := range PersonalSteps {
			var power int32
			base := k*PersonalTemplateBytes + t*PersonalBands
			for b := range PersonalBands {
				v := int32(int8(bank[base+b]))
				power += v * v
			}
			if power < 1 {
				power = 1
			}
			p.scale[k][t] = 1.0 / (float32(PersonalSteps) * float32(math.Sqrt(float64(power))))
		}
	}
	p.bank = append([]byte(nil), bank...)
	p.count = count
	return nil
}

func (p *PersonalWake) Enabled() bool { return p.count > 0 }

func (p *PersonalWake) Reset() {
	p.history = [personalHistory][PersonalBands]int32{}
	p.partial = [PersonalBands]int32{}
	p.pos = 0
	p.available = 0
	p.stride = 0
	p.latched = false
}

// Push consumes one 40-bin 10 ms feature frame and returns the matched cutoff on 1..255 (0 = no match).
func (p *PersonalWake) Push(features []int8) uint8 {
	if p.count == 0 || len(features) < PersonalFeatures {
		return 0
	}
	for b := range PersonalBands {
		p.partial[b] += int32(features[2*b]) + int32(features[2*b+1])
	}
	p.stride++
	if p.stride != 3 {
		return 0
	}
	p.stride = 0
	var total int32
	for _, v := range p.partial {
		total += v
	}
	for b := range PersonalBands {
		p.history[p.pos][b] = int32(PersonalBands)*p.partial[b] - total
		p.partial[b] = 0
	}
	p.pos = (p.pos + 1) % personalHistory
	if p.available < personalHistory {
		p.available++
	}
	for _, width := range personalWidths {
		if p.available < width {
			break
		}
		if cutoff := p.match(width); cutoff != 0 {
			if p.latched {
				return 0
			}
			p.latched = true
			return cutoff
		}
	}
	p.latched = false
	return 0
}

func (p *PersonalWake) match(width int) uint8 {
	var sums [PersonalBands]int32
	var indices [PersonalSteps]int
	for t := range PersonalSteps {
		idx := (p.pos + personalHistory - width + (t*(width-1)+7)/15) % personalHistory
		indices[t] = idx
		for b := range PersonalBands {
			sums[b] += p.history[idx][b]
		}
	}
	var scores [PersonalMaxTemplates]float32
	for t := range PersonalSteps {
		var dots [PersonalMaxTemplates]int32
		var power float32
		idx := indices[t]
		for b := range PersonalBands {
			x := int32(PersonalSteps)*p.history[idx][b] - sums[b]
			power += float32(x) * float32(x)
			off := t*PersonalBands + b
			for k := range p.count {
				dots[k] += x * int32(int8(p.bank[k*PersonalTemplateBytes+off]))
			}
		}
		denom := float32(math.Sqrt(float64(power)))
		minDenom := float32(6 * PersonalBands * PersonalSteps)
		if denom < minDenom {
			denom = minDenom
		}
		inv := 1.0 / denom
		for k := range p.count {
			scores[k] += float32(dots[k]) * inv * p.scale[k][t]
		}
	}
	for k := range p.count {
		if scores[k] > p.cutoffs[k] {
			q := int(p.cutoffs[k] * 255.0)
			if q < 1 {
				q = 1
			}
			if q > 255 {
				q = 255
			}
			return uint8(q)
		}
	}
	return 0
}
