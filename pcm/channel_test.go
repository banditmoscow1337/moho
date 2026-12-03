package pcm

import (
	"math"
	"testing"
)

func TestPanAndBalanceGains(t *testing.T) {
	if !ValidPan(-1) || !ValidPan(0) || !ValidPan(1) {
		t.Fatal("ValidPan rejected valid pan")
	}
	for _, bad := range []float64{-1.1, 1.1, math.NaN(), math.Inf(1)} {
		if ValidPan(bad) {
			t.Fatalf("ValidPan(%v) = true, want false", bad)
		}
	}

	l, r := PanGains(-1)
	if l != 1 || r != 0 {
		t.Fatalf("PanGains(-1) = (%v, %v), want (1, 0)", l, r)
	}
	l, r = PanGains(1)
	if l != 0 || r != 1 {
		t.Fatalf("PanGains(1) = (%v, %v), want (0, 1)", l, r)
	}
	l, r = PanGains(0)
	power := float64(l*l + r*r)
	if !almostEqual(power, 1.0, 1e-5) || !almostEqual(float64(l), float64(r), 1e-6) {
		t.Fatalf("PanGains(0) = (%v, %v), power=%v, want constant power", l, r, power)
	}

	l, r = BalanceGains(0)
	if l != 1 || r != 1 {
		t.Fatalf("BalanceGains(0) = (%v, %v), want (1, 1)", l, r)
	}
	l, r = BalanceGains(-1)
	if l != 1 || r != 0 {
		t.Fatalf("BalanceGains(-1) = (%v, %v), want (1, 0)", l, r)
	}
	l, r = BalanceGains(1)
	if l != 0 || r != 1 {
		t.Fatalf("BalanceGains(1) = (%v, %v), want (0, 1)", l, r)
	}
	l, r = BalanceGains(-0.5)
	if l != 1 || !almostEqual(float64(r), math.Sqrt2/2, 1e-6) {
		t.Fatalf("BalanceGains(-0.5) = (%v, %v), want (1, 0.7071)", l, r)
	}
}

func TestStereoAndPerChannelOps(t *testing.T) {
	stereo := []float32{1, 1, 0.5, -0.5}
	ApplyStereoGain(stereo, 0.5, 0.25)
	want := []float32{0.5, 0.25, 0.25, -0.125}
	for i := range want {
		if stereo[i] != want[i] {
			t.Fatalf("ApplyStereoGain[%d] = %v, want %v", i, stereo[i], want[i])
		}
	}

	dst := make([]float32, 4)
	if n := MixAddMonoToStereo(dst, []float32{0.5, -0.5}, 1.0, 0.5); n != 4 {
		t.Fatalf("MixAddMonoToStereo = %d, want 4", n)
	}
	if dst[0] != 0.5 || dst[1] != 0.25 || dst[2] != -0.5 || dst[3] != -0.25 {
		t.Fatalf("MixAddMonoToStereo result = %v", dst)
	}

	// 3-channel interleaved buffer (2 frames).
	multi := []float32{1, 2, 4, -1, -2, -4}
	ApplyChannelGain(multi, 3, []float32{0.5, 0.25, 0.125})
	wantMulti := []float32{0.5, 0.5, 0.5, -0.5, -0.5, -0.5}
	for i := range wantMulti {
		if multi[i] != wantMulti[i] {
			t.Fatalf("ApplyChannelGain[%d] = %v, want %v", i, multi[i], wantMulti[i])
		}
	}

	acc := make([]float32, 6)
	if n := MixAddChannelGain(acc, wantMulti, 3, []float32{1, 2, 3}); n != 6 {
		t.Fatalf("MixAddChannelGain = %d, want 6", n)
	}
	if acc[0] != 0.5 || acc[1] != 1.0 || acc[2] != 1.5 {
		t.Fatalf("MixAddChannelGain result = %v", acc)
	}

	// Deinterleave / Interleave round-trip.
	ch0, ch1, ch2 := make([]float32, 2), make([]float32, 2), make([]float32, 2)
	if frames := Deinterleave([][]float32{ch0, ch1, ch2}, acc); frames != 2 {
		t.Fatalf("Deinterleave frames = %d, want 2", frames)
	}
	if ch0[0] != 0.5 || ch1[0] != 1.0 || ch2[0] != 1.5 || ch2[1] != -1.5 {
		t.Fatalf("Deinterleave channels = %v %v %v", ch0, ch1, ch2)
	}
	repacked := make([]float32, 6)
	if frames := Interleave(repacked, [][]float32{ch0, ch1, ch2}); frames != 2 {
		t.Fatalf("Interleave frames = %d, want 2", frames)
	}
	for i := range acc {
		if repacked[i] != acc[i] {
			t.Fatalf("Interleave[%d] = %v, want %v", i, repacked[i], acc[i])
		}
	}

	peaks := make([]float32, 3)
	if ch := ChannelPeaks(peaks, []float32{0.2, float32(math.NaN()), -0.9, -0.4, 0.7, 0.1}, 3); ch != 3 {
		t.Fatalf("ChannelPeaks = %d, want 3", ch)
	}
	if peaks[0] != 0.4 || peaks[1] != 0.7 || peaks[2] != 0.9 {
		t.Fatalf("ChannelPeaks = %v, want [0.4 0.7 0.9]", peaks)
	}
}

func TestChannelHotPathsZeroAllocs(t *testing.T) {
	stereo := make([]float32, 960*2)
	mono := make([]float32, 960)
	chL := make([]float32, 960)
	chR := make([]float32, 960)
	planes := [][]float32{chL, chR}
	peaks := make([]float32, 2)
	gains := []float32{0.8, 0.6}

	if n := testing.AllocsPerRun(50, func() {
		ApplyStereoGain(stereo, 0.8, 0.6)
		MixAddMonoToStereo(stereo, mono, 0.7, 0.7)
		ApplyChannelGain(stereo, 2, gains)
		Deinterleave(planes, stereo)
		Interleave(stereo, planes)
		ChannelPeaks(peaks, stereo, 2)
	}); n != 0 {
		t.Fatalf("channel hot paths allocated: %g allocs/run", n)
	}
}

func BenchmarkMixAddStereo960(b *testing.B) {
	dst := make([]float32, 960*2)
	src := make([]float32, 960*2)
	for i := range src {
		src[i] = 0.25
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		MixAddStereo(dst, src, 0.8, 0.6)
	}
}

func BenchmarkDeinterleaveStereo960(b *testing.B) {
	src := make([]float32, 960*2)
	planes := [][]float32{make([]float32, 960), make([]float32, 960)}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		Deinterleave(planes, src)
	}
}
