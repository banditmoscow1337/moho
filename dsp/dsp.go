// Package dsp provides zero-allocation audio DSP processors operating on
// planar stereo float32 buffers (left, right []float32).
//
// All processors guard against IEEE 754 denormals (flushing values below 1e-20
// to zero) and sanitize NaN/Inf inputs in every IIR filter and delay line so
// audio callbacks remain click-free and bounded under all inputs.
package dsp

import "math"

// DefaultSampleRate is used when a non-positive sample rate is supplied.
const DefaultSampleRate = 48000

// DefaultQ is the Butterworth maximally-flat Q factor (1 / sqrt(2)).
const DefaultQ = math.Sqrt2 / 2

const (
	denormalThreshold   = 1e-20
	denormalThreshold32 = float32(1e-20)
	ln10Over20          = math.Ln10 / 20.0
)

// Processor processes planar stereo audio buffers in place with zero heap
// allocations in Process.
type Processor interface {
	SetSampleRate(rate int)
	Reset()
	Process(left, right []float32)
}

// SidechainProcessor is a Processor that accepts an external sidechain control
// signal (for example, ducking music or ambience from a weapons or dialogue bus).
type SidechainProcessor interface {
	Processor
	ProcessSidechain(left, right, scLeft, scRight []float32)
}

// ParamSetter is implemented by processors that support lock-free real-time
// parameter updates (for example via engine.Engine.SetEffectParam).
type ParamSetter interface {
	SetParam(paramID uint32, value float32)
}

// Parameter IDs for [SVF] and [Biquad] filters via [ParamSetter].
const (
	ParamFilterCutoff uint32 = iota + 1
	ParamFilterQ
	ParamFilterGainDB
	ParamFilterMode
	ParamSVFSmoothingMs
)

// FilterMode selects the transfer function for [SVF] and [Biquad] filters.
type FilterMode int

// Supported filter transfer functions for [SVF] and [Biquad].
const (
	LowPass FilterMode = iota
	HighPass
	BandPass
	Notch
	LowShelf
	HighShelf
	Bell
)

// String returns the human-readable name of m.
func (m FilterMode) String() string {
	switch m {
	case LowPass:
		return "LowPass"
	case HighPass:
		return "HighPass"
	case BandPass:
		return "BandPass"
	case Notch:
		return "Notch"
	case LowShelf:
		return "LowShelf"
	case HighShelf:
		return "HighShelf"
	case Bell:
		return "Bell"
	default:
		return "Unknown"
	}
}

func isFinite64(x float64) bool {
	return (math.Float64bits(x) & 0x7ff0000000000000) != 0x7ff0000000000000
}

func isFinite32(x float32) bool {
	return (math.Float32bits(x) & 0x7f800000) != 0x7f800000
}

func sanitize64(x float64) float64 {
	if !isFinite64(x) {
		return 0
	}
	return x
}

func sanitize32(x float32) float32 {
	if !isFinite32(x) {
		return 0
	}
	return x
}

func flushDenormal64(x float64) float64 {
	if !isFinite64(x) || (x > -denormalThreshold && x < denormalThreshold) {
		return 0
	}
	return x
}

func flushDenormal32(x float32) float32 {
	if !isFinite32(x) || (x > -denormalThreshold32 && x < denormalThreshold32) {
		return 0
	}
	return x
}

func clampSampleRate(rate int) int {
	if rate <= 0 {
		return DefaultSampleRate
	}
	return rate
}

func clamp64(x, lo, hi float64) float64 {
	if !isFinite64(x) {
		return lo
	}
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

func clampCutoff(cutoff float64, sampleRate int) float64 {
	maxHz := 0.49 * float64(sampleRate)
	if maxHz < 10.0 {
		maxHz = 10.0
	}
	if !isFinite64(cutoff) {
		return maxHz
	}
	if cutoff < 10.0 {
		return 10.0
	}
	if cutoff > maxHz {
		return maxHz
	}
	return cutoff
}

func clampQ(q float64) float64 {
	if !isFinite64(q) || q <= 0 {
		return DefaultQ
	}
	if q < 0.1 {
		return 0.1
	}
	if q > 20.0 {
		return 20.0
	}
	return q
}

func clampGainDB(db float64) float64 {
	if !isFinite64(db) {
		return 0
	}
	if db < -36.0 {
		return -36.0
	}
	if db > 36.0 {
		return 36.0
	}
	return db
}

// onePoleCoeffMs returns the 1-pole smoothing factor alpha = 1 - exp(-1/(tau*fs)).
func onePoleCoeffMs(timeMs float64, sampleRate int) float64 {
	if !isFinite64(timeMs) || timeMs <= 0 {
		return 1.0
	}
	tauSamples := timeMs * 0.001 * float64(sampleRate)
	if tauSamples <= 0 {
		return 1.0
	}
	return 1.0 - math.Exp(-1.0/tauSamples)
}

// onePoleDecayMs returns the 1-pole envelope decay factor exp(-1/(tau*fs)).
func onePoleDecayMs(timeMs float64, sampleRate int) float64 {
	if !isFinite64(timeMs) || timeMs <= 0 {
		return 0.0
	}
	tauSamples := timeMs * 0.001 * float64(sampleRate)
	if tauSamples <= 0 {
		return 0.0
	}
	return math.Exp(-1.0 / tauSamples)
}

func dbToLinear(db float64) float64 {
	if math.IsNaN(db) || math.IsInf(db, -1) {
		return 0
	}
	if math.IsInf(db, 1) {
		return math.Inf(1)
	}
	return math.Exp(db * ln10Over20)
}

func nextPow2(n int) int {
	if n <= 1 {
		return 1
	}
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}
