package dsp

import "math"

// DistortionCurve selects the waveshaping transfer function for [Distortion].
type DistortionCurve int

// Supported waveshaping curves for [Distortion].
const (
	// DistSoftClip applies smooth hyperbolic tangent saturation.
	DistSoftClip DistortionCurve = iota
	// DistHardClip applies hard symmetrical clipping to [-1, +1].
	DistHardClip
	// DistAsymmetric applies asymmetric saturation (generating even harmonics
	// characteristic of radio/intercom overdrive).
	DistAsymmetric
)

// String returns the human-readable name of c.
func (c DistortionCurve) String() string {
	switch c {
	case DistSoftClip:
		return "SoftClip"
	case DistHardClip:
		return "HardClip"
	case DistAsymmetric:
		return "Asymmetric"
	default:
		return "Unknown"
	}
}

// DistortionConfig holds parameters for [Distortion].
type DistortionConfig struct {
	Drive            float64         // Input drive gain [1..20] (default 3.0).
	Curve            DistortionCurve // Waveshaper curve: DistSoftClip, DistHardClip, or DistAsymmetric.
	DownsampleFactor int             // Sample-and-hold decimation factor: 1 = off, 2..16 for radio/bitcrush.
	BitDepth         int             // Bit-depth quantization: 0 = off, 4..16 bits.
	Wet              float64         // Dry/wet mix [0..1] (default 1.0).
	OutputGainDB     float64         // Output trim gain in dB [-36..24] (default 0.0).
}

// DefaultDistortionConfig returns a general-purpose soft-clipping radio/overdrive configuration.
func DefaultDistortionConfig() DistortionConfig {
	return DistortionConfig{
		Drive:            3.0,
		Curve:            DistSoftClip,
		DownsampleFactor: 1,
		BitDepth:         0,
		Wet:              1.0,
		OutputGainDB:     0.0,
	}
}

// Parameter IDs for [Distortion] via [ParamSetter].
const (
	ParamDistDrive uint32 = iota + 1
	ParamDistWet
	ParamDistDownsample
	ParamDistBitDepth
	ParamDistCurve
	ParamDistOutputGainDB
)

// Distortion is a zero-allocation waveshaping distortion, sample-rate reducer,
// and bitcrusher implementing [Processor] and [ParamSetter].
type Distortion struct {
	sampleRate int
	cfg        DistortionConfig

	outGain        float64
	quantLevels    float64
	invQuantLevels float64

	holdL       float64
	holdR       float64
	holdCounter int
}

var (
	_ Processor   = (*Distortion)(nil)
	_ ParamSetter = (*Distortion)(nil)
)

// NewDistortion creates a new stereo distortion / radio-effect processor.
func NewDistortion(sampleRate int, cfg DistortionConfig) *Distortion {
	d := &Distortion{
		sampleRate: clampSampleRate(sampleRate),
	}
	d.SetConfig(cfg)
	return d
}

// SetSampleRate updates the processor sample rate.
func (d *Distortion) SetSampleRate(rate int) {
	d.sampleRate = clampSampleRate(rate)
}

// SetConfig updates distortion parameters without heap allocations.
func (d *Distortion) SetConfig(cfg DistortionConfig) {
	cfg.Drive = clamp64(cfg.Drive, 1.0, 20.0)
	if cfg.Curve < DistSoftClip || cfg.Curve > DistAsymmetric {
		cfg.Curve = DistSoftClip
	}
	if cfg.DownsampleFactor < 1 {
		cfg.DownsampleFactor = 1
	} else if cfg.DownsampleFactor > 16 {
		cfg.DownsampleFactor = 16
	}
	if cfg.BitDepth <= 0 {
		cfg.BitDepth = 0
	} else if cfg.BitDepth < 4 {
		cfg.BitDepth = 4
	} else if cfg.BitDepth > 16 {
		cfg.BitDepth = 16
	}
	cfg.Wet = clamp64(cfg.Wet, 0.0, 1.0)
	cfg.OutputGainDB = clamp64(cfg.OutputGainDB, -36.0, 24.0)

	d.cfg = cfg
	d.outGain = dbToLinear(cfg.OutputGainDB)
	if cfg.BitDepth > 0 {
		d.quantLevels = math.Exp2(float64(cfg.BitDepth - 1))
		d.invQuantLevels = 1.0 / d.quantLevels
	} else {
		d.quantLevels = 0
		d.invQuantLevels = 0
	}
}

// Config returns the current distortion configuration.
func (d *Distortion) Config() DistortionConfig { return d.cfg }

// SetParam updates a single distortion parameter by ID with zero heap allocations.
// Supported IDs: [ParamDistDrive], [ParamDistWet], [ParamDistDownsample],
// [ParamDistBitDepth], [ParamDistCurve], [ParamDistOutputGainDB].
func (d *Distortion) SetParam(paramID uint32, value float32) {
	cfg := d.cfg
	switch paramID {
	case ParamDistDrive:
		cfg.Drive = float64(value)
	case ParamDistWet:
		cfg.Wet = float64(value)
	case ParamDistDownsample:
		if isFinite32(value) {
			cfg.DownsampleFactor = int(math.Round(float64(value)))
		}
	case ParamDistBitDepth:
		if isFinite32(value) {
			cfg.BitDepth = int(math.Round(float64(value)))
		}
	case ParamDistCurve:
		if isFinite32(value) {
			cfg.Curve = DistortionCurve(int(math.Round(float64(value))))
		}
	case ParamDistOutputGainDB:
		cfg.OutputGainDB = float64(value)
	default:
		return
	}
	d.SetConfig(cfg)
}

// Reset clears the sample-and-hold decimation state.
func (d *Distortion) Reset() {
	d.holdL = 0
	d.holdR = 0
	d.holdCounter = 0
}

func shapeSample(x float64, curve DistortionCurve) float64 {
	switch curve {
	case DistHardClip:
		if x > 1.0 {
			return 1.0
		}
		if x < -1.0 {
			return -1.0
		}
		return x
	case DistAsymmetric:
		if x >= 0 {
			return math.Tanh(x * 1.4)
		}
		return math.Tanh(x*0.7) * 0.85
	default: // DistSoftClip
		return math.Tanh(x)
	}
}

// Process applies distortion, optional sample-rate reduction, and optional
// bit-depth quantization in place with zero heap allocations.
func (d *Distortion) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}

	drive := d.cfg.Drive
	curve := d.cfg.Curve
	ds := d.cfg.DownsampleFactor
	qLevels := d.quantLevels
	invQLevels := d.invQuantLevels
	wet := d.cfg.Wet
	dry := 1.0 - wet
	outGain := d.outGain

	holdL := d.holdL
	holdR := d.holdR
	holdCounter := d.holdCounter

	for i := range n {
		dryL := sanitize64(float64(left[i]))
		dryR := sanitize64(float64(right[i]))

		inL, inR := dryL, dryR
		if ds > 1 {
			if holdCounter == 0 {
				holdL = dryL
				holdR = dryR
			}
			holdCounter++
			if holdCounter >= ds {
				holdCounter = 0
			}
			inL, inR = holdL, holdR
		}

		wL := shapeSample(inL*drive, curve)
		wR := shapeSample(inR*drive, curve)

		if qLevels > 0 {
			wL = math.Round(wL*qLevels) * invQLevels
			wR = math.Round(wR*qLevels) * invQLevels
		}

		wL *= outGain
		wR *= outGain

		left[i] = flushDenormal32(float32(dryL*dry + wL*wet))
		right[i] = flushDenormal32(float32(dryR*dry + wR*wet))
	}

	d.holdL = flushDenormal64(holdL)
	d.holdR = flushDenormal64(holdR)
	d.holdCounter = holdCounter
}
