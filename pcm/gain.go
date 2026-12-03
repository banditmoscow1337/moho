package pcm

import (
	"encoding/binary"
	"math"
	"time"
)

// ValidGain reports whether gain is a finite, non-negative linear amplitude
// multiplier.
func ValidGain(gain float64) bool {
	return gain >= 0 && !math.IsNaN(gain) && !math.IsInf(gain, 0)
}

// DBToGain converts decibels (dB) to a linear amplitude multiplier (10^(db/20)).
// NaN and -Inf return 0; +Inf returns +Inf.
func DBToGain(db float64) float64 {
	if math.IsNaN(db) || math.IsInf(db, -1) {
		return 0
	}
	if math.IsInf(db, 1) {
		return math.Inf(1)
	}
	return math.Pow(10, db/20)
}

// GainToDB converts a linear amplitude multiplier to decibels (20*log10(gain)).
// Values <= 0 or NaN return -Inf.
func GainToDB(gain float64) float64 {
	if math.IsNaN(gain) || gain <= 0 {
		return math.Inf(-1)
	}
	if math.IsInf(gain, 1) {
		return math.Inf(1)
	}
	return 20 * math.Log10(gain)
}

// GainRamp interpolates a linear gain smoothly across PCM frames to prevent
// audible clicks and zipper noise when volume changes.
//
// GainRamp is a value type that performs no heap allocations. It is not safe
// for concurrent use without external synchronization.
type GainRamp struct {
	current   float64
	target    float64
	step      float64
	remaining int
}

// NewGainRamp creates a steady GainRamp initialized to initial.
func NewGainRamp(initial float64) GainRamp {
	if !ValidGain(initial) {
		initial = 0
	}
	return GainRamp{current: initial, target: initial}
}

// Current returns the current gain value.
func (r *GainRamp) Current() float64 { return r.current }

// Target returns the target gain value.
func (r *GainRamp) Target() float64 { return r.target }

// Active reports whether a ramp transition is currently in progress.
func (r *GainRamp) Active() bool { return r.remaining > 0 }

// SetImmediate snaps the gain directly to gain with no ramping.
func (r *GainRamp) SetImmediate(gain float64) {
	if !ValidGain(gain) {
		return
	}
	r.current = gain
	r.target = gain
	r.step = 0
	r.remaining = 0
}

// SetTarget schedules a linear ramp from the current gain to target over frames
// audio frames. If frames <= 0 or target equals the current gain, the gain
// snaps immediately.
func (r *GainRamp) SetTarget(target float64, frames int) {
	if !ValidGain(target) {
		return
	}
	if frames <= 0 || target == r.current {
		r.SetImmediate(target)
		return
	}
	r.target = target
	r.step = (target - r.current) / float64(frames)
	r.remaining = frames
}

// SetTargetDuration schedules a linear ramp to target over duration at sampleRate Hz.
// If duration <= 0 or sampleRate <= 0, the gain snaps immediately.
func (r *GainRamp) SetTargetDuration(target float64, duration time.Duration, sampleRate int) {
	if duration <= 0 || sampleRate <= 0 {
		r.SetImmediate(target)
		return
	}
	frames := int(math.Round(duration.Seconds() * float64(sampleRate)))
	r.SetTarget(target, frames)
}

// Next advances the ramp by one frame and returns the gain for that frame.
func (r *GainRamp) Next() float32 {
	if r.remaining <= 0 {
		return float32(r.target)
	}
	r.current += r.step
	r.remaining--
	if r.remaining == 0 {
		r.current = r.target
		r.step = 0
	}
	return float32(r.current)
}

// At returns the gain at the 0-based frame offset from the current state without
// modifying the ramp. Calling At(0), At(1), ..., At(n-1) followed by Advance(n)
// yields the same values as calling Next() n times.
func (r *GainRamp) At(frame int) float32 {
	if r.remaining <= 0 {
		return float32(r.target)
	}
	if frame < 0 {
		return float32(r.current)
	}
	steps := frame + 1
	if steps >= r.remaining {
		return float32(r.target)
	}
	return float32(r.current + r.step*float64(steps))
}

// Advance moves the ramp forward by frames without processing samples.
func (r *GainRamp) Advance(frames int) {
	if frames <= 0 || r.remaining <= 0 {
		return
	}
	if frames >= r.remaining {
		r.current = r.target
		r.step = 0
		r.remaining = 0
		return
	}
	r.current += r.step * float64(frames)
	r.remaining -= frames
}

// Apply scales interleaved float32 samples in dst in place, advancing the ramp
// by one step per frame of channels samples.
func (r *GainRamp) Apply(dst []float32, channels int) {
	if len(dst) == 0 {
		return
	}
	if r.remaining <= 0 {
		ApplyGain(dst, float32(r.target))
		return
	}
	if channels < 1 {
		channels = 1
	}
	frames := len(dst) / channels
	for f := range frames {
		g := r.Next()
		base := f * channels
		for ch := range channels {
			dst[base+ch] *= g
		}
	}
	if rem := frames * channels; rem < len(dst) {
		ApplyGain(dst[rem:], float32(r.current))
	}
}

// MixAdd accumulates interleaved float32 samples from src into dst using the
// ramp's per-frame gain and returns the number of samples processed.
func (r *GainRamp) MixAdd(dst, src []float32, channels int) int {
	n := min(len(dst), len(src))
	if n == 0 {
		return 0
	}
	if r.remaining <= 0 {
		return MixAdd(dst[:n], src[:n], float32(r.target))
	}
	if channels < 1 {
		channels = 1
	}
	frames := n / channels
	for f := range frames {
		g := r.Next()
		base := f * channels
		for ch := range channels {
			dst[base+ch] += src[base+ch] * g
		}
	}
	if rem := frames * channels; rem < n {
		MixAdd(dst[rem:n], src[rem:n], float32(r.current))
	}
	return n
}

// ApplyBytesLE scales interleaved little-endian float32 PCM bytes in buf in
// place, advancing the ramp by one step per frame of channels samples.
func (r *GainRamp) ApplyBytesLE(buf []byte, channels int) {
	if len(buf) < 4 {
		return
	}
	if r.remaining <= 0 {
		ApplyGainBytesLE(buf, float32(r.target))
		return
	}
	if channels < 1 {
		channels = 1
	}
	frameBytes := channels * 4
	frames := len(buf) / frameBytes
	for f := range frames {
		g := r.Next()
		base := f * frameBytes
		for ch := range channels {
			off := base + ch*4
			s := math.Float32frombits(binary.LittleEndian.Uint32(buf[off:])) * g
			binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(s))
		}
	}
	if rem := frames * frameBytes; rem < len(buf) {
		ApplyGainBytesLE(buf[rem:], float32(r.current))
	}
}
