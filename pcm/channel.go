package pcm

import "math"

// ValidPan reports whether pan is a finite value in [-1, 1], where -1 is full
// left, 0 is center, and +1 is full right.
func ValidPan(pan float64) bool {
	return !math.IsNaN(pan) && pan >= -1 && pan <= 1
}

// PanGains computes constant-power stereo gains (left^2 + right^2 == 1) for
// pan in [-1, 1], where -1 is full left (1, 0), 0 is center (~0.707, ~0.707),
// and +1 is full right (0, 1). Out-of-range values are clamped; NaN is treated as 0.
func PanGains(pan float64) (left, right float32) {
	if math.IsNaN(pan) {
		pan = 0
	} else if pan <= -1 {
		return 1, 0
	} else if pan >= 1 {
		return 0, 1
	}
	angle := (pan + 1) * (math.Pi / 4)
	return float32(math.Cos(angle)), float32(math.Sin(angle))
}

// BalanceGains computes unity-center stereo balance gains for pan in [-1, 1]:
// 0 returns (1, 1), -1 returns (1, 0), +1 returns (0, 1), and intermediate
// values smoothly attenuate the opposite channel using a cosine curve.
// Out-of-range values are clamped; NaN is treated as 0.
func BalanceGains(pan float64) (left, right float32) {
	if math.IsNaN(pan) || pan == 0 {
		return 1, 1
	}
	if pan <= -1 {
		return 1, 0
	}
	if pan >= 1 {
		return 0, 1
	}
	if pan < 0 {
		return 1, float32(math.Cos(-pan * (math.Pi / 2)))
	}
	return float32(math.Cos(pan * (math.Pi / 2))), 1
}

// ApplyStereoGain scales interleaved stereo samples in dst (L, R, L, R, ...)
// by left and right in place. Any trailing odd sample is left unchanged.
func ApplyStereoGain(dst []float32, left, right float32) {
	frames := len(dst) / 2
	if frames == 0 || (left == 1 && right == 1) {
		return
	}
	if left == 0 && right == 0 {
		clear(dst[:frames*2])
		return
	}
	for f := range frames {
		i := f * 2
		dst[i] *= left
		dst[i+1] *= right
	}
}

// MixAddStereo accumulates interleaved stereo samples from src into dst with
// independent left and right gains and returns the number of samples processed.
func MixAddStereo(dst, src []float32, left, right float32) int {
	frames := min(len(dst), len(src)) / 2
	n := frames * 2
	if n == 0 || (left == 0 && right == 0) {
		return n
	}
	for f := range frames {
		i := f * 2
		dst[i] += src[i] * left
		dst[i+1] += src[i+1] * right
	}
	return n
}

// MixAddMonoToStereo mixes a mono slice into an interleaved stereo dst buffer
// using independent left and right gains, returning the number of stereo
// samples written (frames * 2).
func MixAddMonoToStereo(dst, mono []float32, left, right float32) int {
	frames := min(len(dst)/2, len(mono))
	n := frames * 2
	if n == 0 || (left == 0 && right == 0) {
		return n
	}
	for f := range frames {
		s := mono[f]
		i := f * 2
		dst[i] += s * left
		dst[i+1] += s * right
	}
	return n
}

// ApplyChannelGain scales each channel of interleaved samples in dst by the
// corresponding multiplier in gains. Does nothing if channels < 1 or
// len(gains) < channels.
func ApplyChannelGain(dst []float32, channels int, gains []float32) {
	if channels < 1 || len(gains) < channels {
		return
	}
	if channels == 1 {
		ApplyGain(dst, gains[0])
		return
	}
	if channels == 2 {
		ApplyStereoGain(dst, gains[0], gains[1])
		return
	}
	frames := len(dst) / channels
	for f := range frames {
		base := f * channels
		for ch := range channels {
			dst[base+ch] *= gains[ch]
		}
	}
}

// MixAddChannelGain accumulates interleaved src into dst using per-channel
// multipliers from gains and returns the number of samples processed.
func MixAddChannelGain(dst, src []float32, channels int, gains []float32) int {
	if channels < 1 || len(gains) < channels {
		return 0
	}
	if channels == 1 {
		return MixAdd(dst, src, gains[0])
	}
	if channels == 2 {
		return MixAddStereo(dst, src, gains[0], gains[1])
	}
	frames := min(len(dst), len(src)) / channels
	for f := range frames {
		base := f * channels
		for ch := range channels {
			dst[base+ch] += src[base+ch] * gains[ch]
		}
	}
	return frames * channels
}

// Deinterleave splits interleaved samples in src into per-channel slices in dst
// and returns the number of frames copied. The channel count is len(dst).
func Deinterleave(dst [][]float32, src []float32) int {
	channels := len(dst)
	if channels == 0 {
		return 0
	}
	frames := len(src) / channels
	for _, chBuf := range dst {
		if len(chBuf) < frames {
			frames = len(chBuf)
		}
	}
	if frames == 0 {
		return 0
	}
	for f := range frames {
		base := f * channels
		for ch := range channels {
			dst[ch][f] = src[base+ch]
		}
	}
	return frames
}

// Interleave packs per-channel slices in src into interleaved dst and returns
// the number of frames written. The channel count is len(src).
func Interleave(dst []float32, src [][]float32) int {
	channels := len(src)
	if channels == 0 {
		return 0
	}
	frames := len(dst) / channels
	for _, chBuf := range src {
		if len(chBuf) < frames {
			frames = len(chBuf)
		}
	}
	if frames == 0 {
		return 0
	}
	for f := range frames {
		base := f * channels
		for ch := range channels {
			dst[base+ch] = src[ch][f]
		}
	}
	return frames
}

// ChannelPeaks computes the peak absolute amplitude for each channel of
// interleaved src into dst[:channels] (ignoring NaN) and returns the number of
// channels written.
func ChannelPeaks(dst, src []float32, channels int) int {
	if channels < 1 || len(dst) < channels {
		return 0
	}
	clear(dst[:channels])
	frames := len(src) / channels
	for f := range frames {
		base := f * channels
		for ch := range channels {
			s := src[base+ch]
			if s != s { // NaN
				continue
			}
			if s < 0 {
				s = -s
			}
			if s > dst[ch] {
				dst[ch] = s
			}
		}
	}
	return channels
}
