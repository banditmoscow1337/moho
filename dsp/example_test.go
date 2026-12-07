package dsp_test

import (
	"fmt"

	"github.com/banditmoscow1337/moho/dsp"
)

func ExampleNewSVF() {
	flt := dsp.NewSVF(48000, dsp.LowPass, 1200, dsp.DefaultQ, 0)
	flt.SetParam(dsp.ParamFilterCutoff, 800)

	left := make([]float32, 64)
	right := make([]float32, 64)
	left[0], right[0] = 1.0, 1.0

	flt.Process(left, right)
	fmt.Println(flt.Mode(), flt.Cutoff(), left[0] > 0 && right[0] > 0)
	// Output:
	// LowPass 800 true
}

func ExampleNewReverb() {
	cfg := dsp.PresetSmallRoom
	cfg.WetOnly = true
	rev := dsp.NewReverb(48000, cfg)

	left := make([]float32, 2048)
	right := make([]float32, 2048)
	left[0], right[0] = 1.0, 1.0

	rev.Process(left, right)

	var tailEnergy float32
	for i := 512; i < len(left); i++ {
		tailEnergy += left[i]*left[i] + right[i]*right[i]
	}
	fmt.Println(tailEnergy > 0)
	// Output:
	// true
}
