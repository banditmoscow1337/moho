package pcm

import (
	"math"
	"testing"
)

func TestHermite4EndpointsAndLinearity(t *testing.T) {
	y0, y1, y2, y3 := float32(0.1), float32(0.4), float32(0.7), float32(1.0)
	if got := Hermite4(y0, y1, y2, y3, 0); math.Abs(float64(got-y1)) > 1e-6 {
		t.Fatalf("Hermite4(t=0) = %v, want %v", got, y1)
	}
	if got := Hermite4(y0, y1, y2, y3, 1); math.Abs(float64(got-y2)) > 1e-6 {
		t.Fatalf("Hermite4(t=1) = %v, want %v", got, y2)
	}
	// On a linear ramp, Hermite4 must reproduce the exact line at any t.
	if got := Hermite4(y0, y1, y2, y3, 0.5); math.Abs(float64(got-0.55)) > 1e-6 {
		t.Fatalf("Hermite4(linear, t=0.5) = %v, want 0.55", got)
	}
}

func TestResamplePitchSweepSmoothness(t *testing.T) {
	const sr = 48000
	const freq = 440.0
	src := make([]float32, sr*2)
	for i := range src {
		src[i] = float32(math.Sin(2.0 * math.Pi * freq * float64(i) / float64(sr)))
	}

	// Sweep pitch continuously from 0.5x to 2.0x over 24000 output frames.
	const outFrames = 24000
	dst := make([]float32, outFrames)
	pitch := NewGainRamp(0.5)
	pitch.SetTarget(2.0, outFrames)

	written, _, done := ResampleMono(dst, src, 0, 1.0, &pitch, LoopPoints{})
	if done || written != outFrames {
		t.Fatalf("ResampleMono wrote %d (done=%v), want %d (done=false)", written, done, outFrames)
	}

	// Max adjacent sample delta for 440 Hz * 2.0x = 880 Hz @ 48 kHz is
	// 2*pi*880/48000 ≈ 0.115. Any discontinuity/click would show a much larger jump.
	var maxDiff float64
	for i := 1; i < len(dst); i++ {
		if math.IsNaN(float64(dst[i])) || math.IsInf(float64(dst[i]), 0) {
			t.Fatalf("non-finite sample at %d: %v", i, dst[i])
		}
		d := math.Abs(float64(dst[i] - dst[i-1]))
		if d > maxDiff {
			maxDiff = d
		}
	}
	if maxDiff > 0.15 {
		t.Fatalf("pitch sweep produced click/discontinuity: maxDiff = %.4f, want <= 0.15", maxDiff)
	}
}

func TestResampleStereoSeamlessLoop(t *testing.T) {
	// Periodic sine wave of exact integer cycles inside [0, 480) -> seamless loop.
	const loopLen = 480
	srcL := make([]float32, loopLen)
	srcR := make([]float32, loopLen)
	for i := range loopLen {
		phase := 2.0 * math.Pi * 4.0 * float64(i) / float64(loopLen)
		srcL[i] = float32(math.Sin(phase))
		srcR[i] = float32(math.Cos(phase))
	}

	loop := LoopPoints{Start: 0, End: loopLen, Enabled: true}
	dstL := make([]float32, loopLen*4)
	dstR := make([]float32, loopLen*4)
	pitch := NewGainRamp(1.37) // non-integer fractional pitch across loop wraps

	written, nextPos, done := ResampleStereo(dstL, dstR, srcL, srcR, 0, 1.0, &pitch, loop)
	if done || written != len(dstL) {
		t.Fatalf("ResampleStereo loop wrote %d (done=%v), want %d (done=false)", written, done, len(dstL))
	}
	if nextPos < 0 || nextPos >= float64(loopLen) {
		t.Fatalf("ResampleStereo nextPos = %v, want in [0, %d)", nextPos, loopLen)
	}

	// Verify smooth continuity across every loop wrap boundary.
	maxStep := 2.0 * math.Pi * 4.0 * 1.37 / float64(loopLen)
	for i := 1; i < len(dstL); i++ {
		dL := math.Abs(float64(dstL[i] - dstL[i-1]))
		dR := math.Abs(float64(dstR[i] - dstR[i-1]))
		if dL > maxStep*1.25 || dR > maxStep*1.25 {
			t.Fatalf("loop click at frame %d: dL=%.5f dR=%.5f (limit=%.5f)", i, dL, dR, maxStep*1.25)
		}
	}
}

func TestResampleZeroAllocs(t *testing.T) {
	srcL := make([]float32, 1024)
	srcR := make([]float32, 1024)
	dstL := make([]float32, 480)
	dstR := make([]float32, 480)
	loop := LoopPoints{Start: 0, End: 1024, Enabled: true}
	pitch := NewGainRamp(1.25)

	allocs := testing.AllocsPerRun(100, func() {
		ResampleStereo(dstL, dstR, srcL, srcR, 0, 1.0, &pitch, loop)
	})
	if allocs != 0 {
		t.Fatalf("ResampleStereo allocs = %v, want 0", allocs)
	}
}

func BenchmarkResampleStereoHermite(b *testing.B) {
	srcL := make([]float32, 4096)
	srcR := make([]float32, 4096)
	dstL := make([]float32, 480)
	dstR := make([]float32, 480)
	loop := LoopPoints{Start: 0, End: 4096, Enabled: true}
	pitch := NewGainRamp(1.15)
	pos := 0.0

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, pos, _ = ResampleStereo(dstL, dstR, srcL, srcR, pos, 44100.0/48000.0, &pitch, loop)
	}
}
