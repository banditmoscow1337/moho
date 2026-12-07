package dsp

import (
	"math"
	"testing"
)

// TestDSP10sImpulse30sSilenceStability verifies Phase 5.1 stability criteria:
// 10 seconds of impulses followed by 30 seconds of silence through the full DSP
// chain without NaN, Inf, or denormal spikes, plus +18 dBFS Master Limiter
// brickwall compliance strictly within [-1.0, +1.0].
func TestDSP10sImpulse30sSilenceStability(t *testing.T) {
	const sr = 48000
	const block = 480 // 10 ms

	svf := NewSVF(sr, LowPass, 2500, 2.0, 0)
	bq := NewBiquad(sr, Bell, 1200, 1.5, 4.0)
	del := NewStereoDelay(sr, StereoDelayConfig{
		TimeL:    0.21,
		TimeR:    0.33,
		Feedback: 0.6,
		Damping:  0.4,
		Wet:      0.4,
		Dry:      1.0,
		PingPong: true,
	})
	rev := NewReverb(sr, PresetCave) // 4.5s RT60 long tail
	comp := NewCompressor(sr, DefaultCompressorConfig())
	lim := NewLimiter(sr, DefaultLimiterConfig())

	l := make([]float32, block)
	r := make([]float32, block)

	// 10 seconds of periodic +18 dBFS impulses (1000 blocks of 10 ms).
	amp18 := float32(dbToLinear(18.0))
	for b := range 1000 {
		clear(l)
		clear(r)
		if b%50 == 0 {
			l[0] = amp18
			r[0] = -amp18
			l[1] = -amp18 * 0.5
			r[1] = amp18 * 0.5
		}
		svf.Process(l, r)
		bq.Process(l, r)
		del.Process(l, r)
		rev.Process(l, r)
		comp.Process(l, r)
		lim.Process(l, r)

		assertFiniteAndNoDenormals(t, "chain-10s-L", l)
		assertFiniteAndNoDenormals(t, "chain-10s-R", r)
		for i := range l {
			if l[i] > 1.0 || l[i] < -1.0 || r[i] > 1.0 || r[i] < -1.0 {
				t.Fatalf("Master Limiter exceeded [-1,+1] during +18 dBFS burst at block %d sample %d: L=%v R=%v", b, i, l[i], r[i])
			}
		}
	}

	// 30 seconds of silence (3000 blocks of 10 ms).
	var finalTailPeak float32
	for b := range 3000 {
		clear(l)
		clear(r)
		svf.Process(l, r)
		bq.Process(l, r)
		del.Process(l, r)
		rev.Process(l, r)
		comp.Process(l, r)
		lim.Process(l, r)

		assertFiniteAndNoDenormals(t, "chain-30s-silence-L", l)
		assertFiniteAndNoDenormals(t, "chain-30s-silence-R", r)
		if b >= 2900 { // final 1 second
			for i := range l {
				if a := float32(math.Abs(float64(l[i]))); a > finalTailPeak {
					finalTailPeak = a
				}
				if a := float32(math.Abs(float64(r[i]))); a > finalTailPeak {
					finalTailPeak = a
				}
			}
		}
	}

	if finalTailPeak > 1e-4 {
		t.Fatalf("DSP chain failed to decay after 30s of silence: finalTailPeak = %e", finalTailPeak)
	}
}

// TestDistortionAndNoiseGateExtremeStability verifies that Distortion and
// NoiseGate produce zero NaN/Inf/denormals and never stick their envelopes
// under extreme spikes, NaN/Inf bursts, and subsequent silence.
func TestDistortionAndNoiseGateExtremeStability(t *testing.T) {
	const sr = 48000
	const block = 480 // 10 ms

	dist := NewDistortion(sr, DistortionConfig{
		Drive:            20.0,
		Curve:            DistAsymmetric,
		DownsampleFactor: 8,
		BitDepth:         6,
		Wet:              1.0,
		OutputGainDB:     0.0,
	})
	gate := NewNoiseGate(sr, NoiseGateConfig{
		ThresholdDB:  -42.0,
		HysteresisDB: 4.0,
		AttackMs:     2.0,
		HoldMs:       60.0,
		ReleaseMs:    80.0,
		FloorDB:      -60.0,
	})

	l := make([]float32, block)
	r := make([]float32, block)

	// Extreme alternating spikes (+24 dBFS, NaN, +/-Inf, subnormals).
	extreme := float32(dbToLinear(24.0))
	for b := range 200 {
		for i := range block {
			switch (b + i) % 7 {
			case 0:
				l[i] = extreme
				r[i] = -extreme
			case 1:
				l[i] = float32(math.NaN())
				r[i] = float32(math.Inf(1))
			case 2:
				l[i] = float32(math.Inf(-1))
				r[i] = 1e-35
			default:
				l[i] = 0.5
				r[i] = -0.5
			}
		}
		gate.Process(l, r)
		dist.Process(l, r)
		assertFiniteAndNoDenormals(t, "extreme-L", l)
		assertFiniteAndNoDenormals(t, "extreme-R", r)
	}

	// 5 seconds of silence: gate must close cleanly (no stuck envelope) and RMS decay to ~0.
	for range 500 {
		clear(l)
		clear(r)
		gate.Process(l, r)
		dist.Process(l, r)
		assertFiniteAndNoDenormals(t, "silence-L", l)
		assertFiniteAndNoDenormals(t, "silence-R", r)
	}

	if gate.IsOpen() {
		t.Fatal("NoiseGate envelope stuck open after extreme input + 5s silence")
	}
	if rms := gate.RMS(); rms > 1e-6 || !isFinite32(rms) {
		t.Fatalf("NoiseGate RMS failed to decay after extreme input + silence: %v", rms)
	}
	if peak := rms64(l); peak > 1e-6 {
		t.Fatalf("Distortion+NoiseGate output did not decay on silence: %e", peak)
	}
}
