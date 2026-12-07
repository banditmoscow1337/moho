package dsp

import "math"

// DetectionMode selects how [Compressor] measures the control signal level.
type DetectionMode int

// Level detection modes for [Compressor].
const (
	// DetectPeak tracks instantaneous absolute peak level across L/R.
	DetectPeak DetectionMode = iota
	// DetectRMS tracks a 5 ms 1-pole smoothed root-mean-square level across L/R.
	DetectRMS
)

// CompressorConfig holds parameters for [Compressor].
type CompressorConfig struct {
	ThresholdDB  float64       // Compression threshold in dBFS (e.g. -18.0).
	Ratio        float64       // Compression ratio >= 1.0 (e.g. 4.0).
	KneeDB       float64       // Soft-knee width in dB >= 0 (0 = hard knee).
	AttackMs     float64       // Attack time constant in ms (e.g. 10.0).
	ReleaseMs    float64       // Release time constant in ms (e.g. 100.0).
	MakeupGainDB float64       // Output makeup gain in dB.
	Detection    DetectionMode // DetectPeak or DetectRMS.
}

// DefaultCompressorConfig returns a general-purpose bus compressor configuration.
func DefaultCompressorConfig() CompressorConfig {
	return CompressorConfig{
		ThresholdDB:  -18.0,
		Ratio:        4.0,
		KneeDB:       6.0,
		AttackMs:     10.0,
		ReleaseMs:    100.0,
		MakeupGainDB: 0.0,
		Detection:    DetectPeak,
	}
}

const compressorRMSWindowMs = 5.0

// Compressor is a stereo-linked dynamic range compressor and sidechain ducker
// implementing both [Processor] and [SidechainProcessor].
type Compressor struct {
	sampleRate int
	cfg        CompressorConfig

	attackCoeff  float64
	releaseCoeff float64
	rmsCoeff     float64
	makeupLinear float64
	invRatioM1   float64 // 1/Ratio - 1 (<= 0)

	envDB float64 // Current smoothed gain reduction in dB (<= 0).
	rmsSq float64 // 1-pole smoothed mean-square detector state.
}

// Parameter IDs for [Compressor] via [ParamSetter].
const (
	ParamCompThresholdDB uint32 = iota + 1
	ParamCompRatio
	ParamCompKneeDB
	ParamCompAttackMs
	ParamCompReleaseMs
	ParamCompMakeupGainDB
	ParamCompDetection
)

var (
	_ Processor          = (*Compressor)(nil)
	_ SidechainProcessor = (*Compressor)(nil)
	_ ParamSetter        = (*Compressor)(nil)
)

// NewCompressor creates a new stereo compressor / sidechain ducker.
func NewCompressor(sampleRate int, cfg CompressorConfig) *Compressor {
	sr := clampSampleRate(sampleRate)
	c := &Compressor{
		sampleRate: sr,
	}
	c.SetConfig(cfg)
	return c
}

func (c *Compressor) updateCoeffs() {
	c.attackCoeff = onePoleDecayMs(c.cfg.AttackMs, c.sampleRate)
	c.releaseCoeff = onePoleDecayMs(c.cfg.ReleaseMs, c.sampleRate)
	c.rmsCoeff = onePoleDecayMs(compressorRMSWindowMs, c.sampleRate)
	c.makeupLinear = dbToLinear(c.cfg.MakeupGainDB)
	c.invRatioM1 = 1.0/c.cfg.Ratio - 1.0
}

// SetSampleRate updates the sample rate and recomputes envelope coefficients.
func (c *Compressor) SetSampleRate(rate int) {
	c.sampleRate = clampSampleRate(rate)
	c.updateCoeffs()
}

// SetConfig updates compressor parameters without heap allocations.
func (c *Compressor) SetConfig(cfg CompressorConfig) {
	cfg.ThresholdDB = clamp64(cfg.ThresholdDB, -96.0, 24.0)
	cfg.Ratio = clamp64(cfg.Ratio, 1.0, 100.0)
	cfg.KneeDB = clamp64(cfg.KneeDB, 0.0, 48.0)
	cfg.AttackMs = clamp64(cfg.AttackMs, 0.0, 2000.0)
	cfg.ReleaseMs = clamp64(cfg.ReleaseMs, 0.0, 5000.0)
	cfg.MakeupGainDB = clamp64(cfg.MakeupGainDB, -24.0, 36.0)
	c.cfg = cfg
	c.updateCoeffs()
}

// Config returns the current compressor configuration.
func (c *Compressor) Config() CompressorConfig { return c.cfg }

// SetParam updates a single compressor parameter by ID with zero heap allocations.
// Supported IDs: [ParamCompThresholdDB], [ParamCompRatio], [ParamCompKneeDB],
// [ParamCompAttackMs], [ParamCompReleaseMs], [ParamCompMakeupGainDB], [ParamCompDetection].
func (c *Compressor) SetParam(paramID uint32, value float32) {
	cfg := c.cfg
	switch paramID {
	case ParamCompThresholdDB:
		cfg.ThresholdDB = float64(value)
	case ParamCompRatio:
		cfg.Ratio = float64(value)
	case ParamCompKneeDB:
		cfg.KneeDB = float64(value)
	case ParamCompAttackMs:
		cfg.AttackMs = float64(value)
	case ParamCompReleaseMs:
		cfg.ReleaseMs = float64(value)
	case ParamCompMakeupGainDB:
		cfg.MakeupGainDB = float64(value)
	case ParamCompDetection:
		if value >= 0.5 {
			cfg.Detection = DetectRMS
		} else {
			cfg.Detection = DetectPeak
		}
	default:
		return
	}
	c.SetConfig(cfg)
}

// GainReductionDB returns the current smoothed gain reduction in dB (<= 0).
func (c *Compressor) GainReductionDB() float64 { return c.envDB }

// Reset clears the envelope follower and RMS detector states.
func (c *Compressor) Reset() {
	c.envDB = 0
	c.rmsSq = 0
}

// Process compresses planar stereo buffers using their own level as the
// detector signal.
func (c *Compressor) Process(left, right []float32) {
	c.ProcessSidechain(left, right, left, right)
}

// ProcessSidechain compresses planar stereo buffers left and right driven by
// the external sidechain buffers scLeft and scRight.
func (c *Compressor) ProcessSidechain(left, right, scLeft, scRight []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}

	scN := min(len(scLeft), len(scRight))
	thresh := c.cfg.ThresholdDB
	knee := c.cfg.KneeDB
	halfKnee := knee * 0.5
	invRatioM1 := c.invRatioM1
	att := c.attackCoeff
	rel := c.releaseCoeff
	rmsCoeff := c.rmsCoeff
	oneMinusRMS := 1.0 - rmsCoeff
	makeup := c.makeupLinear
	isRMS := c.cfg.Detection == DetectRMS

	envDB := c.envDB
	rmsSq := c.rmsSq

	for i := range n {
		var scL, scR float64
		if i < scN {
			scL = sanitize64(float64(scLeft[i]))
			scR = sanitize64(float64(scRight[i]))
		}

		var det float64
		if isRMS {
			sq := 0.5 * (scL*scL + scR*scR)
			rmsSq = flushDenormal64(rmsSq*rmsCoeff + sq*oneMinusRMS)
			det = math.Sqrt(rmsSq)
		} else {
			aL := math.Abs(scL)
			aR := math.Abs(scR)
			if aL > aR {
				det = aL
			} else {
				det = aR
			}
		}

		var levelDB float64
		if det <= 1e-12 {
			levelDB = -240.0
		} else {
			levelDB = 20.0 * math.Log10(det)
		}

		over := levelDB - thresh
		var targetGR float64
		if knee <= 0 {
			if over > 0 {
				targetGR = over * invRatioM1
			}
		} else {
			if over <= -halfKnee {
				targetGR = 0
			} else if over >= halfKnee {
				targetGR = over * invRatioM1
			} else {
				x := over + halfKnee
				targetGR = invRatioM1 * x * x / (2.0 * knee)
			}
		}

		// targetGR and envDB are <= 0; more negative means more attenuation (attack).
		if targetGR < envDB {
			envDB = att*envDB + (1.0-att)*targetGR
		} else {
			envDB = rel*envDB + (1.0-rel)*targetGR
		}
		envDB = flushDenormal64(envDB)

		gain := math.Exp(envDB*ln10Over20) * makeup
		left[i] = flushDenormal32(float32(sanitize64(float64(left[i])) * gain))
		right[i] = flushDenormal32(float32(sanitize64(float64(right[i])) * gain))
	}

	c.envDB = envDB
	c.rmsSq = rmsSq
}

// LimiterConfig holds parameters for the lookahead brickwall [Limiter].
type LimiterConfig struct {
	CeilingDB   float64 // Maximum output level in dBFS [-24 .. 0] (default 0.0 -> 1.0).
	LookaheadMs float64 // Lookahead window in milliseconds [0 .. 10] (default 3.0).
	ReleaseMs   float64 // Release time constant in milliseconds [1 .. 1000] (default 50.0).
}

// DefaultLimiterConfig returns a master bus brickwall limiter configuration
// with 3 ms lookahead and 0 dBFS ceiling.
func DefaultLimiterConfig() LimiterConfig {
	return LimiterConfig{
		CeilingDB:   0.0,
		LookaheadMs: 3.0,
		ReleaseMs:   50.0,
	}
}

const maxLimiterLookaheadMs = 10.0

// Limiter implements a zero-allocation lookahead brickwall master limiter.
//
// It uses a pre-allocated stereo lookahead buffer paired with an O(1) sliding
// window peak detector, fast lookahead attack, smooth release, and a strict
// ceiling clamp so even +18 dBFS transients remain strictly within
// [-ceiling, +ceiling].
type Limiter struct {
	sampleRate int
	cfg        LimiterConfig

	ceiling      float64
	ceiling32    float32
	lookahead    int
	attackCoeff  float64
	releaseCoeff float64

	delayL   []float32
	delayR   []float32
	writeIdx int

	// Pre-allocated monotonic decreasing deque for O(1) sliding-window peak.
	dqTime  []uint64
	dqVal   []float64
	dqCap   int
	dqHead  int
	dqTail  int
	dqCount int

	sampleCount uint64
	currentGain float64
}

// Parameter IDs for [Limiter] via [ParamSetter].
const (
	ParamLimiterCeilingDB uint32 = iota + 1
	ParamLimiterLookaheadMs
	ParamLimiterReleaseMs
)

var (
	_ Processor   = (*Limiter)(nil)
	_ ParamSetter = (*Limiter)(nil)
)

// NewLimiter creates a new lookahead brickwall limiter with pre-allocated
// lookahead buffers.
func NewLimiter(sampleRate int, cfg LimiterConfig) *Limiter {
	sr := clampSampleRate(sampleRate)
	l := &Limiter{
		sampleRate:  sr,
		currentGain: 1.0,
	}
	l.allocate(sr)
	l.SetConfig(cfg)
	return l
}

func (l *Limiter) allocate(sr int) {
	maxLook := int(math.Ceil(maxLimiterLookaheadMs*0.001*float64(sr))) + 1
	if maxLook < 2 {
		maxLook = 2
	}
	if len(l.delayL) != maxLook {
		l.delayL = make([]float32, maxLook)
		l.delayR = make([]float32, maxLook)
	} else {
		clear(l.delayL)
		clear(l.delayR)
	}
	dqCap := maxLook + 2
	if len(l.dqTime) != dqCap {
		l.dqTime = make([]uint64, dqCap)
		l.dqVal = make([]float64, dqCap)
	}
	l.dqCap = dqCap
	l.writeIdx = 0
	l.dqHead, l.dqTail, l.dqCount = 0, 0, 0
	l.sampleCount = 0
	l.currentGain = 1.0
}

func (l *Limiter) updateCoeffs() {
	l.ceiling = dbToLinear(l.cfg.CeilingDB)
	if l.ceiling > 1.0 {
		l.ceiling = 1.0
	}
	l.ceiling32 = float32(l.ceiling)

	look := int(math.Round(l.cfg.LookaheadMs * 0.001 * float64(l.sampleRate)))
	if look < 0 {
		look = 0
	}
	if look > len(l.delayL) {
		look = len(l.delayL)
	}
	if look != l.lookahead {
		l.lookahead = look
		l.Reset()
	}

	if l.cfg.LookaheadMs > 0 {
		// Reach ~98% of target attenuation over the lookahead window.
		l.attackCoeff = onePoleDecayMs(l.cfg.LookaheadMs*0.25, l.sampleRate)
	} else {
		l.attackCoeff = 0.0
	}
	l.releaseCoeff = onePoleDecayMs(l.cfg.ReleaseMs, l.sampleRate)
}

// SetSampleRate updates the sample rate, reallocating lookahead buffers if needed.
func (l *Limiter) SetSampleRate(rate int) {
	sr := clampSampleRate(rate)
	l.sampleRate = sr
	l.allocate(sr)
	l.updateCoeffs()
}

// SetConfig updates limiter parameters without heap allocations.
func (l *Limiter) SetConfig(cfg LimiterConfig) {
	cfg.CeilingDB = clamp64(cfg.CeilingDB, -24.0, 0.0)
	cfg.LookaheadMs = clamp64(cfg.LookaheadMs, 0.0, maxLimiterLookaheadMs)
	cfg.ReleaseMs = clamp64(cfg.ReleaseMs, 1.0, 1000.0)
	l.cfg = cfg
	l.updateCoeffs()
}

// Config returns the current limiter configuration.
func (l *Limiter) Config() LimiterConfig { return l.cfg }

// SetParam updates a single limiter parameter by ID with zero heap allocations.
// Supported IDs: [ParamLimiterCeilingDB], [ParamLimiterLookaheadMs], [ParamLimiterReleaseMs].
func (l *Limiter) SetParam(paramID uint32, value float32) {
	cfg := l.cfg
	switch paramID {
	case ParamLimiterCeilingDB:
		cfg.CeilingDB = float64(value)
	case ParamLimiterLookaheadMs:
		cfg.LookaheadMs = float64(value)
	case ParamLimiterReleaseMs:
		cfg.ReleaseMs = float64(value)
	default:
		return
	}
	l.SetConfig(cfg)
}

// LatencySamples returns the current lookahead latency in samples.
func (l *Limiter) LatencySamples() int { return l.lookahead }

// GainReductionDB returns the current gain reduction in dB (<= 0).
func (l *Limiter) GainReductionDB() float64 {
	if l.currentGain >= 1.0 {
		return 0
	}
	if l.currentGain <= 1e-12 {
		return -240.0
	}
	return 20.0 * math.Log10(l.currentGain)
}

// Reset clears the lookahead delay lines, peak window, and gain envelope.
func (l *Limiter) Reset() {
	clear(l.delayL)
	clear(l.delayR)
	l.writeIdx = 0
	l.dqHead, l.dqTail, l.dqCount = 0, 0, 0
	l.sampleCount = 0
	l.currentGain = 1.0
}

// Process limits planar stereo buffers left and right in place.
func (l *Limiter) Process(left, right []float32) {
	n := min(len(left), len(right))
	if n == 0 {
		return
	}

	ceiling := l.ceiling
	ceiling32 := l.ceiling32
	look := l.lookahead
	att := l.attackCoeff
	rel := l.releaseCoeff
	gain := l.currentGain

	if look == 0 {
		for i := range n {
			inL := sanitize64(float64(left[i]))
			inR := sanitize64(float64(right[i]))
			peak := math.Max(math.Abs(inL), math.Abs(inR))

			targetGain := 1.0
			if peak > ceiling {
				targetGain = ceiling / peak
			}
			if targetGain < gain {
				gain = targetGain
			} else {
				gain = rel*gain + (1.0-rel)*targetGain
				if targetGain == 1.0 && 1.0-gain < 1e-7 {
					gain = 1.0
				}
			}

			yL := flushDenormal32(float32(inL * gain))
			yR := flushDenormal32(float32(inR * gain))
			if yL > ceiling32 {
				yL = ceiling32
			} else if yL < -ceiling32 {
				yL = -ceiling32
			}
			if yR > ceiling32 {
				yR = ceiling32
			} else if yR < -ceiling32 {
				yR = -ceiling32
			}
			left[i] = yL
			right[i] = yR
		}
		l.currentGain = gain
		return
	}

	delayL, delayR := l.delayL, l.delayR
	w := l.writeIdx
	dqTime, dqVal := l.dqTime, l.dqVal
	dqCap := l.dqCap
	dqHead, dqTail, dqCount := l.dqHead, l.dqTail, l.dqCount
	t := l.sampleCount
	lookU64 := uint64(look)

	for i := range n {
		inL := sanitize64(float64(left[i]))
		inR := sanitize64(float64(right[i]))
		inPeak := math.Abs(inL)
		if aR := math.Abs(inR); aR > inPeak {
			inPeak = aR
		}

		// Read delayed sample and write incoming sample into the lookahead ring.
		outL := float64(delayL[w])
		outR := float64(delayR[w])
		delayL[w] = flushDenormal32(float32(inL))
		delayR[w] = flushDenormal32(float32(inR))
		w++
		if w >= look {
			w = 0
		}

		// Maintain monotonic decreasing deque of peaks over [t - look .. t].
		for dqCount > 0 {
			back := dqTail - 1
			if back < 0 {
				back = dqCap - 1
			}
			if dqVal[back] <= inPeak {
				dqTail = back
				dqCount--
			} else {
				break
			}
		}
		dqTime[dqTail] = t
		dqVal[dqTail] = inPeak
		dqTail++
		if dqTail >= dqCap {
			dqTail = 0
		}
		dqCount++

		for dqCount > 0 && dqTime[dqHead]+lookU64 < t {
			dqHead++
			if dqHead >= dqCap {
				dqHead = 0
			}
			dqCount--
		}

		windowPeak := dqVal[dqHead]
		targetGain := 1.0
		if windowPeak > ceiling {
			targetGain = ceiling / windowPeak
		}

		if targetGain < gain {
			gain = att*gain + (1.0-att)*targetGain
		} else {
			gain = rel*gain + (1.0-rel)*targetGain
			if targetGain == 1.0 && 1.0-gain < 1e-7 {
				gain = 1.0
			}
		}

		// Guarantee strict brickwall compliance on the exiting delayed sample.
		outPeak := math.Abs(outL)
		if aR := math.Abs(outR); aR > outPeak {
			outPeak = aR
		}
		if outPeak*gain > ceiling {
			gain = ceiling / outPeak
		}

		yL := flushDenormal32(float32(outL * gain))
		yR := flushDenormal32(float32(outR * gain))
		if yL > ceiling32 {
			yL = ceiling32
		} else if yL < -ceiling32 {
			yL = -ceiling32
		}
		if yR > ceiling32 {
			yR = ceiling32
		} else if yR < -ceiling32 {
			yR = -ceiling32
		}
		left[i] = yL
		right[i] = yR

		t++
	}

	l.writeIdx = w
	l.dqHead, l.dqTail, l.dqCount = dqHead, dqTail, dqCount
	l.sampleCount = t
	l.currentGain = gain
}
