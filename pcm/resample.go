package pcm

import "math"

// LoopPoints defines an optional seamless loop region [Start, End) in source
// frames. When Enabled is false or End <= Start, playback is non-looping.
type LoopPoints struct {
	Start   int
	End     int
	Enabled bool
}

// valid reports whether lp defines a valid non-empty loop range within srcLen.
func (lp LoopPoints) valid(srcLen int) bool {
	return lp.Enabled && lp.Start >= 0 && lp.End > lp.Start && lp.End <= srcLen
}

// Hermite4 evaluates 4-point, 3rd-order Catmull-Rom / Hermite cubic
// interpolation between y1 (at t=0) and y2 (at t=1), using y0 and y3 as
// neighboring control samples.
func Hermite4(y0, y1, y2, y3, t float32) float32 {
	c0 := y1
	c1 := 0.5 * (y2 - y0)
	c2 := y0 - 2.5*y1 + 2.0*y2 - 0.5*y3
	c3 := 0.5*(y3-y0) + 1.5*(y1-y2)
	return ((c3*t+c2)*t+c1)*t + c0
}

// hermiteIndices resolves the 4 sample indices (i0, i1, i2, i3) around integer
// frame index i with boundary clamping or seamless loop-point wrapping.
func hermiteIndices(i, srcLen int, loop LoopPoints) (int, int, int, int) {
	last := srcLen - 1
	if i < 0 {
		i = 0
	} else if i > last {
		i = last
	}

	if !loop.valid(srcLen) {
		i0 := i - 1
		if i0 < 0 {
			i0 = 0
		}
		i2 := i + 1
		if i2 > last {
			i2 = last
		}
		i3 := i + 2
		if i3 > last {
			i3 = last
		}
		return i0, i, i2, i3
	}

	loopStart := loop.Start
	loopEnd := loop.End
	loopLen := loopEnd - loopStart

	i0 := i - 1
	if i == loopStart && loopStart == 0 {
		i0 = loopEnd - 1
	} else if i0 < 0 {
		i0 = 0
	}

	i2 := i + 1
	if i2 >= loopEnd {
		i2 = loopStart + (i2-loopStart)%loopLen
	}
	i3 := i + 2
	if i3 >= loopEnd {
		i3 = loopStart + (i3-loopStart)%loopLen
	}
	return i0, i, i2, i3
}

// SampleHermiteMono evaluates a single mono sample at fractional frame position
// pos using 4-point Catmull-Rom / Hermite interpolation.
func SampleHermiteMono(src []float32, pos float64, loop LoopPoints) float32 {
	n := len(src)
	if n == 0 {
		return 0
	}
	if pos < 0 {
		pos = 0
	}
	i := int(pos)
	t := float32(pos - float64(i))
	i0, i1, i2, i3 := hermiteIndices(i, n, loop)
	return Hermite4(src[i0], src[i1], src[i2], src[i3], t)
}

// SampleHermiteStereo evaluates a planar stereo sample pair at fractional frame
// position pos using 4-point Catmull-Rom / Hermite interpolation.
func SampleHermiteStereo(srcL, srcR []float32, pos float64, loop LoopPoints) (float32, float32) {
	n := min(len(srcL), len(srcR))
	if n == 0 {
		return 0, 0
	}
	if pos < 0 {
		pos = 0
	}
	i := int(pos)
	t := float32(pos - float64(i))
	i0, i1, i2, i3 := hermiteIndices(i, n, loop)
	return Hermite4(srcL[i0], srcL[i1], srcL[i2], srcL[i3], t),
		Hermite4(srcR[i0], srcR[i1], srcR[i2], srcR[i3], t)
}

// ResampleMono resamples src into dst using 4-point Catmull-Rom / Hermite
// interpolation with zero heap allocations.
//
// Each output frame advances pos by baseRatio * pitch.Next() (where baseRatio
// is sourceRate / outputRate). If pitch is nil, a unity pitch of 1.0 is used.
// Returns the number of output frames written, the updated fractional position,
// and whether a non-looping source reached its end.
func ResampleMono(dst, src []float32, pos, baseRatio float64, pitch *GainRamp, loop LoopPoints) (written int, nextPos float64, done bool) {
	srcLen := len(src)
	if srcLen == 0 || len(dst) == 0 {
		return 0, pos, srcLen == 0
	}
	if baseRatio <= 0 || math.IsNaN(baseRatio) || math.IsInf(baseRatio, 0) {
		return 0, pos, true
	}
	if pos < 0 {
		pos = 0
	}

	looping := loop.valid(srcLen)
	loopStartF := float64(loop.Start)
	loopEndF := float64(loop.End)
	loopLenF := loopEndF - loopStartF
	srcLenF := float64(srcLen)

	if looping {
		if pos >= loopEndF {
			pos = loopStartF + math.Mod(pos-loopStartF, loopLenF)
		}
	} else if pos >= srcLenF {
		return 0, pos, true
	}

	for f := range dst {
		i := int(pos)
		t := float32(pos - float64(i))
		i0, i1, i2, i3 := hermiteIndices(i, srcLen, loop)
		dst[f] = Hermite4(src[i0], src[i1], src[i2], src[i3], t)

		p := 1.0
		if pitch != nil {
			p = float64(pitch.Next())
			if p < 1e-4 {
				p = 1e-4
			}
		}
		pos += baseRatio * p

		if looping {
			for pos >= loopEndF {
				pos -= loopLenF
			}
		} else if pos >= srcLenF {
			return f + 1, pos, true
		}
	}
	return len(dst), pos, false
}

// ResampleStereo resamples planar stereo buffers (srcL, srcR) into (dstL, dstR)
// using 4-point Catmull-Rom / Hermite interpolation with zero heap allocations.
//
// Each output frame advances pos by baseRatio * pitch.Next() (where baseRatio
// is sourceRate / outputRate). If pitch is nil, a unity pitch of 1.0 is used.
// Returns the number of output frames written, the updated fractional position,
// and whether a non-looping source reached its end.
func ResampleStereo(dstL, dstR, srcL, srcR []float32, pos, baseRatio float64, pitch *GainRamp, loop LoopPoints) (written int, nextPos float64, done bool) {
	dstLen := min(len(dstL), len(dstR))
	srcLen := min(len(srcL), len(srcR))
	if srcLen == 0 || dstLen == 0 {
		return 0, pos, srcLen == 0
	}
	if baseRatio <= 0 || math.IsNaN(baseRatio) || math.IsInf(baseRatio, 0) {
		return 0, pos, true
	}
	if pos < 0 {
		pos = 0
	}

	looping := loop.valid(srcLen)
	loopStartF := float64(loop.Start)
	loopEndF := float64(loop.End)
	loopLenF := loopEndF - loopStartF
	srcLenF := float64(srcLen)

	if looping {
		if pos >= loopEndF {
			pos = loopStartF + math.Mod(pos-loopStartF, loopLenF)
		}
	} else if pos >= srcLenF {
		return 0, pos, true
	}

	for f := range dstLen {
		i := int(pos)
		t := float32(pos - float64(i))
		i0, i1, i2, i3 := hermiteIndices(i, srcLen, loop)
		dstL[f] = Hermite4(srcL[i0], srcL[i1], srcL[i2], srcL[i3], t)
		dstR[f] = Hermite4(srcR[i0], srcR[i1], srcR[i2], srcR[i3], t)

		p := 1.0
		if pitch != nil {
			p = float64(pitch.Next())
			if p < 1e-4 {
				p = 1e-4
			}
		}
		pos += baseRatio * p

		if looping {
			for pos >= loopEndF {
				pos -= loopLenF
			}
		} else if pos >= srcLenF {
			return f + 1, pos, true
		}
	}
	return dstLen, pos, false
}

// ResampleBufferMono offline-resamples a mono float32 buffer from srcRate to
// dstRate using 4-point Hermite interpolation.
func ResampleBufferMono(src []float32, srcRate, dstRate int) []float32 {
	if len(src) == 0 || srcRate <= 0 || dstRate <= 0 {
		return nil
	}
	if srcRate == dstRate {
		out := make([]float32, len(src))
		copy(out, src)
		return out
	}
	ratio := float64(srcRate) / float64(dstRate)
	outLen := int(math.Ceil(float64(len(src)) / ratio))
	if outLen <= 0 {
		return nil
	}
	out := make([]float32, outLen)
	written, _, _ := ResampleMono(out, src, 0, ratio, nil, LoopPoints{})
	return out[:written]
}

// ResampleBufferStereo offline-resamples planar stereo float32 buffers from
// srcRate to dstRate using 4-point Hermite interpolation.
func ResampleBufferStereo(srcL, srcR []float32, srcRate, dstRate int) ([]float32, []float32) {
	n := min(len(srcL), len(srcR))
	if n == 0 || srcRate <= 0 || dstRate <= 0 {
		return nil, nil
	}
	if srcRate == dstRate {
		outL := make([]float32, n)
		outR := make([]float32, n)
		copy(outL, srcL[:n])
		copy(outR, srcR[:n])
		return outL, outR
	}
	ratio := float64(srcRate) / float64(dstRate)
	outLen := int(math.Ceil(float64(n) / ratio))
	if outLen <= 0 {
		return nil, nil
	}
	outL := make([]float32, outLen)
	outR := make([]float32, outLen)
	written, _, _ := ResampleStereo(outL, outR, srcL[:n], srcR[:n], 0, ratio, nil, LoopPoints{})
	return outL[:written], outR[:written]
}
