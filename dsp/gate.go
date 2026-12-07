package dsp

import (
	"math"
	"sync/atomic"
)

// NoiseGateConfig holds parameters for [NoiseGate].
type NoiseGateConfig struct {
	ThresholdDB  float64 // Gate open threshold in dBFS [-96..0] (default -42.0).
	HysteresisDB float64 // Close threshold offset below ThresholdDB in dB [0..24] (default 4.0).
	AttackMs     float64 // Open attack time constant in ms [0..500] (default 2.0).
	HoldMs       float64 // Hold duration before release after dropping below close threshold in ms [0..2000] (default 80.0).
	ReleaseMs    float64 // Close release time constant in ms [1..5000] (default 120.0).
	FloorDB      float64 // Closed attenuation floor in dB [-120..0], or -Inf for hard mute (default -60.0).
}

// DefaultNoiseGateConfig returns a speech/microphone noise-gate configuration.
func DefaultNoiseGateConfig() NoiseGateConfig {
	return NoiseGateConfig{
		ThresholdDB:  -42.0,
		HysteresisDB: 4.0,
		AttackMs:     2.0,
		HoldMs:       80.0,
		ReleaseMs:    120.0,
		FloorDB:      -60.0,
	}
}

const gateRMSWindowMs = 5.0

// Parameter IDs for [NoiseGate] via [ParamSetter].
const (
	ParamGateThresholdDB uint32 = iota + 1
	ParamGateHysteresisDB
	ParamGateHoldMs
	ParamGateReleaseMs
	ParamGateAttackMs
	ParamGateFloorDB
)

// NoiseGate is a stereo-linked noise gate with hysteresis, hold timer, and
// lock-free atomic VAD/RMS telemetry implementing [Processor] and [ParamSetter].
type NoiseGate struct {
	sampleRate int
	cfg        NoiseGateConfig

	openThresh   float64
	closeThresh  float64
	floorLinear  float64
	attackCoeff  float64
	releaseCoeff float64
	rmsCoeff     float64
	holdSamples  int

	rmsSq    float64
	env      float64
	gateOpen bool
	holdRem  int

	isOpen  atomic.Bool
	rmsBits atomic.Uint32
}

var (
	_ Processor   = (*NoiseGate)(nil)
	_ ParamSetter = (*NoiseGate)(nil)
)

// NewNoiseGate creates a new stereo noise gate with hysteresis and atomic VAD metrics.
func NewNoiseGate(sampleRate int, cfg NoiseGateConfig) *NoiseGate {
	g := &NoiseGate{
		sampleRate: clampSampleRate(sampleRate),
	}
	g.SetConfig(cfg)
	g.env = g.floorLinear
	return g
}

func (g *NoiseGate) updateCoeffs() {
	g.openThresh = dbToLinear(g.cfg.ThresholdDB)
	g.closeThresh = dbToLinear(g.cfg.ThresholdDB - g.cfg.HysteresisDB)
	if math.IsInf(g.cfg.FloorDB, -1) {
		g.floorLinear = 0.0
	} else {
		g.floorLinear = dbToLinear(g.cfg.FloorDB)
	}
	g.attackCoeff = onePoleDecayMs(g.cfg.AttackMs, g.sampleRate)
	g.releaseCoeff = onePoleDecayMs(g.cfg.ReleaseMs, g.sampleRate)
	g.rmsCoeff = onePoleDecayMs(gateRMSWindowMs, g.sampleRate)
	g.holdSamples = int(math.Round(g.cfg.HoldMs * 0.001 * float64(g.sampleRate)))
	if g.holdSamples < 0 {
		g.holdSamples = 0
	}
}

// SetSampleRate updates the sample rate and recomputes envelope and hold constants.
func (g *NoiseGate) SetSampleRate(rate int) {
	g.sampleRate = clampSampleRate(rate)
	g.updateCoeffs()
}

// SetConfig updates noise gate parameters without heap allocations.
func (g *NoiseGate) SetConfig(cfg NoiseGateConfig) {
	cfg.ThresholdDB = clamp64(cfg.ThresholdDB, -96.0, 0.0)
	cfg.HysteresisDB = clamp64(cfg.HysteresisDB, 0.0, 24.0)
	cfg.AttackMs = clamp64(cfg.AttackMs, 0.0, 500.0)
	cfg.HoldMs = clamp64(cfg.HoldMs, 0.0, 2000.0)
	cfg.ReleaseMs = clamp64(cfg.ReleaseMs, 1.0, 5000.0)
	if !math.IsInf(cfg.FloorDB, -1) {
		if math.IsNaN(cfg.FloorDB) {
			cfg.FloorDB = -60.0
		} else if cfg.FloorDB < -120.0 {
			cfg.FloorDB = -120.0
		} else if cfg.FloorDB > 0.0 {
			cfg.FloorDB = 0.0
		}
	}
	g.cfg = cfg
	g.updateCoeffs()
}

// Config returns the current noise gate configuration.
func (g *NoiseGate) Config() NoiseGateConfig { return g.cfg }

// SetParam updates a single noise gate parameter by ID with zero heap allocations.
// Supported IDs: [ParamGateThresholdDB], [ParamGateHysteresisDB],
// [ParamGateHoldMs], [ParamGateReleaseMs], [ParamGateAttackMs], [ParamGateFloorDB].
func (g *NoiseGate) SetParam(paramID uint32, value float32) {
	cfg := g.cfg
	switch paramID {
	case ParamGateThresholdDB:
		cfg.ThresholdDB = float64(value)
	case ParamGateHysteresisDB:
		cfg.HysteresisDB = float64(value)
	case ParamGateHoldMs:
		cfg.HoldMs = float64(value)
	case ParamGateReleaseMs:
		cfg.ReleaseMs = float64(value)
	case ParamGateAttackMs:
		cfg.AttackMs = float64(value)
	case ParamGateFloorDB:
		cfg.FloorDB = float64(value)
	default:
		return
	}
	g.SetConfig(cfg)
}

// IsOpen reports whether the gate is currently open (safe for concurrent reads).
func (g *NoiseGate) IsOpen() bool {
	return g.isOpen.Load()
}

// RMS returns the most recent smoothed input RMS level (safe for concurrent reads).
func (g *NoiseGate) RMS() float32 {
	return math.Float32frombits(g.rmsBits.Load())
}

// Reset clears the RMS detector, hold timer, envelope state, and atomic telemetry.
func (g *NoiseGate) Reset() {
	g.rmsSq = 0
	g.env = g.floorLinear
	g.gateOpen = false
	g.holdRem = 0
	g.isOpen.Store(false)
	g.rmsBits.Store(0)
}

// Process gates planar stereo buffers in place with zero heap allocations.
func (g *NoiseGate) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}

	openThresh := g.openThresh
	closeThresh := g.closeThresh
	floorLinear := g.floorLinear
	att := g.attackCoeff
	oneMinusAtt := 1.0 - att
	rel := g.releaseCoeff
	oneMinusRel := 1.0 - rel
	rmsCoeff := g.rmsCoeff
	oneMinusRMS := 1.0 - rmsCoeff
	holdSamples := g.holdSamples

	rmsSq := g.rmsSq
	env := g.env
	gateOpen := g.gateOpen
	holdRem := g.holdRem
	var rms float64

	for i := range n {
		sL := sanitize64(float64(left[i]))
		sR := sanitize64(float64(right[i]))

		sq := 0.5 * (sL*sL + sR*sR)
		rmsSq = flushDenormal64(rmsSq*rmsCoeff + sq*oneMinusRMS)
		rms = math.Sqrt(rmsSq)

		if gateOpen {
			if rms >= closeThresh {
				holdRem = holdSamples
			} else if holdRem > 0 {
				holdRem--
			} else {
				gateOpen = false
			}
		} else {
			if rms >= openThresh {
				gateOpen = true
				holdRem = holdSamples
			}
		}

		target := floorLinear
		if gateOpen {
			target = 1.0
		}
		if target > env {
			env = att*env + oneMinusAtt*target
		} else {
			env = rel*env + oneMinusRel*target
		}
		env = flushDenormal64(env)
		if env < floorLinear {
			env = floorLinear
		} else if env > 1.0 {
			env = 1.0
		}

		left[i] = flushDenormal32(float32(sL * env))
		right[i] = flushDenormal32(float32(sR * env))
	}

	g.rmsSq = rmsSq
	g.env = env
	g.gateOpen = gateOpen
	g.holdRem = holdRem
	g.isOpen.Store(gateOpen)
	g.rmsBits.Store(math.Float32bits(float32(rms)))
}
