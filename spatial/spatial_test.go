package spatial

import (
	"math"
	"testing"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestRolloffCurves(t *testing.T) {
	listener := DefaultListener()
	env := Environment{}

	// Inverse rolloff: at 2*MinDistance -> 0.5x amplitude relative to MinDistance.
	src := DefaultSource()
	src.MinDistance = 2.0
	src.MaxDistance = 20.0
	src.Rolloff = RolloffInverse

	src.Position = [3]float32{0, 0, -2}
	rNear := Compute(listener, src, env, 48000)
	src.Position = [3]float32{0, 0, -4}
	rMid := Compute(listener, src, env, 48000)
	if !almostEqual(float64(rMid.GainL/rNear.GainL), 0.5, 1e-4) {
		t.Errorf("RolloffInverse ratio at 2*MinDist = %.4f, want 0.5", rMid.GainL/rNear.GainL)
	}

	// Linear rolloff: 1 at MinDist, 0.5 at midpoint, 0 at MaxDist.
	src.Rolloff = RolloffLinear
	src.Position = [3]float32{0, 0, -11} // midpoint of [2, 20]
	rLinMid := Compute(listener, src, env, 48000)
	if !almostEqual(float64(rLinMid.GainL/rNear.GainL), 0.5, 1e-4) {
		t.Errorf("RolloffLinear midpoint ratio = %.4f, want 0.5", rLinMid.GainL/rNear.GainL)
	}
	src.Position = [3]float32{0, 0, -25}
	rLinFar := Compute(listener, src, env, 48000)
	if rLinFar.GainL != 0 || rLinFar.GainR != 0 {
		t.Errorf("RolloffLinear beyond MaxDist = (%v, %v), want (0, 0)", rLinFar.GainL, rLinFar.GainR)
	}

	// Logarithmic rolloff: 0.5 at geometric mean sqrt(min*max), 0 at MaxDist.
	src.Rolloff = RolloffLogarithmic
	src.MinDistance = 1.0
	src.MaxDistance = 16.0
	src.Position = [3]float32{0, 0, -4} // sqrt(1*16) = 4
	rLogGeo := Compute(listener, src, env, 48000)
	src.Position = [3]float32{0, 0, -1}
	rLogNear := Compute(listener, src, env, 48000)
	if !almostEqual(float64(rLogGeo.GainL/rLogNear.GainL), 0.5, 1e-4) {
		t.Errorf("RolloffLogarithmic geometric midpoint ratio = %.4f, want 0.5", rLogGeo.GainL/rLogNear.GainL)
	}
	src.Position = [3]float32{0, 0, -16}
	rLogFar := Compute(listener, src, env, 48000)
	if rLogFar.GainL != 0 || rLogFar.GainR != 0 {
		t.Errorf("RolloffLogarithmic at MaxDist = (%v, %v), want (0, 0)", rLogFar.GainL, rLogFar.GainR)
	}
}

func TestDirectionalCone(t *testing.T) {
	listener := DefaultListener()
	env := Environment{}

	src := DefaultSource()
	src.Position = [3]float32{0, 0, -5}
	src.ConeInnerAngle = 60.0
	src.ConeOuterAngle = 120.0
	src.ConeOuterGain = 0.2

	// Source pointing directly at listener (+Z from (0,0,-5) toward origin).
	src.Direction = [3]float32{0, 0, 1}
	rOnAxis := Compute(listener, src, env, 48000)

	// Source pointing directly away from listener (-Z).
	src.Direction = [3]float32{0, 0, -1}
	rBehind := Compute(listener, src, env, 48000)
	if !almostEqual(float64(rBehind.GainL/rOnAxis.GainL), 0.2, 1e-4) {
		t.Errorf("Cone outer gain ratio = %.4f, want 0.2", rBehind.GainL/rOnAxis.GainL)
	}

	// Source pointing 45° off-axis (halfway between innerHalf=30° and outerHalf=60°).
	s45 := float32(math.Sqrt2 / 2)
	src.Direction = [3]float32{s45, 0, s45}
	rMid := Compute(listener, src, env, 48000)
	if !almostEqual(float64(rMid.GainL/rOnAxis.GainL), 0.6, 1e-3) {
		t.Errorf("Cone mid-transition ratio = %.4f, want 0.6", rMid.GainL/rOnAxis.GainL)
	}
}

func TestDopplerShiftAndClamp(t *testing.T) {
	listener := DefaultListener()
	env := Environment{}
	src := DefaultSource()
	src.Position = [3]float32{0, 0, -10}

	// Approaching source (moving +Z toward listener) -> pitch > 1.
	src.Velocity = [3]float32{0, 0, 34.3} // 0.1 * c toward listener
	rApproach := Compute(listener, src, env, 48000)
	wantApproach := 343.0 / (343.0 - 34.3)
	if !almostEqual(float64(rApproach.DopplerPitch), wantApproach, 1e-4) {
		t.Errorf("Doppler approaching = %.4f, want %.4f", rApproach.DopplerPitch, wantApproach)
	}

	// Receding source (moving -Z away from listener) -> pitch < 1.
	src.Velocity = [3]float32{0, 0, -34.3}
	rRecede := Compute(listener, src, env, 48000)
	wantRecede := 343.0 / (343.0 + 34.3)
	if !almostEqual(float64(rRecede.DopplerPitch), wantRecede, 1e-4) {
		t.Errorf("Doppler receding = %.4f, want %.4f", rRecede.DopplerPitch, wantRecede)
	}

	// Supersonic clamp to [0.5, 2.0].
	src.Velocity = [3]float32{0, 0, 1000}
	if p := Compute(listener, src, env, 48000).DopplerPitch; p != 2.0 {
		t.Errorf("Doppler upper clamp = %v, want 2.0", p)
	}
	src.Velocity = [3]float32{0, 0, -2000}
	if p := Compute(listener, src, env, 48000).DopplerPitch; p != 0.5 {
		t.Errorf("Doppler lower clamp = %v, want 0.5", p)
	}
}

func TestITDSymmetryAndPan(t *testing.T) {
	listener := DefaultListener()
	env := Environment{}
	src := DefaultSource()

	// Directly ahead: symmetric gains and zero ITD.
	src.Position = [3]float32{0, 0, -5}
	rFront := Compute(listener, src, env, 48000)
	if !almostEqual(float64(rFront.GainL), float64(rFront.GainR), 1e-6) {
		t.Errorf("front source asymmetric gains: L=%v R=%v", rFront.GainL, rFront.GainR)
	}
	if rFront.DelaySamplesL != 0 || rFront.DelaySamplesR != 0 {
		t.Errorf("front source non-zero ITD: L=%v R=%v", rFront.DelaySamplesL, rFront.DelaySamplesR)
	}

	// Hard right (+X) vs hard left (-X): exact mirror symmetry, ~31.5 samples @ 48 kHz.
	src.Position = [3]float32{5, 0, 0}
	rRight := Compute(listener, src, env, 48000)
	src.Position = [3]float32{-5, 0, 0}
	rLeft := Compute(listener, src, env, 48000)

	if rRight.DelaySamplesR != 0 || rRight.DelaySamplesL < 28 || rRight.DelaySamplesL > 35 {
		t.Errorf("hard-right ITD = (L=%v, R=%v), want L in [28,35] and R=0", rRight.DelaySamplesL, rRight.DelaySamplesR)
	}
	if !almostEqual(float64(rRight.DelaySamplesL), float64(rLeft.DelaySamplesR), 1e-4) {
		t.Errorf("ITD asymmetry: right.DelayL=%v vs left.DelayR=%v", rRight.DelaySamplesL, rLeft.DelaySamplesR)
	}
	if !almostEqual(float64(rRight.GainR), float64(rLeft.GainL), 1e-5) ||
		!almostEqual(float64(rRight.GainL), float64(rLeft.GainR), 1e-5) {
		t.Errorf("Pan/ILD asymmetry: right=(%v,%v) left=(%v,%v)", rRight.GainL, rRight.GainR, rLeft.GainL, rLeft.GainR)
	}
}

func TestOcclusionAndAirAbsorptionCurves(t *testing.T) {
	listener := DefaultListener()
	src := DefaultSource()
	src.Position = [3]float32{0, 0, -2}

	// Clear line of sight.
	rClear := Compute(listener, src, Environment{}, 48000)
	if !almostEqual(float64(rClear.LowPassCutoffHz), 20000.0, 1.0) {
		t.Errorf("unoccluded cutoff = %.1f Hz, want 20000 Hz", rClear.LowPassCutoffHz)
	}

	// Full occlusion (1.0): cutoff -> 650 Hz, gain -> -14 dB (~0.1995).
	rOcc := Compute(listener, src, Environment{Occlusion: 1.0}, 48000)
	if !almostEqual(float64(rOcc.LowPassCutoffHz), 650.0, 1.0) {
		t.Errorf("full occlusion cutoff = %.1f Hz, want 650 Hz", rOcc.LowPassCutoffHz)
	}
	gainRatioDB := 20.0 * math.Log10(float64(rOcc.GainL/rClear.GainL))
	if !almostEqual(gainRatioDB, -14.0, 0.1) {
		t.Errorf("full occlusion attenuation = %.2f dB, want -14.0 dB", gainRatioDB)
	}

	// Obstruction increases ReverbSendGain compared to unobstructed.
	rObs := Compute(listener, src, Environment{Obstruction: 0.8}, 48000)
	if rObs.ReverbSendGain <= rClear.ReverbSendGain {
		t.Errorf("obstruction ReverbSendGain (%.3f) should exceed clear (%.3f)", rObs.ReverbSendGain, rClear.ReverbSendGain)
	}

	// Air absorption lowers cutoff with distance.
	src.Position = [3]float32{0, 0, -40}
	rFarAir := Compute(listener, src, Environment{AirAbsorption: 1.0}, 48000)
	if rFarAir.LowPassCutoffHz >= 15000.0 {
		t.Errorf("air absorption at 40m cutoff = %.1f Hz, want < 15000 Hz", rFarAir.LowPassCutoffHz)
	}
}

func BenchmarkComputeSpatial(b *testing.B) {
	listener := DefaultListener()
	src := DefaultSource()
	src.Position = [3]float32{8, 1.5, -12}
	src.Velocity = [3]float32{-5, 0, 10}
	env := Environment{Occlusion: 0.35, AirAbsorption: 0.5}

	var res SpatialResult
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res = Compute(listener, src, env, 48000)
	}
	_ = res
}
