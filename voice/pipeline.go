package voice

import (
	"encoding/binary"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/banditmoscow1337/moho"
)

var pipelinePool = sync.Pool{
	New: func() any {
		return &audioPipeline{
			capture:  moho.NewPCMRing(FrameSizeSamples * Channels * 8),
			playback: moho.NewPCMRing(FrameSizeSamples * Channels * 4),
			wake:     make(chan struct{}, 1),
			worker:   newPCMWorker(),
		}
	},
}

const frameBytes = FrameSizeSamples * Channels * 4

// AudioStats is a point-in-time snapshot of [Engine] state, ring queue depths,
// optional callback/worker timing histograms, codec errors, jitter counters,
// and native device reconnect statistics.
type AudioStats struct {
	Generation         uint64
	Running            bool
	Peers              int
	CaptureQueued      int
	PlaybackQueued     int
	TimingEnabled      bool
	CallbackTiming     TimingStats
	WorkerTiming       TimingStats
	EncodeErrors       uint64
	DecodeErrors       uint64
	CaptureDropped     uint64
	PlaybackDropped    uint64
	PlaybackSilence    uint64
	JitterLate         uint64
	JitterDuplicate    uint64
	JitterOverflow     uint64
	NativeReconnects   uint64
	NativeOpenFailures uint64
	LastReconnectError string
}

type audioPipeline struct {
	engine   *Engine
	capture  moho.PCMRing // callback writes, worker reads
	playback moho.PCMRing // worker writes, callback reads
	wake     chan struct{}
	stopping atomic.Bool
	running  bool
	wg       sync.WaitGroup
	worker   *pcmWorker

	captureDropped  atomic.Uint64
	playbackDropped atomic.Uint64
	playbackSilence atomic.Uint64
	encodeErrors    atomic.Uint64
	decodeErrors    atomic.Uint64

	timing         bool
	callbackTiming durationCounter
	workerTiming   durationCounter
}

func newAudioPipeline(e *Engine) *audioPipeline {
	p := pipelinePool.Get().(*audioPipeline)
	p.engine = e
	p.timing = e.timingEnabled
	p.stopping.Store(false)
	p.running = false
	p.capture.Reset()
	p.playback.Reset()
	p.captureDropped.Store(0)
	p.playbackDropped.Store(0)
	p.playbackSilence.Store(0)
	p.encodeErrors.Store(0)
	p.decodeErrors.Store(0)
	p.callbackTiming.reset()
	p.workerTiming.reset()
	return p
}

func releaseAudioPipeline(p *audioPipeline) {
	if p == nil {
		return
	}
	p.engine = nil
	pipelinePool.Put(p)
}

func (p *audioPipeline) callback(output, input []byte, frameCount uint32) {
	if p.timing {
		start := time.Now()
		defer func() {
			p.callbackTiming.observe(time.Since(start), time.Duration(frameCount)*time.Second/SampleRate)
		}()
	}

	wanted := int(frameCount) * Channels * 4
	available := min(wanted, len(input)) &^ 3
	written := p.capture.WriteBytes(input[:available])
	written += p.capture.WriteSilence(wanted - available)
	if written < wanted {
		p.captureDropped.Add(uint64((wanted - written) / 4))
	}

	readable := min(wanted, len(output)) &^ 3
	n := p.playback.ReadBytes(output[:readable])
	clear(output[n:])
	if n < readable {
		p.playbackSilence.Add(uint64((readable - n) / 4))
	}

	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *audioPipeline) start(send func([]byte)) {
	p.capture.Reset()
	p.playback.Reset()
	p.captureDropped.Store(0)
	p.playbackDropped.Store(0)
	p.playbackSilence.Store(0)
	p.encodeErrors.Store(0)
	p.decodeErrors.Store(0)
	p.callbackTiming.reset()
	p.workerTiming.reset()

	select {
	case <-p.wake:
	default:
	}

	p.stopping.Store(false)
	p.running = true
	p.wg.Add(1)
	go p.run(send)
}

func (p *audioPipeline) stop() {
	if !p.running {
		return
	}
	p.stopping.Store(true)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	p.wg.Wait()
	p.running = false
}

func (p *audioPipeline) stats() AudioStats {
	return AudioStats{
		CaptureQueued:   min(max(p.capture.Len(), 0), p.capture.Cap()) / 4,
		PlaybackQueued:  min(max(p.playback.Len(), 0), p.playback.Cap()) / 4,
		TimingEnabled:   p.timing,
		CallbackTiming:  p.callbackTiming.snapshot(),
		WorkerTiming:    p.workerTiming.snapshot(),
		EncodeErrors:    p.encodeErrors.Load(),
		DecodeErrors:    p.decodeErrors.Load(),
		CaptureDropped:  p.captureDropped.Load(),
		PlaybackDropped: p.playbackDropped.Load(),
		PlaybackSilence: p.playbackSilence.Load(),
	}
}

func (p *audioPipeline) run(send func([]byte)) {
	defer p.wg.Done()
	w := p.worker
	for {
		<-p.wake
		if p.stopping.Load() {
			return
		}
		for p.capture.Len() >= frameBytes {
			if p.stopping.Load() {
				return
			}
			p.capture.ReadBytes(w.input)
			p.processFrame(w, send)
		}
	}
}

type pcmWorker struct {
	input, encoded, output []byte
	pcm, decoded, mixed    []float32
}

func newPCMWorker() *pcmWorker {
	return &pcmWorker{
		input:   make([]byte, frameBytes),
		pcm:     make([]float32, FrameSizeSamples*Channels),
		encoded: make([]byte, MaxEncodedSize+2),
		decoded: make([]float32, FrameSizeSamples*Channels),
		mixed:   make([]float32, FrameSizeSamples*Channels),
		output:  make([]byte, frameBytes),
	}
}

func (p *audioPipeline) processFrame(w *pcmWorker, send func([]byte)) {
	if p.timing {
		start := time.Now()
		defer func() {
			p.workerTiming.observe(time.Since(start), FrameSizeMs*time.Millisecond)
		}()
	}

	muted := p.engine.IsMuted()
	for i := range w.pcm {
		if muted {
			w.pcm[i] = 0
		} else {
			w.pcm[i] = math.Float32frombits(binary.LittleEndian.Uint32(w.input[i*4:]))
		}
	}

	n, err := p.engine.enc.EncodeFloat32(w.pcm, w.encoded[2:])
	if err != nil {
		p.encodeErrors.Add(1)
	}
	if err == nil && n > 0 && send != nil {
		binary.BigEndian.PutUint16(w.encoded[:2], p.engine.sendSeq)
		p.engine.sendSeq++
		send(w.encoded[:n+2])
	}

	clear(w.mixed)
	p.engine.mixMu.RLock()
	for _, jb := range p.engine.inputs.Load().(map[string]*JitterBuffer) {
		packetPtr, status := jb.PopWithStatus()
		if status == PopBuffering {
			continue
		}
		var packet []byte
		if packetPtr != nil {
			packet = (*packetPtr)[2:]
		}
		n, err := jb.decode(packet, w.decoded)
		if packetPtr != nil {
			releasePacket(packetPtr)
		}
		if err != nil {
			p.decodeErrors.Add(1)
		}
		if err == nil {
			for i := range min(n*Channels, len(w.mixed)) {
				w.mixed[i] += w.decoded[i]
			}
		}
	}
	p.engine.mixMu.RUnlock()

	for i, sample := range w.mixed {
		sample = sanitizeAndLimit(sample)
		binary.LittleEndian.PutUint32(w.output[i*4:], math.Float32bits(sample))
	}

	if p.playback.Len()+frameBytes <= p.playback.Cap() {
		p.playback.WriteBytes(w.output)
	} else {
		p.playbackDropped.Add(FrameSizeSamples * Channels)
	}
}

// sanitizeAndLimit eliminates NaN/Inf and applies a transparent soft-clip knee
// above 0.95 so multi-speaker sums compress smoothly instead of hard-clipping.
func sanitizeAndLimit(s float32) float32 {
	if s != s { // NaN
		return 0
	}
	const knee = 0.95
	if s > knee {
		return float32(knee + (1-knee)*math.Tanh(float64(s-knee)/(1-knee)))
	}
	if s < -knee {
		return float32(-knee - (1-knee)*math.Tanh(float64(-s-knee)/(1-knee)))
	}
	return s
}
