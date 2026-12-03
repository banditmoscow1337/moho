package pcm_test

import (
	"fmt"
	"time"

	"github.com/banditmoscow1337/moho/pcm"
)

func ExampleMixAdd() {
	mix := make([]float32, 4)
	voiceA := []float32{0.5, 0.5, 0.5, 0.5}
	voiceB := []float32{0.4, 0.4, 0.4, 0.4}

	pcm.MixAdd(mix, voiceA, float32(pcm.DBToGain(-6.020599913279624))) // ~0.5x
	pcm.MixAdd(mix, voiceB, 1.0)
	pcm.SoftClip(mix)

	fmt.Printf("%.2f %.2f\n", mix[0], mix[3])
	// Output:
	// 0.65 0.65
}

func ExampleGainRamp() {
	ramp := pcm.NewGainRamp(0.0)
	ramp.SetTargetDuration(1.0, 4*time.Millisecond, 1000) // 4 frames at 1 kHz

	samples := []float32{1, 1, 1, 1}
	ramp.Apply(samples, 1)

	fmt.Printf("%.2f %.2f %.2f %.2f\n", samples[0], samples[1], samples[2], samples[3])
	// Output:
	// 0.25 0.50 0.75 1.00
}
