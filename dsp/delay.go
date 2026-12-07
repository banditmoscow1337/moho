package dsp

import "math"

// MaxDelaySeconds is the maximum pre-allocated delay time for [StereoDelay].
const MaxDelaySeconds = 2.0

const defaultDelaySmoothMs = 20.0

// StereoDelayConfig holds configuration parameters for [StereoDelay].
type StereoDelayConfig struct {
	TimeL    float64 // Left channel delay time in seconds [0 .. MaxDelaySeconds].
	TimeR    float64 // Right channel delay time in seconds [0 .. MaxDelaySeconds].
	Feedback float64 // Feedback amount [0 .. 0.99].
	Damping  float64 // 1-pole low-pass damping in feedback loop [0 .. 0.99].
	Wet      float64 // Wet signal gain [0 .. 1].
	Dry      float64 // Dry signal gain [0 .. 1].
	PingPong bool    // Cross-feed left/right feedback channels.
}

// DefaultStereoDelayConfig returns a balanced stereo delay configuration.
func DefaultStereoDelayConfig() StereoDelayConfig {
	return StereoDelayConfig{
		TimeL:    0.25,
		TimeR:    0.375,
		Feedback: 0.35,
		Damping:  0.30,
		Wet:      0.35,
		Dry:      1.0,
		PingPong: false,
	}
}

// StereoDelay is a zero-allocation stereo delay line with pre-allocated ring
// buffers (up to [MaxDelaySeconds]), independent left/right delay times,
// 1-pole low-pass damping in the feedback loop, wet/dry mix, and ping-pong mode.
type StereoDelay struct {
	sampleRate int
	cfg        StereoDelayConfig

	maxDelaySamples int
	bufL            []float32
	bufR            []float32
	mask            int
	writeIdx        int

	delayL, targetDelayL float64
	delayR, targetDelayR float64
	smoothCoeff          float64

	lpL, lpR float64
}

// Parameter IDs for [StereoDelay] via [ParamSetter].
const (
	ParamDelayTimeL uint32 = iota + 1
	ParamDelayTimeR
	ParamDelayFeedback
	ParamDelayDamping
	ParamDelayWet
	ParamDelayDry
	ParamDelayPingPong
)

var (
	_ Processor   = (*StereoDelay)(nil)
	_ ParamSetter = (*StereoDelay)(nil)
)

// NewStereoDelay creates a new stereo delay with buffers pre-allocated for up
// to [MaxDelaySeconds] at sampleRate Hz.
func NewStereoDelay(sampleRate int, cfg StereoDelayConfig) *StereoDelay {
	sr := clampSampleRate(sampleRate)
	d := &StereoDelay{
		sampleRate: sr,
	}
	d.allocate(sr)
	d.SetConfig(cfg)
	d.delayL = d.targetDelayL
	d.delayR = d.targetDelayR
	return d
}

func (d *StereoDelay) allocate(sr int) {
	maxSamples := int(math.Ceil(MaxDelaySeconds * float64(sr)))
	if maxSamples < 2 {
		maxSamples = 2
	}
	bufLen := nextPow2(maxSamples + 2)
	if len(d.bufL) != bufLen {
		d.bufL = make([]float32, bufLen)
		d.bufR = make([]float32, bufLen)
	} else {
		clear(d.bufL)
		clear(d.bufR)
	}
	d.maxDelaySamples = maxSamples
	d.mask = bufLen - 1
	d.writeIdx = 0
	d.lpL, d.lpR = 0, 0
	d.smoothCoeff = onePoleCoeffMs(defaultDelaySmoothMs, sr)
}

func (d *StereoDelay) clampDelaySamples(sec float64) float64 {
	sec = clamp64(sec, 0, MaxDelaySeconds)
	samples := sec * float64(d.sampleRate)
	if samples < 1.0 {
		return 1.0
	}
	maxS := float64(d.maxDelaySamples)
	if samples > maxS {
		return maxS
	}
	return samples
}

// SetSampleRate updates the sample rate, reallocating delay buffers if needed.
func (d *StereoDelay) SetSampleRate(rate int) {
	sr := clampSampleRate(rate)
	d.sampleRate = sr
	d.allocate(sr)
	d.targetDelayL = d.clampDelaySamples(d.cfg.TimeL)
	d.targetDelayR = d.clampDelaySamples(d.cfg.TimeR)
	d.delayL = d.targetDelayL
	d.delayR = d.targetDelayR
}

// SetConfig updates all delay parameters without allocating.
func (d *StereoDelay) SetConfig(cfg StereoDelayConfig) {
	cfg.TimeL = clamp64(cfg.TimeL, 0, MaxDelaySeconds)
	cfg.TimeR = clamp64(cfg.TimeR, 0, MaxDelaySeconds)
	cfg.Feedback = clamp64(cfg.Feedback, 0, 0.99)
	cfg.Damping = clamp64(cfg.Damping, 0, 0.99)
	cfg.Wet = clamp64(cfg.Wet, 0, 1.0)
	cfg.Dry = clamp64(cfg.Dry, 0, 1.0)
	d.cfg = cfg
	d.targetDelayL = d.clampDelaySamples(cfg.TimeL)
	d.targetDelayR = d.clampDelaySamples(cfg.TimeR)
}

// Config returns the current delay configuration.
func (d *StereoDelay) Config() StereoDelayConfig { return d.cfg }

// SetTimeL sets the left channel delay time in seconds.
func (d *StereoDelay) SetTimeL(sec float64) {
	d.cfg.TimeL = clamp64(sec, 0, MaxDelaySeconds)
	d.targetDelayL = d.clampDelaySamples(d.cfg.TimeL)
}

// SetTimeR sets the right channel delay time in seconds.
func (d *StereoDelay) SetTimeR(sec float64) {
	d.cfg.TimeR = clamp64(sec, 0, MaxDelaySeconds)
	d.targetDelayR = d.clampDelaySamples(d.cfg.TimeR)
}

// SetFeedback sets the feedback gain [0 .. 0.99].
func (d *StereoDelay) SetFeedback(fb float64) {
	d.cfg.Feedback = clamp64(fb, 0, 0.99)
}

// SetDamping sets the 1-pole feedback low-pass damping [0 .. 0.99].
func (d *StereoDelay) SetDamping(damp float64) {
	d.cfg.Damping = clamp64(damp, 0, 0.99)
}

// SetWet sets the wet mix gain [0 .. 1].
func (d *StereoDelay) SetWet(wet float64) {
	d.cfg.Wet = clamp64(wet, 0, 1.0)
}

// SetDry sets the dry mix gain [0 .. 1].
func (d *StereoDelay) SetDry(dry float64) {
	d.cfg.Dry = clamp64(dry, 0, 1.0)
}

// SetPingPong enables or disables ping-pong cross-feedback mode.
func (d *StereoDelay) SetPingPong(enabled bool) {
	d.cfg.PingPong = enabled
}

// SetParam updates a single delay parameter by ID with zero heap allocations.
// Supported IDs: [ParamDelayTimeL], [ParamDelayTimeR], [ParamDelayFeedback],
// [ParamDelayDamping], [ParamDelayWet], [ParamDelayDry], [ParamDelayPingPong].
func (d *StereoDelay) SetParam(paramID uint32, value float32) {
	switch paramID {
	case ParamDelayTimeL:
		d.SetTimeL(float64(value))
	case ParamDelayTimeR:
		d.SetTimeR(float64(value))
	case ParamDelayFeedback:
		d.SetFeedback(float64(value))
	case ParamDelayDamping:
		d.SetDamping(float64(value))
	case ParamDelayWet:
		d.SetWet(float64(value))
	case ParamDelayDry:
		d.SetDry(float64(value))
	case ParamDelayPingPong:
		d.SetPingPong(value >= 0.5)
	}
}

// Reset clears both delay lines and damping filter states.
func (d *StereoDelay) Reset() {
	clear(d.bufL)
	clear(d.bufR)
	d.writeIdx = 0
	d.lpL, d.lpR = 0, 0
	d.delayL = d.targetDelayL
	d.delayR = d.targetDelayR
}

// Process applies stereo delay in place to planar buffers left and right.
func (d *StereoDelay) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 || len(d.bufL) == 0 {
		return
	}

	bufL, bufR := d.bufL, d.bufR
	mask := d.mask
	w := d.writeIdx
	lpL, lpR := d.lpL, d.lpR
	delayL, delayR := d.delayL, d.delayR
	targetL, targetR := d.targetDelayL, d.targetDelayR
	smooth := d.smoothCoeff

	fb := d.cfg.Feedback
	damp := d.cfg.Damping
	oneMinusDamp := 1.0 - damp
	wet := d.cfg.Wet
	dry := d.cfg.Dry
	pingPong := d.cfg.PingPong

	for i := range n {
		if delayL != targetL {
			delayL += smooth * (targetL - delayL)
			if math.Abs(targetL-delayL) < 1e-4 {
				delayL = targetL
			}
		}
		if delayR != targetR {
			delayR += smooth * (targetR - delayR)
			if math.Abs(targetR-delayR) < 1e-4 {
				delayR = targetR
			}
		}

		// Fractional read with linear interpolation.
		dIntL := int(delayL)
		fracL := delayL - float64(dIntL)
		idxL0 := (w - dIntL) & mask
		idxL1 := (idxL0 - 1) & mask
		delL := float64(bufL[idxL0])*(1.0-fracL) + float64(bufL[idxL1])*fracL

		dIntR := int(delayR)
		fracR := delayR - float64(dIntR)
		idxR0 := (w - dIntR) & mask
		idxR1 := (idxR0 - 1) & mask
		delR := float64(bufR[idxR0])*(1.0-fracR) + float64(bufR[idxR1])*fracR

		// 1-pole damping LPF in the feedback loop.
		lpL = flushDenormal64(lpL*damp + delL*oneMinusDamp)
		lpR = flushDenormal64(lpR*damp + delR*oneMinusDamp)

		inL := sanitize64(float64(left[i]))
		inR := sanitize64(float64(right[i]))

		if pingPong {
			mono := 0.5 * (inL + inR)
			bufL[w] = flushDenormal32(float32(mono + lpR*fb))
			bufR[w] = flushDenormal32(float32(lpL * fb))
		} else {
			bufL[w] = flushDenormal32(float32(inL + lpL*fb))
			bufR[w] = flushDenormal32(float32(inR + lpR*fb))
		}

		left[i] = flushDenormal32(float32(dry*inL + wet*delL))
		right[i] = flushDenormal32(float32(dry*inR + wet*delR))

		w = (w + 1) & mask
	}

	d.writeIdx = w
	d.lpL, d.lpR = lpL, lpR
	d.delayL, d.delayR = delayL, delayR
}
