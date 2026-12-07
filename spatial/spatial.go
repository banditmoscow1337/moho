// Package spatial provides engine-independent 3D audio spatialization math on
// [3]float32 vectors, computing distance rolloff, directional cones, Doppler
// pitch shift, constant-power pan + ILD, Woodworth-Schlosberg ITD micro-delays,
// head-shadowing, air absorption, and occlusion/obstruction curves.
package spatial

import (
	"math"

	"github.com/banditmoscow1337/moho/pcm"
)

const (
	// DefaultSpeedOfSound is the speed of sound in dry air at 20 °C (m/s).
	DefaultSpeedOfSound float32 = 343.0
	// DefaultHeadRadius is the average human head radius in meters for ITD.
	DefaultHeadRadius float32 = 0.0875
	// DefaultSampleRate is used when sampleRate <= 0.
	DefaultSampleRate = 48000

	maxCutoffHz      = 20000.0
	minOcclusionHz   = 650.0
	maxOcclusionDB   = -14.0
	minAirAbsorbHz   = 1500.0
	maxITDSamplesCap = 48.0
	minDopplerPitch  = 0.5
	maxDopplerPitch  = 2.0
)

// RolloffMode selects the distance attenuation curve for a [Source].
type RolloffMode uint8

const (
	// RolloffInverse applies inverse-distance attenuation: minDist / d.
	RolloffInverse RolloffMode = iota
	// RolloffLinear linearly attenuates from 1 at MinDistance to 0 at MaxDistance.
	RolloffLinear
	// RolloffLogarithmic logarithmically attenuates from 1 at MinDistance to 0 at MaxDistance.
	RolloffLogarithmic
)

// Listener describes the 3D position, orientation, and velocity of the audio
// listener in right-handed world coordinates.
type Listener struct {
	Position     [3]float32
	Forward      [3]float32
	Up           [3]float32
	Velocity     [3]float32
	SpeedOfSound float32 // Defaults to DefaultSpeedOfSound (343 m/s) when <= 0.
}

// DefaultListener returns a stationary listener at the origin looking down -Z
// with +Y up and SpeedOfSound = 343 m/s.
func DefaultListener() Listener {
	return Listener{
		Forward:      [3]float32{0, 0, -1},
		Up:           [3]float32{0, 1, 0},
		SpeedOfSound: DefaultSpeedOfSound,
	}
}

// Source describes a 3D sound emitter.
type Source struct {
	Position       [3]float32
	Direction      [3]float32
	Velocity       [3]float32
	MinDistance    float32
	MaxDistance    float32
	Rolloff        RolloffMode
	ConeInnerAngle float32 // Full inner cone angle in degrees [0..360] (360 = omni).
	ConeOuterAngle float32 // Full outer cone angle in degrees [0..360].
	ConeOuterGain  float32 // Gain multiplier outside ConeOuterAngle [0..1].
	DopplerFactor  float32 // Scales Doppler pitch shift (0 disables, 1 = realistic).
	Spread         float32 // Stereo spread [0 = point source .. 1 = centered/diffuse].
}

// DefaultSource returns an omnidirectional point source with inverse rolloff
// (MinDistance=1, MaxDistance=50) and DopplerFactor=1.
func DefaultSource() Source {
	return Source{
		Direction:      [3]float32{0, 0, -1},
		MinDistance:    1.0,
		MaxDistance:    50.0,
		Rolloff:        RolloffInverse,
		ConeInnerAngle: 360.0,
		ConeOuterAngle: 360.0,
		ConeOuterGain:  1.0,
		DopplerFactor:  1.0,
		Spread:         0.0,
	}
}

// Environment describes acoustic propagation factors typically computed by the
// game via raycasts or zone lookups.
type Environment struct {
	Occlusion     float32 // Direct + reflected blockage [0..1].
	Obstruction   float32 // Direct-path blockage while reflections remain [0..1].
	AirAbsorption float32 // Distance high-frequency absorption strength [0..1].
}

// DefaultEnvironment returns an unobstructed open-air environment.
func DefaultEnvironment() Environment {
	return Environment{
		AirAbsorption: 0.25,
	}
}

// SpatialResult holds the per-voice mixer parameters produced by [Compute].
type SpatialResult struct {
	GainL, GainR    float32 // distance * cone * occlusion * constant-power pan * ILD
	DelaySamplesL   float32 // ITD micro-delay for the left ear (0..~31 samples @ 48 kHz)
	DelaySamplesR   float32 // ITD micro-delay for the right ear
	LowPassCutoffHz float32 // min(airAbsorption, occlusionLPF, headShadowLPF)
	DopplerPitch    float32 // clamped to [0.5 .. 2.0]
	ReverbSendGain  float32 // rises with distance and obstruction
}

// Compute calculates all 3D spatialization parameters for source relative to
// listener and env at sampleRate Hz with zero heap allocations.
func Compute(listener Listener, source Source, env Environment, sampleRate int) SpatialResult {
	if sampleRate <= 0 {
		sampleRate = DefaultSampleRate
	}
	c := float64(listener.SpeedOfSound)
	if c <= 0 || math.IsNaN(c) || math.IsInf(c, 0) {
		c = float64(DefaultSpeedOfSound)
	}

	// Build orthonormal listener basis (right, up, forward).
	fwd := normalize3(listener.Forward, [3]float64{0, 0, -1})
	up := normalize3(listener.Up, [3]float64{0, 1, 0})
	right := cross3(fwd, up)
	if len3(right) < 1e-6 {
		right = [3]float64{1, 0, 0}
	} else {
		right = scale3(right, 1.0/len3(right))
	}

	// Vector from listener to source.
	toSrc := [3]float64{
		float64(source.Position[0] - listener.Position[0]),
		float64(source.Position[1] - listener.Position[1]),
		float64(source.Position[2] - listener.Position[2]),
	}
	dist := len3(toSrc)

	minDist := float64(source.MinDistance)
	if minDist <= 0 || math.IsNaN(minDist) {
		minDist = 1.0
	}
	maxDist := float64(source.MaxDistance)
	if maxDist < minDist || math.IsNaN(maxDist) {
		maxDist = minDist
	}

	// Distance attenuation.
	distGain := computeRolloff(dist, minDist, maxDist, source.Rolloff)

	// Direction, pan, cone, ITD, head-shadow, and Doppler.
	var x, z float64
	coneGain := 1.0
	doppler := 1.0
	if dist >= 1e-6 {
		dir := scale3(toSrc, 1.0/dist)
		x = clamp64(dot3(dir, right), -1.0, 1.0)
		z = clamp64(dot3(dir, fwd), -1.0, 1.0)
		coneGain = computeConeGain(source, dir)
		doppler = computeDoppler(listener.Velocity, source.Velocity, dir, c, float64(source.DopplerFactor))
	}

	spread := clamp64(float64(source.Spread), 0.0, 1.0)
	pan := x * (1.0 - spread)
	panL32, panR32 := pcm.PanGains(pan)
	panL, panR := float64(panL32), float64(panR32)

	// Subtle ILD head-shadow attenuation on the far ear.
	absPan := math.Abs(pan)
	ildFar := 1.0 - 0.15*absPan
	if pan > 0 {
		panL *= ildFar
	} else if pan < 0 {
		panR *= ildFar
	}

	// Woodworth-Schlosberg ITD: d = (headRadius / c) * (sin(theta) + theta).
	// Sound on the right (theta > 0) arrives at the left ear later (DelaySamplesL > 0).
	theta := math.Asin(clamp64(x, -1.0, 1.0))
	itdSec := (float64(DefaultHeadRadius) / c) * (math.Sin(math.Abs(theta)) + math.Abs(theta)) * (1.0 - spread)
	itdSamples := clamp64(itdSec*float64(sampleRate), 0.0, maxITDSamplesCap)
	var delayL, delayR float64
	if theta > 0 {
		delayL = itdSamples
	} else if theta < 0 {
		delayR = itdSamples
	}

	// Head-shadow LPF (mild high-frequency rolloff for lateral / rear sources).
	headShadowLPF := maxCutoffHz
	if absPan > 0 {
		latLPF := maxCutoffHz * (1.0 - 0.30*absPan)
		if latLPF < headShadowLPF {
			headShadowLPF = latLPF
		}
	}
	if z < 0 {
		rearLPF := maxCutoffHz * (1.0 + 0.40*z) // z in [-1..0] -> 12000..20000 Hz
		if rearLPF < headShadowLPF {
			headShadowLPF = rearLPF
		}
	}

	// Air absorption LPF.
	airAbsorb := clamp64(float64(env.AirAbsorption), 0.0, 1.0)
	airLPF := maxCutoffHz
	if airAbsorb > 0 && dist > minDist {
		airLPF = maxCutoffHz * math.Exp(-airAbsorb*0.015*(dist-minDist))
		if airLPF < minAirAbsorbHz {
			airLPF = minAirAbsorbHz
		}
	}

	// Occlusion / Obstruction curves: [0..1] -> 20000 Hz..650 Hz and 0 dB..-14 dB.
	occ := clamp64(float64(env.Occlusion), 0.0, 1.0)
	obs := clamp64(float64(env.Obstruction), 0.0, 1.0)
	directBlock := math.Max(occ, obs)

	occLPF := maxCutoffHz
	occGain := 1.0
	if directBlock > 0 {
		occLPF = maxCutoffHz * math.Pow(minOcclusionHz/maxCutoffHz, directBlock)
		occGain = pcm.DBToGain(maxOcclusionDB * directBlock)
	}

	cutoff := math.Min(airLPF, math.Min(occLPF, headShadowLPF))

	// Reverb send increases with distance and obstruction, moderated by occlusion.
	distRatio := 0.0
	if maxDist > minDist && dist > minDist {
		distRatio = clamp64((dist-minDist)/(maxDist-minDist), 0.0, 1.0)
	}
	reverbSend := clamp64(0.10+0.55*distRatio+0.35*obs, 0.0, 1.0) * (1.0 - 0.5*occ)

	baseGain := distGain * coneGain * occGain

	return SpatialResult{
		GainL:           float32(baseGain * panL),
		GainR:           float32(baseGain * panR),
		DelaySamplesL:   float32(delayL),
		DelaySamplesR:   float32(delayR),
		LowPassCutoffHz: float32(cutoff),
		DopplerPitch:    float32(doppler),
		ReverbSendGain:  float32(reverbSend),
	}
}

func computeRolloff(dist, minDist, maxDist float64, mode RolloffMode) float64 {
	if dist <= minDist {
		return 1.0
	}
	switch mode {
	case RolloffLinear:
		if maxDist <= minDist || dist >= maxDist {
			return 0.0
		}
		return 1.0 - (dist-minDist)/(maxDist-minDist)
	case RolloffLogarithmic:
		if maxDist <= minDist || dist >= maxDist {
			return 0.0
		}
		return clamp64(1.0-math.Log(dist/minDist)/math.Log(maxDist/minDist), 0.0, 1.0)
	default: // RolloffInverse
		d := dist
		if maxDist > minDist && d > maxDist {
			d = maxDist
		}
		return minDist / d
	}
}

func computeConeGain(source Source, dirListenerToSrc [3]float64) float64 {
	inner := clamp64(float64(source.ConeInnerAngle), 0.0, 360.0)
	if inner >= 360.0 {
		return 1.0
	}
	srcDir := [3]float64{
		float64(source.Direction[0]),
		float64(source.Direction[1]),
		float64(source.Direction[2]),
	}
	l := len3(srcDir)
	if l < 1e-6 {
		return 1.0
	}
	srcDir = scale3(srcDir, 1.0/l)

	// Vector from source to listener is -dirListenerToSrc.
	toListener := scale3(dirListenerToSrc, -1.0)
	cosAngle := clamp64(dot3(srcDir, toListener), -1.0, 1.0)
	angleDeg := math.Acos(cosAngle) * (180.0 / math.Pi)

	outer := clamp64(float64(source.ConeOuterAngle), inner, 360.0)
	outerGain := clamp64(float64(source.ConeOuterGain), 0.0, 1.0)

	innerHalf := inner * 0.5
	outerHalf := outer * 0.5
	if angleDeg <= innerHalf {
		return 1.0
	}
	if angleDeg >= outerHalf || outerHalf <= innerHalf {
		return outerGain
	}
	t := (angleDeg - innerHalf) / (outerHalf - innerHalf)
	return 1.0 + t*(outerGain-1.0)
}

func computeDoppler(listenerVel, sourceVel [3]float32, dirListenerToSrc [3]float64, c, factor float64) float64 {
	if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		return 1.0
	}
	vL := dot3([3]float64{float64(listenerVel[0]), float64(listenerVel[1]), float64(listenerVel[2])}, dirListenerToSrc)
	vS := dot3([3]float64{float64(sourceVel[0]), float64(sourceVel[1]), float64(sourceVel[2])}, dirListenerToSrc)
	num := c + factor*vL
	den := c + factor*vS
	if den <= 1e-3 {
		return maxDopplerPitch
	}
	if num <= 0 {
		return minDopplerPitch
	}
	return clamp64(num/den, minDopplerPitch, maxDopplerPitch)
}

func len3(v [3]float64) float64 {
	return math.Sqrt(v[0]*v[0] + v[1]*v[1] + v[2]*v[2])
}

func dot3(a, b [3]float64) float64 {
	return a[0]*b[0] + a[1]*b[1] + a[2]*b[2]
}

func cross3(a, b [3]float64) [3]float64 {
	return [3]float64{
		a[1]*b[2] - a[2]*b[1],
		a[2]*b[0] - a[0]*b[2],
		a[0]*b[1] - a[1]*b[0],
	}
}

func scale3(v [3]float64, s float64) [3]float64 {
	return [3]float64{v[0] * s, v[1] * s, v[2] * s}
}

func normalize3(v [3]float32, fallback [3]float64) [3]float64 {
	d := [3]float64{float64(v[0]), float64(v[1]), float64(v[2])}
	l := len3(d)
	if l < 1e-6 || math.IsNaN(l) || math.IsInf(l, 0) {
		return fallback
	}
	return scale3(d, 1.0/l)
}

func clamp64(x, lo, hi float64) float64 {
	if math.IsNaN(x) {
		return lo
	}
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}
