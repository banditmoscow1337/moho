package dsp

import "math"

// Biquad implements a static RBJ Audio EQ Cookbook second-order IIR filter
// using Transposed Direct Form II, suited for bus EQ (Music, Radio, UI).
type Biquad struct {
	sampleRate int
	mode       FilterMode
	cutoff     float64
	q          float64
	gainDB     float64

	b0, b1, b2 float64
	a1, a2     float64

	z1L, z2L float64
	z1R, z2R float64
}

var (
	_ Processor   = (*Biquad)(nil)
	_ ParamSetter = (*Biquad)(nil)
)

// NewBiquad creates a new RBJ Biquad filter.
func NewBiquad(sampleRate int, mode FilterMode, cutoff, q, gainDB float64) *Biquad {
	sr := clampSampleRate(sampleRate)
	b := &Biquad{
		sampleRate: sr,
		mode:       mode,
		cutoff:     clampCutoff(cutoff, sr),
		q:          clampQ(q),
		gainDB:     clampGainDB(gainDB),
	}
	b.updateCoeffs()
	return b
}

// SetSampleRate updates the sample rate and recomputes filter coefficients.
func (b *Biquad) SetSampleRate(rate int) {
	sr := clampSampleRate(rate)
	b.sampleRate = sr
	b.cutoff = clampCutoff(b.cutoff, sr)
	b.updateCoeffs()
}

// SetMode changes the filter mode and recomputes coefficients.
func (b *Biquad) SetMode(mode FilterMode) {
	b.mode = mode
	b.updateCoeffs()
}

// SetCutoff sets the center/cutoff frequency in Hz and recomputes coefficients.
func (b *Biquad) SetCutoff(hz float64) {
	b.cutoff = clampCutoff(hz, b.sampleRate)
	b.updateCoeffs()
}

// SetQ sets the Q factor and recomputes coefficients.
func (b *Biquad) SetQ(q float64) {
	b.q = clampQ(q)
	b.updateCoeffs()
}

// SetGainDB sets the gain in dB (for LowShelf, HighShelf, Bell) and recomputes coefficients.
func (b *Biquad) SetGainDB(db float64) {
	b.gainDB = clampGainDB(db)
	b.updateCoeffs()
}

// SetParams updates mode, cutoff, Q, and gainDB together and recomputes coefficients once.
func (b *Biquad) SetParams(mode FilterMode, cutoff, q, gainDB float64) {
	b.mode = mode
	b.cutoff = clampCutoff(cutoff, b.sampleRate)
	b.q = clampQ(q)
	b.gainDB = clampGainDB(gainDB)
	b.updateCoeffs()
}

// Mode returns the current filter mode.
func (b *Biquad) Mode() FilterMode { return b.mode }

// Cutoff returns the cutoff/center frequency in Hz.
func (b *Biquad) Cutoff() float64 { return b.cutoff }

// Q returns the Q factor.
func (b *Biquad) Q() float64 { return b.q }

// GainDB returns the gain in dB.
func (b *Biquad) GainDB() float64 { return b.gainDB }

// SetParam updates a single filter parameter by ID with zero heap allocations.
// Supported IDs: [ParamFilterCutoff], [ParamFilterQ], [ParamFilterGainDB], [ParamFilterMode].
func (b *Biquad) SetParam(paramID uint32, value float32) {
	switch paramID {
	case ParamFilterCutoff:
		b.SetCutoff(float64(value))
	case ParamFilterQ:
		b.SetQ(float64(value))
	case ParamFilterGainDB:
		b.SetGainDB(float64(value))
	case ParamFilterMode:
		m := FilterMode(int(math.Round(float64(value))))
		if m >= LowPass && m <= Bell {
			b.SetMode(m)
		}
	}
}

// Reset clears the filter delay states.
func (b *Biquad) Reset() {
	b.z1L, b.z2L = 0, 0
	b.z1R, b.z2R = 0, 0
}

func (b *Biquad) updateCoeffs() {
	w0 := 2.0 * math.Pi * b.cutoff / float64(b.sampleRate)
	cosW0 := math.Cos(w0)
	sinW0 := math.Sin(w0)
	alpha := sinW0 / (2.0 * b.q)

	var b0, b1, b2, a0, a1, a2 float64

	switch b.mode {
	case LowPass:
		b0 = (1 - cosW0) * 0.5
		b1 = 1 - cosW0
		b2 = b0
		a0 = 1 + alpha
		a1 = -2 * cosW0
		a2 = 1 - alpha
	case HighPass:
		b0 = (1 + cosW0) * 0.5
		b1 = -(1 + cosW0)
		b2 = b0
		a0 = 1 + alpha
		a1 = -2 * cosW0
		a2 = 1 - alpha
	case BandPass:
		// Constant 0 dB peak gain.
		b0 = alpha
		b1 = 0
		b2 = -alpha
		a0 = 1 + alpha
		a1 = -2 * cosW0
		a2 = 1 - alpha
	case Notch:
		b0 = 1
		b1 = -2 * cosW0
		b2 = 1
		a0 = 1 + alpha
		a1 = -2 * cosW0
		a2 = 1 - alpha
	case Bell:
		a := math.Pow(10.0, b.gainDB/40.0)
		b0 = 1 + alpha*a
		b1 = -2 * cosW0
		b2 = 1 - alpha*a
		a0 = 1 + alpha/a
		a1 = -2 * cosW0
		a2 = 1 - alpha/a
	case LowShelf:
		a := math.Pow(10.0, b.gainDB/40.0)
		twoSqrtAAlpha := 2.0 * math.Sqrt(a) * alpha
		b0 = a * ((a + 1) - (a-1)*cosW0 + twoSqrtAAlpha)
		b1 = 2 * a * ((a - 1) - (a+1)*cosW0)
		b2 = a * ((a + 1) - (a-1)*cosW0 - twoSqrtAAlpha)
		a0 = (a + 1) + (a-1)*cosW0 + twoSqrtAAlpha
		a1 = -2 * ((a - 1) + (a+1)*cosW0)
		a2 = (a + 1) + (a-1)*cosW0 - twoSqrtAAlpha
	case HighShelf:
		a := math.Pow(10.0, b.gainDB/40.0)
		twoSqrtAAlpha := 2.0 * math.Sqrt(a) * alpha
		b0 = a * ((a + 1) + (a-1)*cosW0 + twoSqrtAAlpha)
		b1 = -2 * a * ((a - 1) + (a+1)*cosW0)
		b2 = a * ((a + 1) + (a-1)*cosW0 - twoSqrtAAlpha)
		a0 = (a + 1) - (a-1)*cosW0 + twoSqrtAAlpha
		a1 = 2 * ((a - 1) - (a+1)*cosW0)
		a2 = (a + 1) - (a-1)*cosW0 - twoSqrtAAlpha
	default:
		b0, b1, b2 = 1, 0, 0
		a0, a1, a2 = 1, 0, 0
	}

	if a0 == 0 || !isFinite64(a0) {
		b.b0, b.b1, b.b2, b.a1, b.a2 = 1, 0, 0, 0, 0
		return
	}
	invA0 := 1.0 / a0
	b.b0 = b0 * invA0
	b.b1 = b1 * invA0
	b.b2 = b2 * invA0
	b.a1 = a1 * invA0
	b.a2 = a2 * invA0
}

// Process filters planar stereo buffers left and right in place.
func (b *Biquad) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}

	b0, b1, b2 := b.b0, b.b1, b.b2
	a1, a2 := b.a1, b.a2
	z1L, z2L := b.z1L, b.z2L
	z1R, z2R := b.z1R, b.z2R

	for i := range n {
		xL := sanitize64(float64(left[i]))
		yL := b0*xL + z1L
		z1L = flushDenormal64(b1*xL - a1*yL + z2L)
		z2L = flushDenormal64(b2*xL - a2*yL)
		left[i] = flushDenormal32(float32(yL))

		xR := sanitize64(float64(right[i]))
		yR := b0*xR + z1R
		z1R = flushDenormal64(b1*xR - a1*yR + z2R)
		z2R = flushDenormal64(b2*xR - a2*yR)
		right[i] = flushDenormal32(float32(yR))
	}

	b.z1L, b.z2L = z1L, z2L
	b.z1R, b.z2R = z1R, z2R
}

// ProcessMono filters a single mono buffer in place using the left channel state.
func (b *Biquad) ProcessMono(buf []float32) {
	if len(buf) == 0 {
		return
	}
	b0, b1, b2 := b.b0, b.b1, b.b2
	a1, a2 := b.a1, b.a2
	z1, z2 := b.z1L, b.z2L
	for i := range buf {
		x := sanitize64(float64(buf[i]))
		y := b0*x + z1
		z1 = flushDenormal64(b1*x - a1*y + z2)
		z2 = flushDenormal64(b2*x - a2*y)
		buf[i] = flushDenormal32(float32(y))
	}
	b.z1L, b.z2L = z1, z2
}
