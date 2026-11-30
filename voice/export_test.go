package voice

import (
	"encoding/binary"
	"math"
)

// BenchFrameRunner drives the internal audio pipeline directly for benchmarks
// in external test packages without exposing unexported pipeline types.
type BenchFrameRunner struct {
	engine *Engine
	worker *pcmWorker
	out    []byte
}

func NewBenchFrameRunner(e *Engine) *BenchFrameRunner {
	w := newPCMWorker()
	for i := range FrameSizeSamples {
		binary.LittleEndian.PutUint32(w.input[i*4:], math.Float32bits(float32(0.05*math.Sin(float64(i)*0.0576))))
	}
	return &BenchFrameRunner{engine: e, worker: w, out: make([]byte, frameBytes)}
}

func (r *BenchFrameRunner) InputPCM() []float32 {
	pcm := make([]float32, FrameSizeSamples)
	for i := range pcm {
		pcm[i] = math.Float32frombits(binary.LittleEndian.Uint32(r.worker.input[i*4:]))
	}
	return pcm
}

func (r *BenchFrameRunner) Step(send func([]byte)) {
	r.engine.pipeline.processFrame(r.worker, send)
	r.engine.pipeline.playback.ReadBytes(r.out)
}
