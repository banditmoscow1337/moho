package dsp

import (
	"math"
	"testing"
)

func fillSine(buf []float32, sampleRate int, freqHz, amp float64, startSample int) {
	w := 2.0 * math.Pi * freqHz / float64(sampleRate)
	for i := range buf {
		buf[i] = float32(amp * math.Sin(w*float64(startSample+i)))
	}
}

func rms64(buf []float32) float64 {
	if len(buf) == 0 {
		return 0
	}
	var sum float64
	for _, s := range buf {
		v := float64(s)
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(buf)))
}

func measureGainDB(p Processor, sampleRate int, freqHz float64) float64 {
	p.Reset()
	const warmup = 4096
	const measure = 4096
	l := make([]float32, warmup)
	r := make([]float32, warmup)
	fillSine(l, sampleRate, freqHz, 0.5, 0)
	fillSine(r, sampleRate, freqHz, 0.5, 0)
	p.Process(l, r)

	ml := make([]float32, measure)
	mr := make([]float32, measure)
	fillSine(ml, sampleRate, freqHz, 0.5, warmup)
	fillSine(mr, sampleRate, freqHz, 0.5, warmup)
	inRMS := rms64(ml)
	p.Process(ml, mr)
	outRMS := rms64(ml)
	if outRMS <= 1e-12 {
		return -240.0
	}
	return 20.0 * math.Log10(outRMS/inRMS)
}

func assertFiniteAndNoDenormals(t *testing.T, name string, buf []float32) {
	t.Helper()
	for i, s := range buf {
		if !isFinite32(s) {
			t.Fatalf("%s: non-finite sample at [%d]: %v", name, i, s)
		}
		if s != 0 && s > -denormalThreshold32 && s < denormalThreshold32 {
			t.Fatalf("%s: denormal sample at [%d]: %e", name, i, s)
		}
	}
}

func TestSanitizeAndFlushDenormal(t *testing.T) {
	if got := sanitize64(math.NaN()); got != 0 {
		t.Fatalf("sanitize64(NaN) = %v, want 0", got)
	}
	if got := sanitize64(math.Inf(1)); got != 0 {
		t.Fatalf("sanitize64(+Inf) = %v, want 0", got)
	}
	if got := sanitize64(math.Inf(-1)); got != 0 {
		t.Fatalf("sanitize64(-Inf) = %v, want 0", got)
	}
	if got := flushDenormal64(1e-25); got != 0 {
		t.Fatalf("flushDenormal64(1e-25) = %v, want 0", got)
	}
	if got := flushDenormal64(-1e-25); got != 0 {
		t.Fatalf("flushDenormal64(-1e-25) = %v, want 0", got)
	}
	if got := flushDenormal64(1e-10); got != 1e-10 {
		t.Fatalf("flushDenormal64(1e-10) = %v, want 1e-10", got)
	}
	if got := flushDenormal32(float32(math.NaN())); got != 0 {
		t.Fatalf("flushDenormal32(NaN) = %v, want 0", got)
	}
	if got := flushDenormal32(1e-25); got != 0 {
		t.Fatalf("flushDenormal32(1e-25) = %v, want 0", got)
	}
}

func TestSVFFrequencyResponse(t *testing.T) {
	const sr = 48000

	// LowPass @ 1000 Hz
	lp := NewSVF(sr, LowPass, 1000, DefaultQ, 0)
	if g := measureGainDB(lp, sr, 100); math.Abs(g) > 0.5 {
		t.Errorf("SVF LowPass @100Hz = %.2f dB, want ~0 dB", g)
	}
	if g := measureGainDB(lp, sr, 1000); math.Abs(g-(-3.0)) > 0.5 {
		t.Errorf("SVF LowPass @1000Hz = %.2f dB, want ~-3 dB", g)
	}
	if g := measureGainDB(lp, sr, 8000); g > -30.0 {
		t.Errorf("SVF LowPass @8000Hz = %.2f dB, want < -30 dB", g)
	}

	// HighPass @ 1000 Hz
	hp := NewSVF(sr, HighPass, 1000, DefaultQ, 0)
	if g := measureGainDB(hp, sr, 100); g > -30.0 {
		t.Errorf("SVF HighPass @100Hz = %.2f dB, want < -30 dB", g)
	}
	if g := measureGainDB(hp, sr, 1000); math.Abs(g-(-3.0)) > 0.5 {
		t.Errorf("SVF HighPass @1000Hz = %.2f dB, want ~-3 dB", g)
	}
	if g := measureGainDB(hp, sr, 8000); math.Abs(g) > 0.5 {
		t.Errorf("SVF HighPass @8000Hz = %.2f dB, want ~0 dB", g)
	}

	// BandPass @ 1000 Hz, Q=2.0
	bp := NewSVF(sr, BandPass, 1000, 2.0, 0)
	if g := measureGainDB(bp, sr, 1000); math.Abs(g) > 0.5 {
		t.Errorf("SVF BandPass @1000Hz = %.2f dB, want ~0 dB", g)
	}
	if g := measureGainDB(bp, sr, 100); g > -15.0 {
		t.Errorf("SVF BandPass @100Hz = %.2f dB, want < -15 dB", g)
	}
	if g := measureGainDB(bp, sr, 8000); g > -15.0 {
		t.Errorf("SVF BandPass @8000Hz = %.2f dB, want < -15 dB", g)
	}

	// Notch @ 1000 Hz, Q=2.0
	notch := NewSVF(sr, Notch, 1000, 2.0, 0)
	if g := measureGainDB(notch, sr, 1000); g > -30.0 {
		t.Errorf("SVF Notch @1000Hz = %.2f dB, want < -30 dB", g)
	}
	if g := measureGainDB(notch, sr, 100); math.Abs(g) > 0.5 {
		t.Errorf("SVF Notch @100Hz = %.2f dB, want ~0 dB", g)
	}

	// Bell @ 1000 Hz, Q=1.5, +6 dB
	bell := NewSVF(sr, Bell, 1000, 1.5, 6.0)
	if g := measureGainDB(bell, sr, 1000); math.Abs(g-6.0) > 0.5 {
		t.Errorf("SVF Bell @1000Hz = %.2f dB, want ~+6 dB", g)
	}
	if g := measureGainDB(bell, sr, 100); math.Abs(g) > 0.5 {
		t.Errorf("SVF Bell @100Hz = %.2f dB, want ~0 dB", g)
	}

	// LowShelf @ 500 Hz, +6 dB
	ls := NewSVF(sr, LowShelf, 500, DefaultQ, 6.0)
	if g := measureGainDB(ls, sr, 60); math.Abs(g-6.0) > 0.6 {
		t.Errorf("SVF LowShelf @60Hz = %.2f dB, want ~+6 dB", g)
	}
	if g := measureGainDB(ls, sr, 8000); math.Abs(g) > 0.5 {
		t.Errorf("SVF LowShelf @8000Hz = %.2f dB, want ~0 dB", g)
	}

	// HighShelf @ 2000 Hz, -6 dB
	hs := NewSVF(sr, HighShelf, 2000, DefaultQ, -6.0)
	if g := measureGainDB(hs, sr, 100); math.Abs(g) > 0.5 {
		t.Errorf("SVF HighShelf @100Hz = %.2f dB, want ~0 dB", g)
	}
	if g := measureGainDB(hs, sr, 12000); math.Abs(g-(-6.0)) > 0.6 {
		t.Errorf("SVF HighShelf @12000Hz = %.2f dB, want ~-6 dB", g)
	}
}

func TestSVFFastModulationStability(t *testing.T) {
	const sr = 48000
	svf := NewSVF(sr, LowPass, 200, 4.0, 0)
	l := make([]float32, 64)
	r := make([]float32, 64)

	for block := range 200 {
		cutoff := 200.0 + float64(block%20)*800.0
		svf.SetCutoff(cutoff)
		fillSine(l, sr, 440, 0.5, block*64)
		fillSine(r, sr, 880, 0.5, block*64)
		svf.Process(l, r)
		assertFiniteAndNoDenormals(t, "SVF-mod-L", l)
		assertFiniteAndNoDenormals(t, "SVF-mod-R", r)
		for i := range l {
			if math.Abs(float64(l[i])) > 4.0 || math.Abs(float64(r[i])) > 4.0 {
				t.Fatalf("SVF blew up during fast modulation at block %d sample %d: L=%v R=%v", block, i, l[i], r[i])
			}
		}
	}
}

func TestBiquadFrequencyResponse(t *testing.T) {
	const sr = 48000

	lp := NewBiquad(sr, LowPass, 1000, DefaultQ, 0)
	if g := measureGainDB(lp, sr, 100); math.Abs(g) > 0.5 {
		t.Errorf("Biquad LowPass @100Hz = %.2f dB, want ~0 dB", g)
	}
	if g := measureGainDB(lp, sr, 1000); math.Abs(g-(-3.0)) > 0.5 {
		t.Errorf("Biquad LowPass @1000Hz = %.2f dB, want ~-3 dB", g)
	}
	if g := measureGainDB(lp, sr, 8000); g > -30.0 {
		t.Errorf("Biquad LowPass @8000Hz = %.2f dB, want < -30 dB", g)
	}

	hp := NewBiquad(sr, HighPass, 1000, DefaultQ, 0)
	if g := measureGainDB(hp, sr, 100); g > -30.0 {
		t.Errorf("Biquad HighPass @100Hz = %.2f dB, want < -30 dB", g)
	}
	if g := measureGainDB(hp, sr, 8000); math.Abs(g) > 0.5 {
		t.Errorf("Biquad HighPass @8000Hz = %.2f dB, want ~0 dB", g)
	}

	bp := NewBiquad(sr, BandPass, 1000, 2.0, 0)
	if g := measureGainDB(bp, sr, 1000); math.Abs(g) > 0.5 {
		t.Errorf("Biquad BandPass @1000Hz = %.2f dB, want ~0 dB", g)
	}
	if g := measureGainDB(bp, sr, 100); g > -15.0 {
		t.Errorf("Biquad BandPass @100Hz = %.2f dB, want < -15 dB", g)
	}

	notch := NewBiquad(sr, Notch, 1000, 2.0, 0)
	if g := measureGainDB(notch, sr, 1000); g > -30.0 {
		t.Errorf("Biquad Notch @1000Hz = %.2f dB, want < -30 dB", g)
	}

	bell := NewBiquad(sr, Bell, 1000, 1.5, 6.0)
	if g := measureGainDB(bell, sr, 1000); math.Abs(g-6.0) > 0.5 {
		t.Errorf("Biquad Bell @1000Hz = %.2f dB, want ~+6 dB", g)
	}

	ls := NewBiquad(sr, LowShelf, 500, DefaultQ, 6.0)
	if g := measureGainDB(ls, sr, 60); math.Abs(g-6.0) > 0.6 {
		t.Errorf("Biquad LowShelf @60Hz = %.2f dB, want ~+6 dB", g)
	}

	hs := NewBiquad(sr, HighShelf, 2000, DefaultQ, -6.0)
	if g := measureGainDB(hs, sr, 12000); math.Abs(g-(-6.0)) > 0.6 {
		t.Errorf("Biquad HighShelf @12000Hz = %.2f dB, want ~-6 dB", g)
	}
}

func TestStereoDelayTimingAndPingPong(t *testing.T) {
	const sr = 48000

	// Standard stereo delay timing & feedback.
	d := NewStereoDelay(sr, StereoDelayConfig{
		TimeL:    0.01, // 480 samples
		TimeR:    0.02, // 960 samples
		Feedback: 0.5,
		Damping:  0.0,
		Wet:      1.0,
		Dry:      0.0,
		PingPong: false,
	})
	l := make([]float32, 1500)
	r := make([]float32, 1500)
	l[0] = 1.0
	r[0] = 1.0
	d.Process(l, r)

	if math.Abs(float64(l[480])-1.0) > 1e-4 {
		t.Errorf("Delay L[480] = %v, want 1.0", l[480])
	}
	if math.Abs(float64(l[960])-0.5) > 1e-4 {
		t.Errorf("Delay L[960] = %v, want 0.5", l[960])
	}
	if math.Abs(float64(r[960])-1.0) > 1e-4 {
		t.Errorf("Delay R[960] = %v, want 1.0", r[960])
	}

	// Ping-pong mode: bounces L -> R -> L.
	pp := NewStereoDelay(sr, StereoDelayConfig{
		TimeL:    0.01, // 480 samples
		TimeR:    0.01, // 480 samples
		Feedback: 0.5,
		Damping:  0.0,
		Wet:      1.0,
		Dry:      0.0,
		PingPong: true,
	})
	pl := make([]float32, 1600)
	pr := make([]float32, 1600)
	pl[0] = 1.0
	pr[0] = 1.0
	pp.Process(pl, pr)

	if math.Abs(float64(pl[480])-1.0) > 1e-4 || pr[480] != 0 {
		t.Errorf("PingPong tap 1 @480: L=%v R=%v, want L=1 R=0", pl[480], pr[480])
	}
	if pl[960] != 0 || math.Abs(float64(pr[960])-0.5) > 1e-4 {
		t.Errorf("PingPong tap 2 @960: L=%v R=%v, want L=0 R=0.5", pl[960], pr[960])
	}
	if math.Abs(float64(pl[1440])-0.25) > 1e-4 || pr[1440] != 0 {
		t.Errorf("PingPong tap 3 @1440: L=%v R=%v, want L=0.25 R=0", pl[1440], pr[1440])
	}
}

func TestReverbPresetsAndDecay(t *testing.T) {
	const sr = 48000
	presets := []struct {
		name string
		cfg  ReverbConfig
	}{
		{"SmallRoom", PresetSmallRoom},
		{"Hall", PresetHall},
		{"Corridor", PresetCorridor},
		{"Cave", PresetCave},
		{"Outdoor", PresetOutdoor},
	}

	for _, tc := range presets {
		cfg := tc.cfg
		cfg.WetOnly = true
		rev := NewReverb(sr, cfg)
		l := make([]float32, sr/2)
		r := make([]float32, sr/2)
		l[0] = 1.0
		r[0] = 1.0
		rev.Process(l, r)
		assertFiniteAndNoDenormals(t, "Reverb-"+tc.name+"-L", l)
		assertFiniteAndNoDenormals(t, "Reverb-"+tc.name+"-R", r)

		if rms64(l) <= 1e-4 || rms64(r) <= 1e-4 {
			t.Errorf("Reverb %s produced silent tail: rmsL=%e rmsR=%e", tc.name, rms64(l), rms64(r))
		}
		// With PreDelay > 0 and WetOnly, sample 0 must have no dry leak.
		if cfg.PreDelay > 0 && (l[0] != 0 || r[0] != 0) {
			t.Errorf("Reverb %s WetOnly leaked dry impulse at sample 0: L=%v R=%v", tc.name, l[0], r[0])
		}
	}

	// Verify RT60 decay progression for DecayTime = 1.0s.
	rev := NewReverb(sr, ReverbConfig{
		RoomSize:    1.0,
		DecayTime:   1.0,
		Damping:     0.1,
		PreDelay:    0.0,
		StereoWidth: 1.0,
		WetOnly:     true,
	})
	block := make([]float32, 480)
	blockR := make([]float32, 480)
	block[0] = 1.0
	blockR[0] = 1.0

	var earlyRMS, lateRMS float64
	for b := range 120 { // 1.2 seconds
		if b > 0 {
			clear(block)
			clear(blockR)
		}
		rev.Process(block, blockR)
		if b == 5 { // ~50-60 ms
			earlyRMS = rms64(block)
		}
		if b == 105 { // ~1.05 s
			lateRMS = rms64(block)
		}
	}
	if earlyRMS <= 0 || lateRMS <= 0 {
		t.Fatalf("unexpected zero reverb energy: early=%e late=%e", earlyRMS, lateRMS)
	}
	dropDB := 20.0 * math.Log10(lateRMS/earlyRMS)
	if dropDB > -40.0 || dropDB < -80.0 {
		t.Errorf("Reverb 1.0s RT60 drop = %.2f dB, want around -60 dB (-80..-40 dB)", dropDB)
	}
}

func TestCompressorAndSidechain(t *testing.T) {
	const sr = 48000

	for _, mode := range []DetectionMode{DetectPeak, DetectRMS} {
		comp := NewCompressor(sr, CompressorConfig{
			ThresholdDB:  -18.0,
			Ratio:        4.0,
			KneeDB:       0.0,
			AttackMs:     2.0,
			ReleaseMs:    50.0,
			MakeupGainDB: 0.0,
			Detection:    mode,
		})

		// Below threshold (-30 dBFS): no compression.
		quietAmp := dbToLinear(-30.0)
		l := make([]float32, 2048)
		r := make([]float32, 2048)
		fillSine(l, sr, 440, quietAmp, 0)
		fillSine(r, sr, 440, quietAmp, 0)
		comp.Process(l, r)
		if gr := comp.GainReductionDB(); math.Abs(gr) > 0.1 {
			t.Errorf("Compressor(mode=%d) below threshold GR = %.2f dB, want ~0 dB", mode, gr)
		}

		// Above threshold (-6 dBFS): significant compression.
		comp.Reset()
		loudAmp := dbToLinear(-6.0)
		fillSine(l, sr, 440, loudAmp, 0)
		fillSine(r, sr, 440, loudAmp, 0)
		comp.Process(l, r)
		if gr := comp.GainReductionDB(); gr > -4.0 {
			t.Errorf("Compressor(mode=%d) above threshold GR = %.2f dB, want < -4 dB", mode, gr)
		}
	}

	// Sidechain ducking: loud sidechain ducks quiet music, then releases.
	ducker := NewCompressor(sr, CompressorConfig{
		ThresholdDB: -20.0,
		Ratio:       8.0,
		KneeDB:      2.0,
		AttackMs:    2.0,
		ReleaseMs:   40.0,
		Detection:   DetectPeak,
	})
	musicL := make([]float32, 2048)
	musicR := make([]float32, 2048)
	scL := make([]float32, 2048)
	scR := make([]float32, 2048)

	// Phase 1: sidechain active.
	fillSine(musicL, sr, 440, 0.25, 0)
	fillSine(musicR, sr, 440, 0.25, 0)
	fillSine(scL, sr, 100, 1.0, 0)
	fillSine(scR, sr, 100, 1.0, 0)
	ducker.ProcessSidechain(musicL, musicR, scL, scR)
	duckedRMS := rms64(musicL[1024:])
	if duckedRMS >= 0.10 {
		t.Errorf("Sidechain ducked RMS = %.4f, want < 0.10", duckedRMS)
	}

	// Phase 2: sidechain silent -> music recovers.
	clear(scL)
	clear(scR)
	for b := range 10 {
		fillSine(musicL, sr, 440, 0.25, (b+1)*2048)
		fillSine(musicR, sr, 440, 0.25, (b+1)*2048)
		ducker.ProcessSidechain(musicL, musicR, scL, scR)
	}
	recoveredRMS := rms64(musicL[1024:])
	if recoveredRMS <= duckedRMS*1.5 {
		t.Errorf("Sidechain failed to recover: ducked=%.4f recovered=%.4f", duckedRMS, recoveredRMS)
	}
}

func TestLimiterBrickwallPlus18dBFS(t *testing.T) {
	const sr = 48000
	amp18dB := dbToLinear(18.0) // ~7.943

	for _, lookMs := range []float64{0.0, 3.0, 5.0} {
		lim := NewLimiter(sr, LimiterConfig{
			CeilingDB:   0.0,
			LookaheadMs: lookMs,
			ReleaseMs:   50.0,
		})

		l := make([]float32, 4800)
		r := make([]float32, 4800)
		fillSine(l, sr, 440, amp18dB, 0)
		fillSine(r, sr, 660, amp18dB, 0)
		// Inject extreme +24 dBFS transient spikes.
		l[100] = 16.0
		r[500] = -16.0

		lim.Process(l, r)
		assertFiniteAndNoDenormals(t, "Limiter-L", l)
		assertFiniteAndNoDenormals(t, "Limiter-R", r)

		var maxAbs float32
		for i := range l {
			if a := float32(math.Abs(float64(l[i]))); a > maxAbs {
				maxAbs = a
			}
			if a := float32(math.Abs(float64(r[i]))); a > maxAbs {
				maxAbs = a
			}
		}
		if maxAbs > 1.0 {
			t.Fatalf("Limiter(look=%.1fms) exceeded [-1, +1]: peak = %v", lookMs, maxAbs)
		}
		if maxAbs < 0.8 {
			t.Fatalf("Limiter(look=%.1fms) over-attenuated +18 dBFS signal: peak = %v", lookMs, maxAbs)
		}
	}
}

func TestAllProcessorsStabilityNaNAndSilence(t *testing.T) {
	const sr = 48000
	const blockSize = 480
	silenceBlocks := 3000 // 30 seconds @ 48 kHz
	if testing.Short() {
		silenceBlocks = 300 // 3 seconds in -short mode
	}

	processors := []struct {
		name string
		proc Processor
	}{
		{"SVF", NewSVF(sr, LowPass, 1200, 2.5, 0)},
		{"Biquad", NewBiquad(sr, Bell, 1000, 2.0, 6.0)},
		{"StereoDelay", NewStereoDelay(sr, DefaultStereoDelayConfig())},
		{"Reverb", NewReverb(sr, PresetHall)},
		{"Compressor", NewCompressor(sr, DefaultCompressorConfig())},
		{"Limiter", NewLimiter(sr, DefaultLimiterConfig())},
		{"Distortion", NewDistortion(sr, DistortionConfig{Drive: 8, Curve: DistAsymmetric, DownsampleFactor: 4, BitDepth: 8, Wet: 1.0})},
		{"NoiseGate", NewNoiseGate(sr, DefaultNoiseGateConfig())},
	}

	l := make([]float32, blockSize)
	r := make([]float32, blockSize)

	for _, tc := range processors {
		// Feed NaN, +Inf, -Inf, and an impulse.
		clear(l)
		clear(r)
		l[0] = float32(math.NaN())
		r[0] = float32(math.Inf(1))
		l[1] = float32(math.Inf(-1))
		r[1] = float32(math.NaN())
		l[2] = 1.0
		r[2] = -1.0
		tc.proc.Process(l, r)
		assertFiniteAndNoDenormals(t, tc.name+"-impulse-L", l)
		assertFiniteAndNoDenormals(t, tc.name+"-impulse-R", r)

		// Feed prolonged silence and verify no NaN/Inf/denormals.
		for range silenceBlocks {
			clear(l)
			clear(r)
			tc.proc.Process(l, r)
			assertFiniteAndNoDenormals(t, tc.name+"-silence-L", l)
			assertFiniteAndNoDenormals(t, tc.name+"-silence-R", r)
		}
	}
}

func TestZeroAllocsProcess(t *testing.T) {
	const sr = 48000
	const n = 480
	l := make([]float32, n)
	r := make([]float32, n)
	scL := make([]float32, n)
	scR := make([]float32, n)
	fillSine(l, sr, 440, 0.5, 0)
	fillSine(r, sr, 660, 0.5, 0)
	fillSine(scL, sr, 100, 0.8, 0)
	fillSine(scR, sr, 100, 0.8, 0)

	cases := []struct {
		name string
		fn   func()
	}{
		{"SVF", func() {
			p := NewSVF(sr, LowPass, 1500, DefaultQ, 0)
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("SVF.Process allocs = %v, want 0", allocs)
			}
		}},
		{"Biquad", func() {
			p := NewBiquad(sr, Bell, 1000, 1.5, 4.0)
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("Biquad.Process allocs = %v, want 0", allocs)
			}
		}},
		{"StereoDelay", func() {
			p := NewStereoDelay(sr, DefaultStereoDelayConfig())
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("StereoDelay.Process allocs = %v, want 0", allocs)
			}
		}},
		{"Reverb", func() {
			p := NewReverb(sr, PresetHall)
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("Reverb.Process allocs = %v, want 0", allocs)
			}
		}},
		{"Compressor", func() {
			p := NewCompressor(sr, DefaultCompressorConfig())
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("Compressor.Process allocs = %v, want 0", allocs)
			}
			if allocs := testing.AllocsPerRun(100, func() { p.ProcessSidechain(l, r, scL, scR) }); allocs != 0 {
				t.Errorf("Compressor.ProcessSidechain allocs = %v, want 0", allocs)
			}
		}},
		{"Limiter", func() {
			p := NewLimiter(sr, DefaultLimiterConfig())
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("Limiter.Process allocs = %v, want 0", allocs)
			}
		}},
		{"Distortion", func() {
			p := NewDistortion(sr, DistortionConfig{Drive: 6, Curve: DistSoftClip, DownsampleFactor: 4, BitDepth: 8, Wet: 0.8})
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("Distortion.Process allocs = %v, want 0", allocs)
			}
		}},
		{"NoiseGate", func() {
			p := NewNoiseGate(sr, DefaultNoiseGateConfig())
			if allocs := testing.AllocsPerRun(100, func() { p.Process(l, r) }); allocs != 0 {
				t.Errorf("NoiseGate.Process allocs = %v, want 0", allocs)
			}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.fn()
		})
	}
}

func benchmarkProcessor(b *testing.B, p Processor) {
	const sr = 48000
	const n = 480 // 10 ms @ 48 kHz
	l := make([]float32, n)
	r := make([]float32, n)
	fillSine(l, sr, 440, 0.5, 0)
	fillSine(r, sr, 660, 0.5, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		p.Process(l, r)
	}
}

func BenchmarkSVF(b *testing.B) {
	benchmarkProcessor(b, NewSVF(48000, LowPass, 1500, DefaultQ, 0))
}

func BenchmarkSVFModulated(b *testing.B) {
	const sr = 48000
	const n = 480
	p := NewSVF(sr, LowPass, 1500, DefaultQ, 0)
	l := make([]float32, n)
	r := make([]float32, n)
	fillSine(l, sr, 440, 0.5, 0)
	fillSine(r, sr, 660, 0.5, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		p.SetCutoff(500.0 + float64(i&63)*100.0)
		p.Process(l, r)
	}
}

func BenchmarkBiquad(b *testing.B) {
	benchmarkProcessor(b, NewBiquad(48000, Bell, 1000, 1.5, 4.0))
}

func BenchmarkStereoDelay(b *testing.B) {
	benchmarkProcessor(b, NewStereoDelay(48000, DefaultStereoDelayConfig()))
}

func BenchmarkReverb(b *testing.B) {
	benchmarkProcessor(b, NewReverb(48000, PresetHall))
}

func BenchmarkCompressor(b *testing.B) {
	benchmarkProcessor(b, NewCompressor(48000, DefaultCompressorConfig()))
}

func BenchmarkCompressorSidechain(b *testing.B) {
	const sr = 48000
	const n = 480
	p := NewCompressor(sr, DefaultCompressorConfig())
	l := make([]float32, n)
	r := make([]float32, n)
	scL := make([]float32, n)
	scR := make([]float32, n)
	fillSine(l, sr, 440, 0.5, 0)
	fillSine(r, sr, 660, 0.5, 0)
	fillSine(scL, sr, 100, 0.8, 0)
	fillSine(scR, sr, 100, 0.8, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		p.ProcessSidechain(l, r, scL, scR)
	}
}

func BenchmarkLimiter(b *testing.B) {
	benchmarkProcessor(b, NewLimiter(48000, DefaultLimiterConfig()))
}

func BenchmarkDistortion(b *testing.B) {
	benchmarkProcessor(b, NewDistortion(48000, DistortionConfig{
		Drive:            6.0,
		Curve:            DistSoftClip,
		DownsampleFactor: 4,
		BitDepth:         8,
		Wet:              0.8,
	}))
}

func BenchmarkNoiseGate(b *testing.B) {
	benchmarkProcessor(b, NewNoiseGate(48000, DefaultNoiseGateConfig()))
}

func TestProcessorsSetParam(t *testing.T) {
	sv := NewSVF(48000, LowPass, 1000, DefaultQ, 0)
	sv.SetParam(ParamFilterCutoff, 2500)
	sv.SetParam(ParamFilterQ, 2.0)
	sv.SetParam(ParamFilterGainDB, 3.0)
	sv.SetParam(ParamFilterMode, float32(HighPass))
	sv.SetParam(ParamSVFSmoothingMs, 10.0)
	if sv.Cutoff() != 2500 || sv.Q() != 2.0 || sv.GainDB() != 3.0 || sv.Mode() != HighPass {
		t.Fatalf("SVF SetParam mismatch: cutoff=%v q=%v gain=%v mode=%v", sv.Cutoff(), sv.Q(), sv.GainDB(), sv.Mode())
	}

	bq := NewBiquad(48000, LowPass, 1000, DefaultQ, 0)
	bq.SetParam(ParamFilterCutoff, 1500)
	bq.SetParam(ParamFilterQ, 1.5)
	bq.SetParam(ParamFilterGainDB, -4.0)
	bq.SetParam(ParamFilterMode, float32(Bell))
	if bq.Cutoff() != 1500 || bq.Q() != 1.5 || bq.GainDB() != -4.0 || bq.Mode() != Bell {
		t.Fatalf("Biquad SetParam mismatch: cutoff=%v q=%v gain=%v mode=%v", bq.Cutoff(), bq.Q(), bq.GainDB(), bq.Mode())
	}

	dl := NewStereoDelay(48000, DefaultStereoDelayConfig())
	dl.SetParam(ParamDelayTimeL, 0.1)
	dl.SetParam(ParamDelayTimeR, 0.2)
	dl.SetParam(ParamDelayFeedback, 0.5)
	dl.SetParam(ParamDelayDamping, 0.4)
	dl.SetParam(ParamDelayWet, 0.6)
	dl.SetParam(ParamDelayDry, 0.8)
	dl.SetParam(ParamDelayPingPong, 1.0)
	dcfg := dl.Config()
	if math.Abs(dcfg.TimeL-0.1) > 1e-6 || math.Abs(dcfg.TimeR-0.2) > 1e-6 || !dcfg.PingPong || math.Abs(dcfg.Wet-0.6) > 1e-6 {
		t.Fatalf("StereoDelay SetParam mismatch: %+v", dcfg)
	}

	comp := NewCompressor(48000, DefaultCompressorConfig())
	comp.SetParam(ParamCompThresholdDB, -24.0)
	comp.SetParam(ParamCompRatio, 8.0)
	comp.SetParam(ParamCompMakeupGainDB, 6.0)
	comp.SetParam(ParamCompDetection, 1.0)
	ccfg := comp.Config()
	if ccfg.ThresholdDB != -24.0 || ccfg.Ratio != 8.0 || ccfg.MakeupGainDB != 6.0 || ccfg.Detection != DetectRMS {
		t.Fatalf("Compressor SetParam mismatch: %+v", ccfg)
	}

	lim := NewLimiter(48000, DefaultLimiterConfig())
	lim.SetParam(ParamLimiterCeilingDB, -3.0)
	lim.SetParam(ParamLimiterReleaseMs, 120.0)
	lcfg := lim.Config()
	if lcfg.CeilingDB != -3.0 || lcfg.ReleaseMs != 120.0 {
		t.Fatalf("Limiter SetParam mismatch: %+v", lcfg)
	}

	rev := NewReverb(48000, PresetHall)
	rev.SetParam(ParamReverbDecayTime, 3.5)
	rev.SetParam(ParamReverbWet, 0.75)
	rev.SetParam(ParamReverbWetOnly, 1.0)
	rcfg := rev.Config()
	if math.Abs(rcfg.DecayTime-3.5) > 1e-6 || math.Abs(rcfg.Wet-0.75) > 1e-6 || !rcfg.WetOnly {
		t.Fatalf("Reverb SetParam mismatch: %+v", rcfg)
	}

	dist := NewDistortion(48000, DefaultDistortionConfig())
	dist.SetParam(ParamDistDrive, 10.0)
	dist.SetParam(ParamDistWet, 0.65)
	dist.SetParam(ParamDistDownsample, 6.0)
	dist.SetParam(ParamDistBitDepth, 8.0)
	distCfg := dist.Config()
	if math.Abs(distCfg.Drive-10.0) > 1e-6 || math.Abs(distCfg.Wet-0.65) > 1e-6 ||
		distCfg.DownsampleFactor != 6 || distCfg.BitDepth != 8 {
		t.Fatalf("Distortion SetParam mismatch: %+v", distCfg)
	}

	gate := NewNoiseGate(48000, DefaultNoiseGateConfig())
	gate.SetParam(ParamGateThresholdDB, -36.0)
	gate.SetParam(ParamGateHysteresisDB, 6.0)
	gate.SetParam(ParamGateHoldMs, 100.0)
	gate.SetParam(ParamGateReleaseMs, 150.0)
	gateCfg := gate.Config()
	if gateCfg.ThresholdDB != -36.0 || gateCfg.HysteresisDB != 6.0 ||
		gateCfg.HoldMs != 100.0 || gateCfg.ReleaseMs != 150.0 {
		t.Fatalf("NoiseGate SetParam mismatch: %+v", gateCfg)
	}

	allocs := testing.AllocsPerRun(100, func() {
		sv.SetParam(ParamFilterCutoff, 1200)
		bq.SetParam(ParamFilterCutoff, 1200)
		dl.SetParam(ParamDelayWet, 0.5)
		comp.SetParam(ParamCompThresholdDB, -20)
		lim.SetParam(ParamLimiterCeilingDB, -1)
		rev.SetParam(ParamReverbWet, 0.4)
		dist.SetParam(ParamDistDrive, 5.0)
		gate.SetParam(ParamGateThresholdDB, -40.0)
	})
	if allocs != 0 {
		t.Fatalf("SetParam allocs = %v, want 0", allocs)
	}
}

func TestDistortionCurvesDownsampleAndBitcrush(t *testing.T) {
	const sr = 48000

	// 1. All three curves stay bounded in [-1, +1] under heavy drive and preserve silence.
	for _, curve := range []DistortionCurve{DistSoftClip, DistHardClip, DistAsymmetric} {
		d := NewDistortion(sr, DistortionConfig{
			Drive:            12.0,
			Curve:            curve,
			DownsampleFactor: 1,
			BitDepth:         0,
			Wet:              1.0,
		})
		l := make([]float32, 480)
		r := make([]float32, 480)
		fillSine(l, sr, 440, 0.8, 0)
		fillSine(r, sr, 440, 0.8, 0)
		d.Process(l, r)
		assertFiniteAndNoDenormals(t, curve.String()+"-L", l)
		for i, s := range l {
			if s > 1.0001 || s < -1.0001 {
				t.Fatalf("%s exceeded [-1, +1] at [%d]: %v", curve, i, s)
			}
		}
		// Zero input produces zero output (no DC offset).
		zeroL := make([]float32, 64)
		zeroR := make([]float32, 64)
		d.Reset()
		d.Process(zeroL, zeroR)
		if rms64(zeroL) != 0 {
			t.Fatalf("%s produced non-zero output on silence: rms=%v", curve, rms64(zeroL))
		}
	}

	// 2. Asymmetric curve differs between positive and negative half-cycles.
	asym := NewDistortion(sr, DistortionConfig{Drive: 4.0, Curve: DistAsymmetric, Wet: 1.0})
	al := []float32{0.5, -0.5}
	ar := []float32{0.5, -0.5}
	asym.Process(al, ar)
	if math.Abs(float64(al[0])+float64(al[1])) < 0.05 {
		t.Fatalf("DistAsymmetric was unexpectedly symmetric: +0.5->%v, -0.5->%v", al[0], al[1])
	}

	// 3. DownsampleFactor holds each sample for N frames.
	ds := NewDistortion(sr, DistortionConfig{Drive: 1.0, Curve: DistHardClip, DownsampleFactor: 4, Wet: 1.0})
	dl := make([]float32, 16)
	dr := make([]float32, 16)
	for i := range dl {
		dl[i] = float32(i) * 0.05
		dr[i] = dl[i]
	}
	ds.Process(dl, dr)
	for group := 0; group < 16; group += 4 {
		for k := 1; k < 4; k++ {
			if dl[group+k] != dl[group] {
				t.Fatalf("DownsampleFactor=4 failed to hold at [%d]=%v vs [%d]=%v", group+k, dl[group+k], group, dl[group])
			}
		}
	}

	// 4. BitDepth quantizes output onto discrete steps (4-bit -> 1/8 steps).
	bc := NewDistortion(sr, DistortionConfig{Drive: 1.0, Curve: DistHardClip, BitDepth: 4, Wet: 1.0})
	bl := []float32{0.31, -0.44, 0.72, 0.19}
	br := []float32{0.31, -0.44, 0.72, 0.19}
	bc.Process(bl, br)
	for i, s := range bl {
		scaled := float64(s) * 8.0
		if math.Abs(scaled-math.Round(scaled)) > 1e-5 {
			t.Fatalf("BitDepth=4 sample[%d]=%v not quantized to 1/8 grid", i, s)
		}
	}

	// 5. Wet=0 passes dry signal unchanged.
	dry := NewDistortion(sr, DistortionConfig{Drive: 15.0, Curve: DistHardClip, DownsampleFactor: 8, BitDepth: 4, Wet: 0.0})
	inL := []float32{0.25, -0.35, 0.5, -0.1}
	inR := []float32{0.25, -0.35, 0.5, -0.1}
	want := append([]float32(nil), inL...)
	dry.Process(inL, inR)
	for i := range want {
		if math.Abs(float64(inL[i]-want[i])) > 1e-6 {
			t.Fatalf("Wet=0 altered sample[%d]: got %v want %v", i, inL[i], want[i])
		}
	}
}

func TestNoiseGateHysteresisHoldFloorAndVAD(t *testing.T) {
	const sr = 48000
	const block = 480 // 10 ms

	// Threshold -30 dB, Hysteresis 6 dB (close at -36 dB), Hold 50 ms, Release 40 ms, Floor -Inf.
	g := NewNoiseGate(sr, NoiseGateConfig{
		ThresholdDB:  -30.0,
		HysteresisDB: 6.0,
		AttackMs:     1.0,
		HoldMs:       50.0,
		ReleaseMs:    40.0,
		FloorDB:      math.Inf(-1),
	})

	l := make([]float32, block)
	r := make([]float32, block)

	// 1. Quiet signal (-45 dBFS, well below -30 dB) stays gated and muted (-Inf floor).
	quietAmp := dbToLinear(-45.0) * math.Sqrt2
	for b := range 5 {
		fillSine(l, sr, 440, quietAmp, b*block)
		fillSine(r, sr, 440, quietAmp, b*block)
		g.Process(l, r)
	}
	if g.IsOpen() {
		t.Fatal("gate opened on -45 dBFS signal below -30 dB threshold")
	}
	if rms64(l) > 1e-6 {
		t.Fatalf("closed gate with -Inf floor leaked RMS=%v", rms64(l))
	}

	// 2. Loud speech signal (-12 dBFS) opens gate and reports atomic RMS + IsOpen.
	loudAmp := dbToLinear(-12.0) * math.Sqrt2
	for b := range 5 {
		fillSine(l, sr, 440, loudAmp, b*block)
		fillSine(r, sr, 440, loudAmp, b*block)
		g.Process(l, r)
	}
	if !g.IsOpen() {
		t.Fatal("gate did not open on -12 dBFS signal")
	}
	if rms := g.RMS(); rms < 0.15 {
		t.Fatalf("gate RMS on -12 dBFS = %v, want >= 0.15", rms)
	}
	if outRMS := rms64(l); outRMS < 0.2 {
		t.Fatalf("open gate output RMS = %v, want >= 0.2", outRMS)
	}

	// 3. Hysteresis band (-33 dBFS: below -30 dB open, above -36 dB close) keeps gate open.
	midAmp := dbToLinear(-33.0) * math.Sqrt2
	for b := range 10 {
		fillSine(l, sr, 440, midAmp, b*block)
		fillSine(r, sr, 440, midAmp, b*block)
		g.Process(l, r)
	}
	if !g.IsOpen() {
		t.Fatal("gate chattered closed inside hysteresis band (-33 dBFS between -30 and -36 dB)")
	}

	// 4. Drop to silence: stays open during 50 ms hold (first 30 ms), then closes after hold + release.
	for range 3 {
		clear(l)
		clear(r)
		g.Process(l, r)
	}
	if !g.IsOpen() {
		t.Fatal("gate closed prematurely during 50 ms hold window")
	}
	for range 30 {
		clear(l)
		clear(r)
		g.Process(l, r)
	}
	if g.IsOpen() {
		t.Fatal("gate stayed open after hold + release expired on silence")
	}
	if rms := g.RMS(); rms > 1e-4 {
		t.Fatalf("gate RMS after 330 ms silence = %v, want ~0", rms)
	}
}
