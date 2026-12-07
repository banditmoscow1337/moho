package voice

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/pcm"
)

const (
	defaultCaptureHighPassHz = 90.0
	defaultCaptureTailFrames = 2
	maxCaptureTailFrames     = 4
	captureRingFrames        = FrameSizeSamples * 8 // 160 ms @ 48 kHz mono
)

// TransmitMode selects when [Capture] emits encoded voice packets.
type TransmitMode int32

const (
	// TransmitVAD transmits whenever the built-in [dsp.NoiseGate] is open.
	TransmitVAD TransmitMode = iota
	// TransmitPTT transmits only while Push-To-Talk is active via [Capture.SetPTT].
	TransmitPTT
)

// CaptureConfig configures a standalone capture-only microphone pipeline.
type CaptureConfig struct {
	// Backend is the audio device backend. If nil, [moho.NewDefaultBackend] is used.
	// Capture takes ownership of Backend and closes it on Close or init failure.
	Backend moho.Backend
	// Codecs creates the voice encoder (for example, opus.NewFactory()). Required.
	Codecs CodecFactory
	// InputID selects the capture device; empty selects the system default.
	InputID moho.DeviceID
	// AppName and StreamName label the OS capture stream (optional).
	AppName    string
	StreamName string
	// InputGain sets initial linear microphone gain (defaults to 1.0 when <= 0).
	InputGain float64
	// Mode selects TransmitVAD (default) or TransmitPTT.
	Mode TransmitMode
	// HighPassHz sets the high-pass rumble/breath filter cutoff in Hz.
	// 0 defaults to 90 Hz; a negative value disables the high-pass filter.
	HighPassHz float64
	// Gate overrides the default speech [dsp.NoiseGateConfig] when non-nil.
	Gate *dsp.NoiseGateConfig
	// Compressor overrides the default speech [dsp.CompressorConfig] when non-nil.
	Compressor *dsp.CompressorConfig
	// TailFrames controls how many silent tail frames are encoded after
	// transmission closes so the receiver can fade/PLC cleanly (0 defaults to 2;
	// negative disables tail frames).
	TailFrames int
	// OnPacket receives each encoded voice packet with its monotonic sequence
	// number. The packet slice is borrowed and valid only during the callback.
	// Required.
	OnPacket func(seq uint16, packet []byte)
	// OnDisconnect is invoked when the underlying capture device disconnects.
	OnDisconnect func(err error)
}

// CaptureMetrics holds lock-free real-time microphone and encoder telemetry.
type CaptureMetrics struct {
	RMS            float32
	Peak           float32
	Talking        bool
	EncodedPackets uint64
	DroppedFrames  uint64
	EncodeErrors   uint64
}

// Capture owns a capture-only microphone [moho.Device], runs a 20 ms speech
// preprocessing chain (InputGain -> HPF -> NoiseGate -> Compressor), encodes
// active frames with a [Encoder], and delivers packets via OnPacket.
type Capture struct {
	mu           sync.Mutex
	backend      moho.Backend
	device       moho.Device
	inputID      moho.DeviceID
	appName      string
	streamName   string
	onDisconnect func(error)
	onPacket     func(seq uint16, packet []byte)
	enc          Encoder
	closed       atomic.Bool

	ring     moho.PCMRing
	wake     chan struct{}
	stopping atomic.Bool
	wg       sync.WaitGroup

	// DSP chain & worker-only scratch buffers (accessed only on runWorker).
	hpf        *dsp.SVF
	gate       *dsp.NoiseGate
	comp       *dsp.Compressor
	rawBuf     []byte
	pcmBuf     []float32
	pcmBufR    []float32
	silenceBuf []float32
	encBuf     []byte
	seq        uint16
	tailFrames int
	tailRem    int

	// Lock-free control parameters.
	mode          atomic.Int32
	ptt           atomic.Bool
	muted         atomic.Bool
	inputGainBits atomic.Uint64

	// Lock-free telemetry counters.
	rmsBits        atomic.Uint32
	peakBits       atomic.Uint32
	talking        atomic.Bool
	encodedPackets atomic.Uint64
	droppedFrames  atomic.Uint64
	encodeErrors   atomic.Uint64
}

// NewCapture creates and starts a capture-only microphone pipeline.
func NewCapture(cfg CaptureConfig) (*Capture, error) {
	if cfg.Codecs == nil {
		return nil, errNilCodecFactory
	}
	if cfg.OnPacket == nil {
		return nil, errors.New("voice: capture OnPacket callback is nil")
	}

	backend := cfg.Backend
	if backend == nil {
		backend = moho.NewDefaultBackend()
	}
	if err := backend.Init(); err != nil {
		_ = backend.Close()
		return nil, err
	}

	enc, err := cfg.Codecs.NewEncoder(SampleRate, Channels)
	if err != nil {
		_ = backend.Close()
		return nil, err
	}

	inputGain := cfg.InputGain
	if !pcm.ValidGain(inputGain) || inputGain == 0 {
		inputGain = 1.0
	}

	var hpf *dsp.SVF
	hpfHz := cfg.HighPassHz
	if hpfHz == 0 {
		hpfHz = defaultCaptureHighPassHz
	}
	if hpfHz > 0 {
		hpf = dsp.NewSVF(SampleRate, dsp.HighPass, hpfHz, dsp.DefaultQ, 0)
	}

	gateCfg := dsp.DefaultNoiseGateConfig()
	if cfg.Gate != nil {
		gateCfg = *cfg.Gate
	}
	compCfg := dsp.CompressorConfig{
		ThresholdDB:  -18.0,
		Ratio:        3.0,
		KneeDB:       6.0,
		AttackMs:     5.0,
		ReleaseMs:    80.0,
		MakeupGainDB: 0.0,
		Detection:    dsp.DetectRMS,
	}
	if cfg.Compressor != nil {
		compCfg = *cfg.Compressor
	}

	tailFrames := cfg.TailFrames
	if tailFrames == 0 {
		tailFrames = defaultCaptureTailFrames
	} else if tailFrames < 0 {
		tailFrames = 0
	} else if tailFrames > maxCaptureTailFrames {
		tailFrames = maxCaptureTailFrames
	}

	appName := cfg.AppName
	if appName == "" {
		appName = "moho"
	}
	streamName := cfg.StreamName
	if streamName == "" {
		streamName = "Voice capture"
	}

	c := &Capture{
		backend:      backend,
		inputID:      cfg.InputID,
		appName:      appName,
		streamName:   streamName,
		onDisconnect: cfg.OnDisconnect,
		onPacket:     cfg.OnPacket,
		enc:          enc,
		ring:         moho.NewFramedPCMRing(captureRingFrames, 4),
		wake:         make(chan struct{}, 1),
		hpf:          hpf,
		gate:         dsp.NewNoiseGate(SampleRate, gateCfg),
		comp:         dsp.NewCompressor(SampleRate, compCfg),
		rawBuf:       make([]byte, frameBytes),
		pcmBuf:       make([]float32, FrameSizeSamples),
		pcmBufR:      make([]float32, FrameSizeSamples),
		silenceBuf:   make([]float32, FrameSizeSamples),
		encBuf:       make([]byte, MaxEncodedSize),
		tailFrames:   tailFrames,
	}
	c.mode.Store(int32(cfg.Mode))
	c.inputGainBits.Store(math.Float64bits(inputGain))

	dev, err := backend.Open(c.deviceConfig(cfg.InputID), c.deviceCallback)
	if err != nil {
		_ = enc.Close()
		_ = backend.Close()
		return nil, err
	}
	if dev == nil {
		_ = enc.Close()
		_ = backend.Close()
		return nil, errors.New("voice: audio backend returned a nil capture device")
	}
	c.device = dev

	c.wg.Add(1)
	go c.runWorker()

	if err := dev.Start(); err != nil {
		c.stopping.Store(true)
		c.signalWake()
		c.wg.Wait()
		_ = dev.Close()
		_ = enc.Close()
		_ = backend.Close()
		return nil, err
	}
	return c, nil
}

func (c *Capture) deviceConfig(inputID moho.DeviceID) moho.DeviceConfig {
	return moho.DeviceConfig{
		InputID:           inputID,
		SampleRate:        SampleRate,
		Channels:          Channels,
		PeriodMillis:      FrameSizeMs,
		CaptureOnly:       true,
		AppName:           c.appName,
		CaptureStreamName: c.streamName,
		OnDisconnect:      c.onDisconnect,
	}
}

func (c *Capture) signalWake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// deviceCallback runs on the audio device thread (lock-free, 0 allocs).
func (c *Capture) deviceCallback(_, input []byte, frameCount uint32) {
	wanted := int(frameCount) * Channels * 4
	available := min(wanted, len(input)) &^ 3
	if available <= 0 {
		return
	}
	written := c.ring.WriteBytes(input[:available])
	if written < available {
		c.droppedFrames.Add(uint64((available - written) / 4))
	}
	c.signalWake()
}

func (c *Capture) runWorker() {
	defer c.wg.Done()
	for {
		<-c.wake
		if c.stopping.Load() {
			return
		}
		for c.ring.Len() >= frameBytes {
			if c.stopping.Load() {
				return
			}
			c.ring.ReadBytes(c.rawBuf)
			c.processFrame()
		}
	}
}

func (c *Capture) processFrame() {
	pcm.DecodeFloat32LE(c.pcmBuf, c.rawBuf)

	gain := float32(math.Float64frombits(c.inputGainBits.Load()))
	var peak float32
	for i, s := range c.pcmBuf {
		if math.IsNaN(float64(s)) || math.IsInf(float64(s), 0) {
			s = 0
		}
		v := s * gain
		c.pcmBuf[i] = v
		a := v
		if a < 0 {
			a = -a
		}
		if a > peak {
			peak = a
		}
	}

	copy(c.pcmBufR, c.pcmBuf)
	if c.hpf != nil {
		c.hpf.Process(c.pcmBuf, c.pcmBufR)
	}
	c.gate.Process(c.pcmBuf, c.pcmBufR)
	c.comp.Process(c.pcmBuf, c.pcmBufR)

	c.rmsBits.Store(math.Float32bits(c.gate.RMS()))
	c.peakBits.Store(math.Float32bits(peak))

	muted := c.muted.Load()
	mode := TransmitMode(c.mode.Load())
	active := !muted && ((mode == TransmitVAD && c.gate.IsOpen()) || (mode == TransmitPTT && c.ptt.Load()))

	if active {
		c.tailRem = c.tailFrames
		c.talking.Store(true)
		c.emitFrame(c.pcmBuf)
		return
	}

	c.talking.Store(false)
	if c.tailRem > 0 {
		c.tailRem--
		c.emitFrame(c.silenceBuf)
	}
}

func (c *Capture) emitFrame(samples []float32) {
	n, err := c.enc.EncodeFloat32(samples, c.encBuf)
	if err != nil {
		c.encodeErrors.Add(1)
		return
	}
	if n <= 0 {
		return
	}
	seq := c.seq
	c.seq++
	c.encodedPackets.Add(1)
	c.onPacket(seq, c.encBuf[:n])
}

// SetMode switches between [TransmitVAD] and [TransmitPTT] at runtime.
func (c *Capture) SetMode(mode TransmitMode) {
	c.mode.Store(int32(mode))
}

// SetPTT activates or releases Push-To-Talk transmission (used in [TransmitPTT] mode).
func (c *Capture) SetPTT(active bool) {
	c.ptt.Store(active)
}

// SetMute mutes or unmutes outgoing voice transmission.
func (c *Capture) SetMute(muted bool) {
	c.muted.Store(muted)
}

// SetInputGain updates the linear microphone input gain.
func (c *Capture) SetInputGain(gain float64) error {
	if !pcm.ValidGain(gain) {
		return errInvalidGain
	}
	c.inputGainBits.Store(math.Float64bits(gain))
	return nil
}

// Metrics returns a lock-free snapshot of microphone and encoder telemetry.
func (c *Capture) Metrics() CaptureMetrics {
	return CaptureMetrics{
		RMS:            math.Float32frombits(c.rmsBits.Load()),
		Peak:           math.Float32frombits(c.peakBits.Load()),
		Talking:        c.talking.Load(),
		EncodedPackets: c.encodedPackets.Load(),
		DroppedFrames:  c.droppedFrames.Load(),
		EncodeErrors:   c.encodeErrors.Load(),
	}
}

// ListInputDevices returns the available capture endpoints reported by the backend.
func (c *Capture) ListInputDevices() ([]moho.DeviceInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return nil, errors.New("voice: capture closed")
	}
	capture, _, err := c.backend.ListDevices()
	if err != nil {
		return nil, err
	}
	return capture, nil
}

// SwitchInputDevice hot-swaps the active capture device without stopping the
// DSP pipeline or encoder worker.
func (c *Capture) SwitchInputDevice(id moho.DeviceID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return errors.New("voice: capture closed")
	}
	if c.device != nil {
		_ = c.device.Stop()
		_ = c.device.Close()
		c.device = nil
	}
	dev, err := c.backend.Open(c.deviceConfig(id), c.deviceCallback)
	if err != nil {
		return err
	}
	if dev == nil {
		return errors.New("voice: audio backend returned a nil capture device")
	}
	if err := dev.Start(); err != nil {
		_ = dev.Close()
		return err
	}
	c.device = dev
	c.inputID = id
	return nil
}

// Close stops the capture device, drains the worker goroutine, and releases
// the encoder and audio backend.
func (c *Capture) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	var result error
	if c.device != nil {
		result = errors.Join(result, c.device.Stop(), c.device.Close())
		c.device = nil
	}
	c.stopping.Store(true)
	c.signalWake()
	c.wg.Wait()
	if c.enc != nil {
		result = errors.Join(result, c.enc.Close())
		c.enc = nil
	}
	if c.backend != nil {
		result = errors.Join(result, c.backend.Close())
		c.backend = nil
	}
	return result
}
