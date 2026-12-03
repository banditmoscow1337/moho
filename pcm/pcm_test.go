package pcm

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestDBConversion(t *testing.T) {
	if got := DBToGain(0); !almostEqual(got, 1.0, 1e-12) {
		t.Fatalf("DBToGain(0) = %v, want 1", got)
	}
	if got := DBToGain(-6.020599913279624); !almostEqual(got, 0.5, 1e-9) {
		t.Fatalf("DBToGain(-6.02dB) = %v, want 0.5", got)
	}
	if got := DBToGain(6.020599913279624); !almostEqual(got, 2.0, 1e-9) {
		t.Fatalf("DBToGain(+6.02dB) = %v, want 2.0", got)
	}
	if got := DBToGain(math.Inf(-1)); got != 0 {
		t.Fatalf("DBToGain(-Inf) = %v, want 0", got)
	}
	if got := DBToGain(math.NaN()); got != 0 {
		t.Fatalf("DBToGain(NaN) = %v, want 0", got)
	}
	if got := DBToGain(math.Inf(1)); !math.IsInf(got, 1) {
		t.Fatalf("DBToGain(+Inf) = %v, want +Inf", got)
	}

	if got := GainToDB(1.0); !almostEqual(got, 0, 1e-12) {
		t.Fatalf("GainToDB(1) = %v, want 0", got)
	}
	if got := GainToDB(0.5); !almostEqual(got, -6.020599913279624, 1e-9) {
		t.Fatalf("GainToDB(0.5) = %v, want -6.0206", got)
	}
	for _, invalid := range []float64{0, -1, math.NaN()} {
		if got := GainToDB(invalid); !math.IsInf(got, -1) {
			t.Fatalf("GainToDB(%v) = %v, want -Inf", invalid, got)
		}
	}
	if got := GainToDB(math.Inf(1)); !math.IsInf(got, 1) {
		t.Fatalf("GainToDB(+Inf) = %v, want +Inf", got)
	}
}

func TestValidGain(t *testing.T) {
	for _, g := range []float64{0, 0.5, 1, 2.5} {
		if !ValidGain(g) {
			t.Fatalf("ValidGain(%v) = false, want true", g)
		}
	}
	for _, g := range []float64{-0.01, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if ValidGain(g) {
			t.Fatalf("ValidGain(%v) = true, want false", g)
		}
	}
}

func TestClampAndSoftClip(t *testing.T) {
	if got := ClampSample(float32(math.NaN())); got != 0 {
		t.Fatalf("ClampSample(NaN) = %v, want 0", got)
	}
	if got := ClampSample(float32(math.Inf(1))); got != 1 {
		t.Fatalf("ClampSample(+Inf) = %v, want 1", got)
	}
	if got := ClampSample(float32(math.Inf(-1))); got != -1 {
		t.Fatalf("ClampSample(-Inf) = %v, want -1", got)
	}
	if got := ClampSample(0.42); got != 0.42 {
		t.Fatalf("ClampSample(0.42) = %v, want 0.42", got)
	}

	if got := SoftClipSample(float32(math.NaN())); got != 0 {
		t.Fatalf("SoftClipSample(NaN) = %v, want 0", got)
	}
	if got := SoftClipSample(0.5); got != 0.5 {
		t.Fatalf("SoftClipSample(0.5) = %v, want 0.5", got)
	}
	if got := SoftClipSample(3.0); got <= DefaultSoftClipKnee || got > 1.0 {
		t.Fatalf("SoftClipSample(3.0) = %v, want in (0.95, 1.0]", got)
	}
	if got := SoftClipSample(-3.0); got >= -DefaultSoftClipKnee || got < -1.0 {
		t.Fatalf("SoftClipSample(-3.0) = %v, want in [-1.0, -0.95)", got)
	}
	if got := SoftClipSampleKnee(2.0, 0); got != 1.0 {
		t.Fatalf("SoftClipSampleKnee invalid knee fallback = %v, want 1.0", got)
	}
}

func TestMixAndGainFloat32(t *testing.T) {
	dst := []float32{1, 2, 3, 4}
	ApplyGain(dst, 0.5)
	want := []float32{0.5, 1, 1.5, 2}
	for i := range want {
		if dst[i] != want[i] {
			t.Fatalf("ApplyGain[%d] = %v, want %v", i, dst[i], want[i])
		}
	}
	ApplyGain(dst, 0)
	for i, s := range dst {
		if s != 0 {
			t.Fatalf("ApplyGain(0)[%d] = %v, want 0", i, s)
		}
	}

	a := []float32{0.25, -0.5, 0.75}
	b := []float32{0.5, 0.25}
	if n := Mix(dst, a, b); n != 3 {
		t.Fatalf("Mix returned %d, want 3", n)
	}
	if dst[0] != 0.75 || dst[1] != -0.25 || dst[2] != 0.75 || dst[3] != 0 {
		t.Fatalf("Mix result = %v", dst)
	}

	if n := MixAdd(dst, b, 2.0); n != 2 {
		t.Fatalf("MixAdd returned %d, want 2", n)
	}
	if dst[0] != 1.75 || dst[1] != 0.25 {
		t.Fatalf("MixAdd result = %v", dst)
	}

	if peak := Peak([]float32{0.1, float32(math.NaN()), -0.8, 0.5}); peak != 0.8 {
		t.Fatalf("Peak = %v, want 0.8", peak)
	}
	if rms := RMS([]float32{0.5, -0.5, 0.5, -0.5}); !almostEqual(float64(rms), 0.5, 1e-6) {
		t.Fatalf("RMS = %v, want 0.5", rms)
	}
}

func TestGainRampConsistencyAndStereo(t *testing.T) {
	r1 := NewGainRamp(0)
	r1.SetTarget(1, 4)
	r2 := NewGainRamp(0)
	r2.SetTarget(1, 4)

	want := []float32{0.25, 0.5, 0.75, 1.0}
	for i, w := range want {
		at := r2.At(i)
		nx := r1.Next()
		if !almostEqual(float64(nx), float64(w), 1e-6) || at != nx {
			t.Fatalf("frame %d: Next=%v At=%v want=%v", i, nx, at, w)
		}
	}
	r2.Advance(4)
	if r1.Active() || r2.Active() || r1.Current() != 1 || r2.Current() != 1 {
		t.Fatalf("post-ramp state mismatch: r1=%+v r2=%+v", r1, r2)
	}

	// Stereo interleaved ramp (2 channels, 4 frames = 8 samples).
	buf := []float32{1, -1, 1, -1, 1, -1, 1, -1}
	r := NewGainRamp(0)
	r.SetTargetDuration(1.0, 4*time.Second, 1) // 4 frames at 1 Hz
	r.Apply(buf, 2)
	for f, w := range want {
		if !almostEqual(float64(buf[f*2]), float64(w), 1e-6) ||
			!almostEqual(float64(buf[f*2+1]), float64(-w), 1e-6) {
			t.Fatalf("stereo frame %d = (%v, %v), want (%v, %v)", f, buf[f*2], buf[f*2+1], w, -w)
		}
	}
}

func TestBytesLEHelpers(t *testing.T) {
	srcF := []float32{0.5, -0.5, 2.0, float32(math.NaN())}
	srcB := make([]byte, len(srcF)*4)
	if n := EncodeFloat32LE(srcB, srcF); n != len(srcB) {
		t.Fatalf("EncodeFloat32LE = %d, want %d", n, len(srcB))
	}

	dstB := make([]byte, len(srcB))
	if n := MixAddBytesLE(dstB, srcB, 0.5); n != len(srcB) {
		t.Fatalf("MixAddBytesLE = %d, want %d", n, len(srcB))
	}
	if !ClampBytesLE(dstB) {
		t.Fatal("ClampBytesLE reported silence for non-zero buffer")
	}

	got := make([]float32, len(srcF))
	if n := DecodeFloat32LE(got, dstB); n != len(srcF) {
		t.Fatalf("DecodeFloat32LE = %d, want %d", n, len(srcF))
	}
	if got[0] != 0.25 || got[1] != -0.25 || got[2] != 1.0 || got[3] != 0 {
		t.Fatalf("decoded mixed/clamped bytes = %v", got)
	}

	// Verify GainRamp.ApplyBytesLE on 2 stereo frames.
	stereo := make([]byte, 16)
	for i := range 4 {
		binary.LittleEndian.PutUint32(stereo[i*4:], math.Float32bits(1.0))
	}
	r := NewGainRamp(0)
	r.SetTarget(1, 2)
	r.ApplyBytesLE(stereo, 2)
	out := make([]float32, 4)
	DecodeFloat32LE(out, stereo)
	if out[0] != 0.5 || out[1] != 0.5 || out[2] != 1.0 || out[3] != 1.0 {
		t.Fatalf("ApplyBytesLE = %v, want [0.5 0.5 1 1]", out)
	}
}

func TestHotPathsZeroAllocs(t *testing.T) {
	dst := make([]float32, 960)
	src := make([]float32, 960)
	buf := make([]byte, 960*4)
	ramp := NewGainRamp(0.2)
	ramp.SetTarget(1.0, 960)

	if n := testing.AllocsPerRun(50, func() {
		MixAdd(dst, src, 0.5)
		ApplyGain(dst, 0.8)
		SoftClip(dst)
		EncodeFloat32LE(buf, dst)
		DecodeFloat32LE(dst, buf)
		ramp.SetTarget(1.0, 960)
		ramp.Apply(dst, 1)
	}); n != 0 {
		t.Fatalf("PCM hot path allocated: %g allocs/run", n)
	}
}

func BenchmarkMixAdd960(b *testing.B) {
	dst := make([]float32, 960)
	src := make([]float32, 960)
	for i := range src {
		src[i] = 0.25
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		MixAdd(dst, src, 0.75)
	}
}

func BenchmarkGainRampApply960(b *testing.B) {
	dst := make([]float32, 960)
	for i := range dst {
		dst[i] = 0.5
	}
	r := NewGainRamp(0.5)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r.SetImmediate(0.5)
		r.SetTarget(1.0, 960)
		r.Apply(dst, 1)
	}
}

func BenchmarkSoftClip960(b *testing.B) {
	dst := make([]float32, 960)
	for i := range dst {
		dst[i] = 1.2
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		SoftClip(dst)
	}
}
