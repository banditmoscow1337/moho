// Package pcm provides zero-allocation float32 PCM mixing, [Format] descriptors,
// linear/dB gain conversion, click-free [GainRamp] smoothing, stereo pan/balance,
// per-channel operations, 4-point Hermite resampling, and hard/soft clipping.
//
// All buffer operations work on interleaved float32 samples or little-endian
// IEEE 754 float32 byte slices matching [github.com/banditmoscow1337/moho]'s
// native callback format.
package pcm

import (
	"encoding/binary"
	"math"
)

// DefaultSoftClipKnee is the amplitude threshold above which [SoftClipSample]
// and [SoftClip] begin smooth tanh compression toward ±1.0.
const DefaultSoftClipKnee float32 = 0.95

// ClampSample replaces NaN with 0 and clamps s (including ±Inf) into [-1, 1].
func ClampSample(s float32) float32 {
	if s != s { // NaN
		return 0
	}
	if s > 1 {
		return 1
	}
	if s < -1 {
		return -1
	}
	return s
}

// SoftClipSample replaces NaN with 0 and applies a transparent tanh soft-clip
// knee above [DefaultSoftClipKnee] so multi-source sums compress smoothly into
// [-1, 1] instead of hard-clipping.
func SoftClipSample(s float32) float32 {
	return SoftClipSampleKnee(s, DefaultSoftClipKnee)
}

// SoftClipSampleKnee replaces NaN with 0 and applies a tanh soft-clip knee
// above knee. If knee is outside (0, 1) or NaN, it falls back to [ClampSample].
func SoftClipSampleKnee(s, knee float32) float32 {
	if s != s { // NaN
		return 0
	}
	if knee != knee || knee <= 0 || knee >= 1 {
		return ClampSample(s)
	}
	headroom := float64(1 - knee)
	k := float64(knee)
	if s > knee {
		return float32(k + headroom*math.Tanh(float64(s-knee)/headroom))
	}
	if s < -knee {
		return float32(-k - headroom*math.Tanh(float64(-s-knee)/headroom))
	}
	return s
}

// ApplyGain multiplies every sample in dst by gain in place.
func ApplyGain(dst []float32, gain float32) {
	if len(dst) == 0 || gain == 1 {
		return
	}
	if gain == 0 {
		clear(dst)
		return
	}
	for i := range dst {
		dst[i] *= gain
	}
}

// ApplyGainRamp applies a linear per-frame gain ramp from startGain to endGain
// across interleaved samples in dst. If channels < 1, it is treated as 1.
func ApplyGainRamp(dst []float32, startGain, endGain float32, channels int) {
	if len(dst) == 0 {
		return
	}
	if startGain == endGain {
		ApplyGain(dst, endGain)
		return
	}
	if channels < 1 {
		channels = 1
	}
	frames := len(dst) / channels
	if frames <= 1 {
		ApplyGain(dst, endGain)
		return
	}
	step := float64(endGain-startGain) / float64(frames)
	cur := float64(startGain)
	for f := range frames {
		cur += step
		g := float32(cur)
		if f == frames-1 {
			g = endGain
		}
		base := f * channels
		for ch := range channels {
			dst[base+ch] *= g
		}
	}
	// Scale any trailing partial frame with endGain.
	for i := frames * channels; i < len(dst); i++ {
		dst[i] *= endGain
	}
}

// MixAdd accumulates src scaled by gain into dst (dst[i] += src[i] * gain)
// for min(len(dst), len(src)) samples and returns the number of samples mixed.
func MixAdd(dst, src []float32, gain float32) int {
	n := min(len(dst), len(src))
	if n == 0 || gain == 0 {
		return n
	}
	if gain == 1 {
		for i := range n {
			dst[i] += src[i]
		}
		return n
	}
	for i := range n {
		dst[i] += src[i] * gain
	}
	return n
}

// MixAddRamp accumulates interleaved src into dst with a linear per-frame gain
// ramp from startGain to endGain. It returns the number of samples processed.
func MixAddRamp(dst, src []float32, startGain, endGain float32, channels int) int {
	n := min(len(dst), len(src))
	if n == 0 {
		return 0
	}
	if startGain == endGain {
		return MixAdd(dst[:n], src[:n], endGain)
	}
	if channels < 1 {
		channels = 1
	}
	frames := n / channels
	if frames <= 1 {
		return MixAdd(dst[:n], src[:n], endGain)
	}
	step := float64(endGain-startGain) / float64(frames)
	cur := float64(startGain)
	for f := range frames {
		cur += step
		g := float32(cur)
		if f == frames-1 {
			g = endGain
		}
		base := f * channels
		for ch := range channels {
			dst[base+ch] += src[base+ch] * g
		}
	}
	for i := frames * channels; i < n; i++ {
		dst[i] += src[i] * endGain
	}
	return n
}

// Mix clears dst and sums all sources into it. It returns the maximum number
// of samples mixed from any source (capped at len(dst)).
func Mix(dst []float32, sources ...[]float32) int {
	clear(dst)
	maxMixed := 0
	for _, src := range sources {
		if n := MixAdd(dst, src, 1); n > maxMixed {
			maxMixed = n
		}
	}
	return maxMixed
}

// Clamp sanitizes and hard-clamps all samples in buf to [-1, 1] in place.
func Clamp(buf []float32) {
	for i, s := range buf {
		buf[i] = ClampSample(s)
	}
}

// SoftClip sanitizes and soft-clips all samples in buf into [-1, 1] in place.
func SoftClip(buf []float32) {
	for i, s := range buf {
		buf[i] = SoftClipSample(s)
	}
}

// Peak returns the maximum absolute amplitude in buf, ignoring NaN samples.
func Peak(buf []float32) float32 {
	var peak float32
	for _, s := range buf {
		if s != s { // NaN
			continue
		}
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
	}
	return peak
}

// RMS returns the root-mean-square amplitude of buf, ignoring NaN samples.
// Returns 0 for an empty buffer or a buffer containing only NaN values.
func RMS(buf []float32) float32 {
	var sum float64
	var count int
	for _, s := range buf {
		if s != s { // NaN
			continue
		}
		v := float64(s)
		sum += v * v
		count++
	}
	if count == 0 {
		return 0
	}
	return float32(math.Sqrt(sum / float64(count)))
}

// DecodeFloat32LE decodes little-endian IEEE 754 float32 PCM bytes from src
// into dst and returns the number of samples decoded.
func DecodeFloat32LE(dst []float32, src []byte) int {
	n := min(len(dst), len(src)/4)
	for i := range n {
		dst[i] = math.Float32frombits(binary.LittleEndian.Uint32(src[i*4:]))
	}
	return n
}

// EncodeFloat32LE encodes float32 PCM samples from src into little-endian
// IEEE 754 bytes in dst and returns the number of bytes written.
func EncodeFloat32LE(dst []byte, src []float32) int {
	n := min(len(dst)/4, len(src))
	for i := range n {
		binary.LittleEndian.PutUint32(dst[i*4:], math.Float32bits(src[i]))
	}
	return n * 4
}

// ApplyGainBytesLE scales little-endian float32 PCM samples in buf by gain in place.
func ApplyGainBytesLE(buf []byte, gain float32) {
	n := len(buf) / 4
	if n == 0 || gain == 1 {
		return
	}
	if gain == 0 {
		clear(buf[:n*4])
		return
	}
	for i := range n {
		off := i * 4
		s := math.Float32frombits(binary.LittleEndian.Uint32(buf[off:])) * gain
		binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(s))
	}
}

// MixAddBytesLE accumulates little-endian float32 PCM bytes from src scaled by
// gain into dst and returns the number of bytes processed.
func MixAddBytesLE(dst, src []byte, gain float32) int {
	n := min(len(dst), len(src)) / 4
	if n == 0 || gain == 0 {
		return n * 4
	}
	for i := range n {
		off := i * 4
		d := math.Float32frombits(binary.LittleEndian.Uint32(dst[off:]))
		s := math.Float32frombits(binary.LittleEndian.Uint32(src[off:]))
		binary.LittleEndian.PutUint32(dst[off:], math.Float32bits(d+s*gain))
	}
	return n * 4
}

// ClampBytesLE clamps all little-endian float32 PCM samples in buf to [-1, 1]
// in place and reports whether any resulting sample is non-zero.
func ClampBytesLE(buf []byte) bool {
	n := len(buf) / 4
	nonzero := false
	for i := range n {
		off := i * 4
		s := ClampSample(math.Float32frombits(binary.LittleEndian.Uint32(buf[off:])))
		if s != 0 {
			nonzero = true
		}
		binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(s))
	}
	return nonzero
}

// SoftClipBytesLE soft-clips all little-endian float32 PCM samples in buf into
// [-1, 1] in place and reports whether any resulting sample is non-zero.
func SoftClipBytesLE(buf []byte) bool {
	n := len(buf) / 4
	nonzero := false
	for i := range n {
		off := i * 4
		s := SoftClipSample(math.Float32frombits(binary.LittleEndian.Uint32(buf[off:])))
		if s != 0 {
			nonzero = true
		}
		binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(s))
	}
	return nonzero
}
