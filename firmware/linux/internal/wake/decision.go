package wake

// Event describes a wake-word detection emitted by a streaming detector on a specific beam.
type Event struct {
	BeamIndex     int
	Probability   uint8
	Cutoff        uint8
	GentleVAD     bool
	Candidate     bool
	PersonalMatch bool
}

// FrameStep is one 10 ms feature frame + optional TFLite stride output (every 30 ms).
type FrameStep struct {
	Features [PersonalFeatures]int8
	HasScore bool
	Heads    int
	Scores   [3]uint8
}

// Backend processes 16 kHz mono PCM16 into 10 ms micro_speech features and TFLite Micro probabilities.
type Backend interface {
	ProcessPCM16(pcm []int16) ([]FrameStep, error)
	Reset()
	Heads() int
	Close() error
}

// ScalarDecision tracks a sliding window over scalar [1,1] microWakeWord probabilities
// plus optional personal pronunciation matching and Stage-2 candidate latching.
type ScalarDecision struct {
	cutoff           uint8
	candidateCutoff  uint8
	windowSize       int
	history          []uint8
	pos              int
	filled           int
	sum              int
	candidateLatched bool
	personal         PersonalWake
}

func NewScalarDecision(cutoff, candidateCutoff uint8, windowSize int, personalBank []byte) (*ScalarDecision, error) {
	if windowSize <= 0 {
		windowSize = 4
	}
	d := &ScalarDecision{
		cutoff:          cutoff,
		candidateCutoff: candidateCutoff,
		windowSize:      windowSize,
		history:         make([]uint8, windowSize),
	}
	if len(personalBank) > 0 {
		if err := d.personal.Configure(personalBank); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func (d *ScalarDecision) Reset() {
	clear(d.history)
	d.pos = 0
	d.filled = 0
	d.sum = 0
	d.candidateLatched = false
	d.personal.Reset()
}

func (d *ScalarDecision) resetProbabilities() {
	clear(d.history)
	d.pos = 0
	d.filled = 0
	d.sum = 0
}

func (d *ScalarDecision) Push(step FrameStep) (Event, bool) {
	personalCutoff := d.personal.Push(step.Features[:])
	var avg uint8
	var fresh bool
	var scalarDetected bool
	if step.HasScore {
		fresh = true
		score := step.Scores[0]
		d.sum += int(score) - int(d.history[d.pos])
		d.history[d.pos] = score
		d.pos = (d.pos + 1) % d.windowSize
		if d.filled < d.windowSize {
			d.filled++
		}
		if d.filled == d.windowSize {
			avg = uint8(d.sum / d.windowSize)
			scalarDetected = d.sum > d.windowSize*int(d.cutoff)
		}
	}
	if fresh && d.candidateCutoff > 0 && avg <= d.candidateCutoff {
		d.candidateLatched = false
	}
	if scalarDetected || personalCutoff != 0 {
		ev := Event{
			Probability:   max(avg, personalCutoff),
			Cutoff:        d.cutoff,
			GentleVAD:     personalCutoff != 0,
			Candidate:     false,
			PersonalMatch: personalCutoff != 0 && !scalarDetected,
		}
		if !scalarDetected {
			ev.Cutoff = personalCutoff
		} else {
			d.resetProbabilities()
		}
		return ev, true
	}
	if fresh && d.candidateCutoff > 0 && !d.candidateLatched && avg > d.candidateCutoff {
		d.candidateLatched = true
		return Event{
			Probability: avg,
			Cutoff:      d.candidateCutoff,
			Candidate:   true,
		}, true
	}
	return Event{}, false
}

// MultiBeamDetector runs one independent streaming Backend + ScalarDecision per beam
// (e.g. Sonos Beam Gen2's 3 MCWF beams ch0, ch1, ch2) so wake detection locks onto
// whichever beam best faces the speaker.
type MultiBeamDetector struct {
	backends  []Backend
	decisions []*ScalarDecision
}

func NewMultiBeamDetector(backends []Backend, cutoff, candidateCutoff uint8, windowSize int, personalBank []byte) (*MultiBeamDetector, error) {
	decisions := make([]*ScalarDecision, len(backends))
	for i := range backends {
		dec, err := NewScalarDecision(cutoff, candidateCutoff, windowSize, personalBank)
		if err != nil {
			return nil, err
		}
		decisions[i] = dec
	}
	return &MultiBeamDetector{
		backends:  backends,
		decisions: decisions,
	}, nil
}

func (m *MultiBeamDetector) Reset() {
	for i := range m.backends {
		m.backends[i].Reset()
		m.decisions[i].Reset()
	}
}

func (m *MultiBeamDetector) Close() error {
	var firstErr error
	for _, b := range m.backends {
		if err := b.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ProcessBeams feeds one aligned audio block per beam and returns the strongest wake event (if any).
func (m *MultiBeamDetector) ProcessBeams(beams [][]int16) (Event, bool, error) {
	var best Event
	var found bool
	limit := min(len(beams), len(m.backends))
	for i := range limit {
		if len(beams[i]) == 0 {
			continue
		}
		steps, err := m.backends[i].ProcessPCM16(beams[i])
		if err != nil {
			return Event{}, false, err
		}
		for _, step := range steps {
			ev, ok := m.decisions[i].Push(step)
			if !ok {
				continue
			}
			ev.BeamIndex = i
			// Confident wakes always take precedence over candidate wakes; tie-break by probability.
			if !found || (best.Candidate && !ev.Candidate) || (best.Candidate == ev.Candidate && ev.Probability > best.Probability) {
				best = ev
				found = true
			}
		}
	}
	return best, found, nil
}
