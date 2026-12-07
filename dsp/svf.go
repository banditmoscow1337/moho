package dsp

import "math"

// DefaultSVFSmoothingMs is the default 1-pole parameter smoothing time constant
// for [SVF] cutoff, Q, and gain changes.
const DefaultSVFSmoothingMs = 5.0

// SVF implements Andrew Simper's (Cytomic) Linear Trapezoidal Integrated
// State Variable Filter (TPT SVF).
//
// It is unconditionally stable under fast, per-frame modulation of cutoff and Q
// (for occlusion, air absorption, and concussion effects) and smooths parameter
// changes with a 1-pole smoother to prevent zipper noise.
type SVF struct {
	sampleRate int
	mode       FilterMode

	cutoff, targetCutoff float64
	q, targetQ           float64
	gainDB, targetGainDB float64

	smoothMs    float64
	smoothCoeff float64
	smoothing   bool

	a1, a2, a3 float64
	m0, m1, m2 float64

	ic1L, ic2L float64
	ic1R, ic2R float64
}

var (
	_ Processor   = (*SVF)(nil)
	_ ParamSetter = (*SVF)(nil)
)

// NewSVF creates a new Cytomic TPT SVF initialized immediately to the supplied
// parameters with default parameter smoothing ([DefaultSVFSmoothingMs]).
func NewSVF(sampleRate int, mode FilterMode, cutoff, q, gainDB float64) *SVF {
	sr := clampSampleRate(sampleRate)
	f := &SVF{
		sampleRate: sr,
		smoothMs:   DefaultSVFSmoothingMs,
	}
	f.smoothCoeff = onePoleCoeffMs(f.smoothMs, sr)
	f.SetParamsImmediate(mode, cutoff, q, gainDB)
	return f
}

// SetSampleRate updates the filter sample rate and recomputes coefficients.
func (f *SVF) SetSampleRate(rate int) {
	sr := clampSampleRate(rate)
	f.sampleRate = sr
	f.targetCutoff = clampCutoff(f.targetCutoff, sr)
	f.cutoff = clampCutoff(f.cutoff, sr)
	f.smoothCoeff = onePoleCoeffMs(f.smoothMs, sr)
	f.updateCoeffs()
}

// SetSmoothingMs sets the 1-pole smoothing time constant in milliseconds for
// subsequent cutoff, Q, and gain changes. A value <= 0 disables smoothing.
func (f *SVF) SetSmoothingMs(ms float64) {
	if !isFinite64(ms) || ms < 0 {
		ms = 0
	}
	f.smoothMs = ms
	f.smoothCoeff = onePoleCoeffMs(ms, f.sampleRate)
}

// SetMode changes the filter mode and updates coefficients.
func (f *SVF) SetMode(mode FilterMode) {
	f.mode = mode
	f.updateCoeffs()
}

// SetCutoff sets the target cutoff frequency in Hz (smoothed on Process).
func (f *SVF) SetCutoff(hz float64) {
	t := clampCutoff(hz, f.sampleRate)
	f.targetCutoff = t
	if f.smoothMs <= 0 || t == f.cutoff {
		f.cutoff = t
		f.updateCoeffs()
		return
	}
	f.smoothing = true
}

// SetQ sets the target Q factor (smoothed on Process).
func (f *SVF) SetQ(q float64) {
	t := clampQ(q)
	f.targetQ = t
	if f.smoothMs <= 0 || t == f.q {
		f.q = t
		f.updateCoeffs()
		return
	}
	f.smoothing = true
}

// SetGainDB sets the target gain in dB for shelf and bell modes (smoothed on Process).
func (f *SVF) SetGainDB(db float64) {
	t := clampGainDB(db)
	f.targetGainDB = t
	if f.smoothMs <= 0 || t == f.gainDB {
		f.gainDB = t
		f.updateCoeffs()
		return
	}
	f.smoothing = true
}

// SetParams updates mode and target cutoff, Q, and gainDB (smoothed on Process).
func (f *SVF) SetParams(mode FilterMode, cutoff, q, gainDB float64) {
	f.mode = mode
	f.targetCutoff = clampCutoff(cutoff, f.sampleRate)
	f.targetQ = clampQ(q)
	f.targetGainDB = clampGainDB(gainDB)
	if f.smoothMs <= 0 {
		f.cutoff = f.targetCutoff
		f.q = f.targetQ
		f.gainDB = f.targetGainDB
		f.smoothing = false
		f.updateCoeffs()
		return
	}
	if f.cutoff != f.targetCutoff || f.q != f.targetQ || f.gainDB != f.targetGainDB {
		f.smoothing = true
	}
	f.updateCoeffs()
}

// SetParamsImmediate snaps mode, cutoff, Q, and gainDB immediately without smoothing.
func (f *SVF) SetParamsImmediate(mode FilterMode, cutoff, q, gainDB float64) {
	f.mode = mode
	f.cutoff = clampCutoff(cutoff, f.sampleRate)
	f.targetCutoff = f.cutoff
	f.q = clampQ(q)
	f.targetQ = f.q
	f.gainDB = clampGainDB(gainDB)
	f.targetGainDB = f.gainDB
	f.smoothing = false
	f.updateCoeffs()
}

// Mode returns the current filter mode.
func (f *SVF) Mode() FilterMode { return f.mode }

// Cutoff returns the target cutoff frequency in Hz.
func (f *SVF) Cutoff() float64 { return f.targetCutoff }

// Q returns the target Q factor.
func (f *SVF) Q() float64 { return f.targetQ }

// GainDB returns the target gain in dB.
func (f *SVF) GainDB() float64 { return f.targetGainDB }

// SetParam updates a single filter parameter by ID with zero heap allocations.
// Supported IDs: [ParamFilterCutoff], [ParamFilterQ], [ParamFilterGainDB],
// [ParamFilterMode], [ParamSVFSmoothingMs].
func (f *SVF) SetParam(paramID uint32, value float32) {
	switch paramID {
	case ParamFilterCutoff:
		f.SetCutoff(float64(value))
	case ParamFilterQ:
		f.SetQ(float64(value))
	case ParamFilterGainDB:
		f.SetGainDB(float64(value))
	case ParamFilterMode:
		m := FilterMode(int(math.Round(float64(value))))
		if m >= LowPass && m <= Bell {
			f.SetMode(m)
		}
	case ParamSVFSmoothingMs:
		f.SetSmoothingMs(float64(value))
	}
}

// Reset clears the filter integrator states and snaps smoothed parameters to
// their targets.
func (f *SVF) Reset() {
	f.ic1L, f.ic2L = 0, 0
	f.ic1R, f.ic2R = 0, 0
	f.cutoff = f.targetCutoff
	f.q = f.targetQ
	f.gainDB = f.targetGainDB
	f.smoothing = false
	f.updateCoeffs()
}

func (f *SVF) stepSmoothing() {
	c := f.smoothCoeff
	f.cutoff += c * (f.targetCutoff - f.cutoff)
	f.q += c * (f.targetQ - f.q)
	f.gainDB += c * (f.targetGainDB - f.gainDB)
	if math.Abs(f.targetCutoff-f.cutoff) <= 1e-4 &&
		math.Abs(f.targetQ-f.q) <= 1e-5 &&
		math.Abs(f.targetGainDB-f.gainDB) <= 1e-5 {
		f.cutoff = f.targetCutoff
		f.q = f.targetQ
		f.gainDB = f.targetGainDB
		f.smoothing = false
	}
	f.updateCoeffs()
}

func (f *SVF) updateCoeffs() {
	sr := float64(f.sampleRate)
	g := math.Tan(math.Pi * f.cutoff / sr)
	k := 1.0 / f.q

	switch f.mode {
	case LowPass:
		f.m0, f.m1, f.m2 = 0, 0, 1
	case HighPass:
		f.m0, f.m1, f.m2 = 1, -k, -1
	case BandPass:
		// Constant 0 dB peak gain at cutoff.
		f.m0, f.m1, f.m2 = 0, k, 0
	case Notch:
		f.m0, f.m1, f.m2 = 1, -k, 0
	case Bell:
		a := math.Pow(10.0, f.gainDB/40.0)
		k = 1.0 / (f.q * a)
		f.m0 = 1
		f.m1 = k * (a*a - 1)
		f.m2 = 0
	case LowShelf:
		a := math.Pow(10.0, f.gainDB/40.0)
		g /= math.Sqrt(a)
		f.m0 = 1
		f.m1 = k * (a - 1)
		f.m2 = a*a - 1
	case HighShelf:
		a := math.Pow(10.0, f.gainDB/40.0)
		g *= math.Sqrt(a)
		f.m0 = a * a
		f.m1 = k * (1 - a) * a
		f.m2 = 1 - a*a
	default:
		f.m0, f.m1, f.m2 = 0, 0, 1
	}

	f.a1 = 1.0 / (1.0 + g*(g+k))
	f.a2 = g * f.a1
	f.a3 = g * f.a2
}

// Process filters planar stereo buffers left and right in place.
func (f *SVF) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}

	ic1L, ic2L := f.ic1L, f.ic2L
	ic1R, ic2R := f.ic1R, f.ic2R

	if !f.smoothing {
		a1, a2, a3 := f.a1, f.a2, f.a3
		m0, m1, m2 := f.m0, f.m1, f.m2
		for i := range n {
			v0L := sanitize64(float64(left[i]))
			v3L := v0L - ic2L
			v1L := a1*ic1L + a2*v3L
			v2L := ic2L + a2*ic1L + a3*v3L
			ic1L = flushDenormal64(2*v1L - ic1L)
			ic2L = flushDenormal64(2*v2L - ic2L)
			left[i] = flushDenormal32(float32(m0*v0L + m1*v1L + m2*v2L))

			v0R := sanitize64(float64(right[i]))
			v3R := v0R - ic2R
			v1R := a1*ic1R + a2*v3R
			v2R := ic2R + a2*ic1R + a3*v3R
			ic1R = flushDenormal64(2*v1R - ic1R)
			ic2R = flushDenormal64(2*v2R - ic2R)
			right[i] = flushDenormal32(float32(m0*v0R + m1*v1R + m2*v2R))
		}
	} else {
		for i := range n {
			if f.smoothing {
				f.stepSmoothing()
			}
			a1, a2, a3 := f.a1, f.a2, f.a3
			m0, m1, m2 := f.m0, f.m1, f.m2

			v0L := sanitize64(float64(left[i]))
			v3L := v0L - ic2L
			v1L := a1*ic1L + a2*v3L
			v2L := ic2L + a2*ic1L + a3*v3L
			ic1L = flushDenormal64(2*v1L - ic1L)
			ic2L = flushDenormal64(2*v2L - ic2L)
			left[i] = flushDenormal32(float32(m0*v0L + m1*v1L + m2*v2L))

			v0R := sanitize64(float64(right[i]))
			v3R := v0R - ic2R
			v1R := a1*ic1R + a2*v3R
			v2R := ic2R + a2*ic1R + a3*v3R
			ic1R = flushDenormal64(2*v1R - ic1R)
			ic2R = flushDenormal64(2*v2R - ic2R)
			right[i] = flushDenormal32(float32(m0*v0R + m1*v1R + m2*v2R))
		}
	}

	f.ic1L, f.ic2L = ic1L, ic2L
	f.ic1R, f.ic2R = ic1R, ic2R
}

// ProcessMono filters a single mono buffer in place using the left channel state.
func (f *SVF) ProcessMono(buf []float32) {
	if len(buf) == 0 {
		return
	}
	ic1, ic2 := f.ic1L, f.ic2L
	if !f.smoothing {
		a1, a2, a3 := f.a1, f.a2, f.a3
		m0, m1, m2 := f.m0, f.m1, f.m2
		for i := range buf {
			v0 := sanitize64(float64(buf[i]))
			v3 := v0 - ic2
			v1 := a1*ic1 + a2*v3
			v2 := ic2 + a2*ic1 + a3*v3
			ic1 = flushDenormal64(2*v1 - ic1)
			ic2 = flushDenormal64(2*v2 - ic2)
			buf[i] = flushDenormal32(float32(m0*v0 + m1*v1 + m2*v2))
		}
	} else {
		for i := range buf {
			if f.smoothing {
				f.stepSmoothing()
			}
			v0 := sanitize64(float64(buf[i]))
			v3 := v0 - ic2
			v1 := f.a1*ic1 + f.a2*v3
			v2 := ic2 + f.a2*ic1 + f.a3*v3
			ic1 = flushDenormal64(2*v1 - ic1)
			ic2 = flushDenormal64(2*v2 - ic2)
			buf[i] = flushDenormal32(float32(f.m0*v0 + f.m1*v1 + f.m2*v2))
		}
	}
	f.ic1L, f.ic2L = ic1, ic2
}

// ProcessSampleMono filters a single mono sample using the left channel state.
func (f *SVF) ProcessSampleMono(in float32) float32 {
	if f.smoothing {
		f.stepSmoothing()
	}
	v0 := sanitize64(float64(in))
	v3 := v0 - f.ic2L
	v1 := f.a1*f.ic1L + f.a2*v3
	v2 := f.ic2L + f.a2*f.ic1L + f.a3*v3
	f.ic1L = flushDenormal64(2*v1 - f.ic1L)
	f.ic2L = flushDenormal64(2*v2 - f.ic2L)
	return flushDenormal32(float32(f.m0*v0 + f.m1*v1 + f.m2*v2))
}

// ProcessSampleStereo filters a single stereo sample pair.
func (f *SVF) ProcessSampleStereo(l, r float32) (float32, float32) {
	if f.smoothing {
		f.stepSmoothing()
	}
	v0L := sanitize64(float64(l))
	v3L := v0L - f.ic2L
	v1L := f.a1*f.ic1L + f.a2*v3L
	v2L := f.ic2L + f.a2*f.ic1L + f.a3*v3L
	f.ic1L = flushDenormal64(2*v1L - f.ic1L)
	f.ic2L = flushDenormal64(2*v2L - f.ic2L)
	outL := flushDenormal32(float32(f.m0*v0L + f.m1*v1L + f.m2*v2L))

	v0R := sanitize64(float64(r))
	v3R := v0R - f.ic2R
	v1R := f.a1*f.ic1R + f.a2*v3R
	v2R := f.ic2R + f.a2*f.ic1R + f.a3*v3R
	f.ic1R = flushDenormal64(2*v1R - f.ic1R)
	f.ic2R = flushDenormal64(2*v2R - f.ic2R)
	outR := flushDenormal32(float32(f.m0*v0R + f.m1*v1R + f.m2*v2R))

	return outL, outR
}
