package dsp

import "math"

const (
	reverbLines         = 8
	reverbEarlyTaps     = 6
	minReverbRoomSize   = 0.25
	maxReverbRoomSize   = 2.0
	minReverbDecayTime  = 0.1
	maxReverbDecayTime  = 20.0
	maxReverbPreDelay   = 0.25
	maxReverbDamping    = 0.95
	invSqrt8            = 0.35355339059327376 // 1 / sqrt(8)
	ln1000              = 6.907755278982137   // ln(1000) for -60 dB RT60
	reverbEarlyMixLevel = 0.35
)

// 8 mutually prime delay lengths at 48 kHz (~23 ms .. ~62.5 ms) for dense,
// non-metallic modal distribution.
var baseReverbDelays48k = [reverbLines]int{
	1117, 1327, 1559, 1801, 2063, 2347, 2659, 2999,
}

// 6 early reflection tap times in milliseconds (scaled by RoomSize).
var baseEarlyTapMs = [reverbEarlyTaps]float64{
	5.1, 11.3, 17.7, 24.1, 33.7, 45.3,
}

// Stereo early reflection tap gains with alternating polarity.
var earlyTapGainsL = [reverbEarlyTaps]float64{0.42, -0.22, 0.30, -0.16, 0.20, -0.10}
var earlyTapGainsR = [reverbEarlyTaps]float64{0.22, 0.38, -0.18, 0.26, -0.12, 0.16}

// ReverbConfig holds parameters for the 8x8 Hadamard FDN [Reverb].
type ReverbConfig struct {
	RoomSize    float64 // Scales delay lines and early reflections [0.25 .. 2.0].
	DecayTime   float64 // RT60 decay time in seconds [0.1 .. 20.0].
	Damping     float64 // 1-pole high-frequency damping per line [0 .. 0.95].
	PreDelay    float64 // Pre-delay in seconds [0 .. 0.25].
	StereoWidth float64 // Stereo spread [0 (mono) .. 1 (full stereo)].
	WetOnly     bool    // Output only wet signal (ideal for Aux Send buses).
	Wet         float64 // Wet gain [0 .. 1] when WetOnly is false.
	Dry         float64 // Dry gain [0 .. 1] when WetOnly is false.
}

// Ready-made reverb presets for common game environments.
var (
	PresetSmallRoom = ReverbConfig{
		RoomSize:    0.55,
		DecayTime:   0.60,
		Damping:     0.55,
		PreDelay:    0.005,
		StereoWidth: 0.80,
		Wet:         0.25,
		Dry:         1.0,
	}
	PresetHall = ReverbConfig{
		RoomSize:    1.25,
		DecayTime:   2.40,
		Damping:     0.35,
		PreDelay:    0.025,
		StereoWidth: 1.0,
		Wet:         0.35,
		Dry:         1.0,
	}
	PresetCorridor = ReverbConfig{
		RoomSize:    0.85,
		DecayTime:   1.40,
		Damping:     0.25,
		PreDelay:    0.012,
		StereoWidth: 0.70,
		Wet:         0.30,
		Dry:         1.0,
	}
	PresetCave = ReverbConfig{
		RoomSize:    1.75,
		DecayTime:   4.50,
		Damping:     0.20,
		PreDelay:    0.040,
		StereoWidth: 1.0,
		Wet:         0.45,
		Dry:         1.0,
	}
	PresetOutdoor = ReverbConfig{
		RoomSize:    1.50,
		DecayTime:   0.85,
		Damping:     0.65,
		PreDelay:    0.030,
		StereoWidth: 0.90,
		Wet:         0.20,
		Dry:         1.0,
	}
)

// Reverb implements an 8x8 Hadamard Feedback Delay Network (FDN) reverb with
// mutually prime delay lines, 1-pole damping filters, pre-delay, and a 6-tap
// early reflections block.
type Reverb struct {
	sampleRate int
	cfg        ReverbConfig

	// Pre-delay ring buffers.
	preBufL       []float32
	preBufR       []float32
	preMask       int
	preWrite      int
	preDelaySamps int

	// Early reflections tapped delay buffers.
	erBufL   []float32
	erBufR   []float32
	erMask   int
	erWrite  int
	erTapOff [reverbEarlyTaps]int

	// 8x8 FDN delay lines.
	lines     [reverbLines][]float32
	lineMask  [reverbLines]int
	lineWrite [reverbLines]int
	lineDelay [reverbLines]int
	decayGain [reverbLines]float64
	lp        [reverbLines]float64
}

// Parameter IDs for [Reverb] via [ParamSetter].
const (
	ParamReverbRoomSize uint32 = iota + 1
	ParamReverbDecayTime
	ParamReverbDamping
	ParamReverbPreDelay
	ParamReverbStereoWidth
	ParamReverbWetOnly
	ParamReverbWet
	ParamReverbDry
)

var (
	_ Processor   = (*Reverb)(nil)
	_ ParamSetter = (*Reverb)(nil)
)

// NewReverb creates a new 8x8 Hadamard FDN reverb with all delay lines
// pre-allocated for zero-allocation processing.
func NewReverb(sampleRate int, cfg ReverbConfig) *Reverb {
	sr := clampSampleRate(sampleRate)
	r := &Reverb{
		sampleRate: sr,
	}
	r.allocate(sr)
	r.SetConfig(cfg)
	return r
}

func (r *Reverb) allocate(sr int) {
	// Pre-delay buffer (up to maxReverbPreDelay seconds).
	maxPre := int(math.Ceil(maxReverbPreDelay*float64(sr))) + 2
	preLen := nextPow2(maxPre)
	if len(r.preBufL) != preLen {
		r.preBufL = make([]float32, preLen)
		r.preBufR = make([]float32, preLen)
	} else {
		clear(r.preBufL)
		clear(r.preBufR)
	}
	r.preMask = preLen - 1
	r.preWrite = 0

	// Early reflections buffer (max tap * maxRoomSize).
	maxERMs := baseEarlyTapMs[reverbEarlyTaps-1] * maxReverbRoomSize
	maxERSamps := int(math.Ceil(maxERMs*0.001*float64(sr))) + 2
	erLen := nextPow2(maxERSamps)
	if len(r.erBufL) != erLen {
		r.erBufL = make([]float32, erLen)
		r.erBufR = make([]float32, erLen)
	} else {
		clear(r.erBufL)
		clear(r.erBufR)
	}
	r.erMask = erLen - 1
	r.erWrite = 0

	// 8 FDN delay lines pre-allocated for maxReverbRoomSize.
	scale := float64(sr) / 48000.0
	for k := range reverbLines {
		maxLen := int(math.Ceil(float64(baseReverbDelays48k[k])*maxReverbRoomSize*scale)) + 2
		capLen := nextPow2(max(maxLen, 32))
		if len(r.lines[k]) != capLen {
			r.lines[k] = make([]float32, capLen)
		} else {
			clear(r.lines[k])
		}
		r.lineMask[k] = capLen - 1
		r.lineWrite[k] = 0
		r.lp[k] = 0
	}
}

func (r *Reverb) updateDerivedParams() {
	sr := float64(r.sampleRate)
	scale := sr / 48000.0

	// Pre-delay samples.
	preSamps := int(math.Round(r.cfg.PreDelay * sr))
	maxPre := len(r.preBufL) - 2
	if preSamps < 0 {
		preSamps = 0
	} else if preSamps > maxPre {
		preSamps = maxPre
	}
	r.preDelaySamps = preSamps

	// Early reflection tap offsets.
	maxER := len(r.erBufL) - 2
	for t := range reverbEarlyTaps {
		off := int(math.Round(baseEarlyTapMs[t] * 0.001 * r.cfg.RoomSize * sr))
		if off < 1 {
			off = 1
		} else if off > maxER {
			off = maxER
		}
		r.erTapOff[t] = off
	}

	// FDN delay lengths and RT60 per-line decay gains.
	decaySamps := r.cfg.DecayTime * sr
	for k := range reverbLines {
		d := int(math.Round(float64(baseReverbDelays48k[k]) * r.cfg.RoomSize * scale))
		maxD := len(r.lines[k]) - 2
		if d < 16 {
			d = 16
		} else if d > maxD {
			d = maxD
		}
		r.lineDelay[k] = d

		g := math.Exp(-ln1000 * float64(d) / decaySamps)
		if g > 0.9995 {
			g = 0.9995
		} else if g < 0 {
			g = 0
		}
		r.decayGain[k] = g
	}
}

// SetSampleRate updates the sample rate, reallocating delay lines if needed.
func (r *Reverb) SetSampleRate(rate int) {
	sr := clampSampleRate(rate)
	r.sampleRate = sr
	r.allocate(sr)
	r.updateDerivedParams()
}

// SetConfig applies cfg without heap allocations.
func (r *Reverb) SetConfig(cfg ReverbConfig) {
	cfg.RoomSize = clamp64(cfg.RoomSize, minReverbRoomSize, maxReverbRoomSize)
	cfg.DecayTime = clamp64(cfg.DecayTime, minReverbDecayTime, maxReverbDecayTime)
	cfg.Damping = clamp64(cfg.Damping, 0, maxReverbDamping)
	cfg.PreDelay = clamp64(cfg.PreDelay, 0, maxReverbPreDelay)
	cfg.StereoWidth = clamp64(cfg.StereoWidth, 0, 1.0)
	cfg.Wet = clamp64(cfg.Wet, 0, 1.0)
	cfg.Dry = clamp64(cfg.Dry, 0, 1.0)
	r.cfg = cfg
	r.updateDerivedParams()
}

// Config returns the current reverb configuration.
func (r *Reverb) Config() ReverbConfig { return r.cfg }

// SetParam updates a single reverb parameter by ID with zero heap allocations.
// Supported IDs: [ParamReverbRoomSize], [ParamReverbDecayTime], [ParamReverbDamping],
// [ParamReverbPreDelay], [ParamReverbStereoWidth], [ParamReverbWetOnly],
// [ParamReverbWet], [ParamReverbDry].
func (r *Reverb) SetParam(paramID uint32, value float32) {
	cfg := r.cfg
	switch paramID {
	case ParamReverbRoomSize:
		cfg.RoomSize = float64(value)
	case ParamReverbDecayTime:
		cfg.DecayTime = float64(value)
	case ParamReverbDamping:
		cfg.Damping = float64(value)
	case ParamReverbPreDelay:
		cfg.PreDelay = float64(value)
	case ParamReverbStereoWidth:
		cfg.StereoWidth = float64(value)
	case ParamReverbWetOnly:
		cfg.WetOnly = value >= 0.5
	case ParamReverbWet:
		cfg.Wet = float64(value)
	case ParamReverbDry:
		cfg.Dry = float64(value)
	default:
		return
	}
	r.SetConfig(cfg)
}

// Reset clears all delay lines, early reflections, pre-delay, and filter states.
func (r *Reverb) Reset() {
	clear(r.preBufL)
	clear(r.preBufR)
	r.preWrite = 0
	clear(r.erBufL)
	clear(r.erBufR)
	r.erWrite = 0
	for k := range reverbLines {
		clear(r.lines[k])
		r.lineWrite[k] = 0
		r.lp[k] = 0
	}
}

// Process applies the 8x8 Hadamard FDN reverb in place to planar stereo buffers.
func (r *Reverb) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 || len(r.preBufL) == 0 {
		return
	}

	damp := r.cfg.Damping
	oneMinusDamp := 1.0 - damp
	width := r.cfg.StereoWidth
	wetOnly := r.cfg.WetOnly
	wetGain := r.cfg.Wet
	dryGain := r.cfg.Dry

	preSamps := r.preDelaySamps
	preMask := r.preMask
	preW := r.preWrite
	erMask := r.erMask
	erW := r.erWrite

	var x [reverbLines]float64

	for i := range n {
		inL := sanitize64(float64(left[i]))
		inR := sanitize64(float64(right[i]))

		// 1. Pre-delay.
		var pdL, pdR float64
		if preSamps > 0 {
			pdIdx := (preW - preSamps) & preMask
			pdL = float64(r.preBufL[pdIdx])
			pdR = float64(r.preBufR[pdIdx])
			r.preBufL[preW] = flushDenormal32(float32(inL))
			r.preBufR[preW] = flushDenormal32(float32(inR))
			preW = (preW + 1) & preMask
		} else {
			pdL, pdR = inL, inR
		}

		// 2. Early reflections (6 taps).
		r.erBufL[erW] = flushDenormal32(float32(pdL))
		r.erBufR[erW] = flushDenormal32(float32(pdR))
		var earlyL, earlyR float64
		for t := range reverbEarlyTaps {
			tIdx := (erW - r.erTapOff[t]) & erMask
			earlyL += float64(r.erBufL[tIdx]) * earlyTapGainsL[t]
			earlyR += float64(r.erBufR[tIdx]) * earlyTapGainsR[t]
		}
		erW = (erW + 1) & erMask

		// 3. Read all 8 FDN delay lines.
		for k := range reverbLines {
			rd := (r.lineWrite[k] - r.lineDelay[k]) & r.lineMask[k]
			x[k] = float64(r.lines[k][rd])
		}

		// 4. Orthogonal 8x8 Fast Walsh-Hadamard Transform (adds/subs only + 1/sqrt(8)).
		a0, a1 := x[0]+x[1], x[0]-x[1]
		a2, a3 := x[2]+x[3], x[2]-x[3]
		a4, a5 := x[4]+x[5], x[4]-x[5]
		a6, a7 := x[6]+x[7], x[6]-x[7]

		b0, b1 := a0+a2, a1+a3
		b2, b3 := a0-a2, a1-a3
		b4, b5 := a4+a6, a5+a7
		b6, b7 := a4-a6, a5-a7

		var y [reverbLines]float64
		y[0] = (b0 + b4) * invSqrt8
		y[1] = (b1 + b5) * invSqrt8
		y[2] = (b2 + b6) * invSqrt8
		y[3] = (b3 + b7) * invSqrt8
		y[4] = (b0 - b4) * invSqrt8
		y[5] = (b1 - b5) * invSqrt8
		y[6] = (b2 - b6) * invSqrt8
		y[7] = (b3 - b7) * invSqrt8

		// 5. Damping LPF + RT60 decay + stereo input injection.
		injL := pdL * 0.5
		injR := pdR * 0.5
		inj := [reverbLines]float64{
			injL, injR, -injL, -injR, injL, -injR, -injL, injR,
		}
		for k := range reverbLines {
			r.lp[k] = flushDenormal64(r.lp[k]*damp + y[k]*oneMinusDamp)
			fbSample := r.lp[k]*r.decayGain[k] + inj[k]
			wIdx := r.lineWrite[k]
			r.lines[k][wIdx] = flushDenormal32(float32(fbSample))
			r.lineWrite[k] = (wIdx + 1) & r.lineMask[k]
		}

		// 6. Tap stereo late tail and combine with early reflections.
		lateL := (x[0] - x[2] + x[4] - x[6]) * 0.5
		lateR := (x[1] + x[3] - x[5] - x[7]) * 0.5

		wetL := earlyL*reverbEarlyMixLevel + lateL
		wetR := earlyR*reverbEarlyMixLevel + lateR

		// 7. Apply StereoWidth via M/S processing.
		mid := 0.5 * (wetL + wetR)
		side := 0.5 * (wetL - wetR) * width
		wetL = mid + side
		wetR = mid - side

		if wetOnly {
			left[i] = flushDenormal32(float32(wetL))
			right[i] = flushDenormal32(float32(wetR))
		} else {
			left[i] = flushDenormal32(float32(dryGain*inL + wetGain*wetL))
			right[i] = flushDenormal32(float32(dryGain*inR + wetGain*wetR))
		}
	}

	r.preWrite = preW
	r.erWrite = erW
}
