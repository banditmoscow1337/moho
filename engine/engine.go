package engine

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/internal/cmdring"
	"github.com/banditmoscow1337/moho/pcm"
)

const (
	defaultSampleRate     = 48000
	defaultMaxVoices      = 128
	maxAllowedVoices      = 256
	defaultMaxBlockFrames = 2048
	defaultPeriodMillis   = 10
	minPeriodMillis       = 5
	maxPeriodMillis       = 20
	retiringPoolSize      = 16
	defaultRingCapacity   = 1024
	maxGroups             = 256
)

const (
	vpFlagGain uint16 = 1 << iota
	vpFlagPitch
	vpFlagPan
	vpFlagLowPass
	vpFlagHighPass
	vpFlagITD
)

const (
	sendFlagActive uint16 = 1 << iota
	sendFlagPreFader
	sendFlagVoice
)

// Diagnostics reports lock-free cumulative audio engine counters.
type Diagnostics struct {
	Callbacks     uint64
	StreamStarves uint64
	DroppedCmds   uint64
}

type engineConfig struct {
	sampleRate     int
	maxVoices      int
	maxBlockFrames int
	periodMillis   uint32
	appName        string
	streamName     string
	outputID       moho.DeviceID
	onDisconnect   func(error)
	limiterCfg     dsp.LimiterConfig
}

// Option configures an [Engine] created by [New] or [NewWithBackend].
type Option func(*engineConfig)

// WithSampleRate sets the output sample rate in Hz (default 48000).
func WithSampleRate(rate int) Option {
	return func(c *engineConfig) { c.sampleRate = rate }
}

// WithMaxVoices sets the fixed voice pool size in [1, 256] (default 128).
func WithMaxVoices(n int) Option {
	return func(c *engineConfig) { c.maxVoices = n }
}

// WithMaxBlockFrames sets the pre-allocated planar scratch/bus buffer length in
// frames (default 2048).
func WithMaxBlockFrames(n int) Option {
	return func(c *engineConfig) { c.maxBlockFrames = n }
}

// WithPeriodMillis sets the target audio device period in milliseconds,
// clamped to [5, 20] ms (default 10 ms).
func WithPeriodMillis(ms uint32) Option {
	return func(c *engineConfig) { c.periodMillis = ms }
}

// WithAppName sets the application name reported to OS audio servers.
func WithAppName(name string) Option {
	return func(c *engineConfig) { c.appName = name }
}

// WithStreamName sets the playback stream label reported to OS audio servers.
func WithStreamName(name string) Option {
	return func(c *engineConfig) { c.streamName = name }
}

// WithOutputDevice selects the playback device opened by the audio backend.
// An empty [moho.DeviceID] selects the system default output device.
func WithOutputDevice(id moho.DeviceID) Option {
	return func(c *engineConfig) { c.outputID = id }
}

// WithOnDisconnect registers a callback invoked when the active audio device
// loses its native stream and enters reconnect backoff. Callbacks must not block.
func WithOnDisconnect(fn func(error)) Option {
	return func(c *engineConfig) { c.onDisconnect = fn }
}

// WithMasterLimiter configures the lookahead brickwall limiter on [MasterBus].
func WithMasterLimiter(cfg dsp.LimiterConfig) Option {
	return func(c *engineConfig) { c.limiterCfg = cfg }
}

// Engine is a real-time graph-based bus audio mixer.
//
// All game-thread methods are serialized by controlMu and never block the audio
// callback. The audio callback runs lock-free with 0 heap allocations.
type Engine struct {
	controlMu sync.Mutex

	backend        moho.Backend
	device         moho.Device
	sampleRate     int
	maxBlockFrames int
	periodMillis   uint32
	appName        string
	streamName     string
	outputID       moho.DeviceID
	onDisconnect   func(error)

	cmdRing *cmdring.Ring[cmdring.Command]
	evRing  *cmdring.Ring[cmdring.Event]

	graph atomic.Pointer[graphSnapshot]

	// Control-thread bus topology metadata (protected by controlMu).
	busMeta [MaxBuses]busMeta
	nextBus BusID

	// Audio-thread bus state (owned by callback; metrics are atomic).
	buses [MaxBuses]busNode

	// Fixed voice pool and anti-click steal/fade-out pool (owned by callback).
	voices   []voiceSlot
	retiring []voiceSlot
	voiceSeq uint64

	// Pre-allocated audio-thread scratch buffers.
	voiceTmpL []float32
	voiceTmpR []float32

	masterLimiter *dsp.Limiter

	// Voice group limits (groupID 1..maxGroups-1; 0 = unlimited).
	groupIDs    map[string]uint32
	nextGroupID uint32
	groupLimits [maxGroups]atomic.Int32

	// Control-thread voice, preload cache, and stream lifecycle tracking.
	nextVoiceID   VoiceID
	cache         map[string]*SoundBuffer
	activeStreams map[VoiceID]*streamHandle
	workers       sync.WaitGroup
	closed        atomic.Bool

	// Lock-free telemetry counters.
	callbacks     atomic.Uint64
	streamStarves atomic.Uint64
	droppedCmds   atomic.Uint64
}

// New creates and starts an [Engine] on moho's default native audio backend.
func New(opts ...Option) (*Engine, error) {
	return NewWithBackend(moho.NewDefaultBackend(), opts...)
}

// NewWithBackend creates and starts an [Engine] on a caller-supplied backend.
// Engine takes ownership of backend and closes it on Close or init failure.
func NewWithBackend(backend moho.Backend, opts ...Option) (*Engine, error) {
	if backend == nil {
		return nil, errors.New("engine: audio backend is nil")
	}

	cfg := engineConfig{
		sampleRate:     defaultSampleRate,
		maxVoices:      defaultMaxVoices,
		maxBlockFrames: defaultMaxBlockFrames,
		periodMillis:   defaultPeriodMillis,
		appName:        "moho",
		streamName:     "Audio engine",
		limiterCfg:     dsp.DefaultLimiterConfig(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.sampleRate <= 0 {
		cfg.sampleRate = defaultSampleRate
	}
	if cfg.maxVoices < 1 {
		cfg.maxVoices = 1
	} else if cfg.maxVoices > maxAllowedVoices {
		cfg.maxVoices = maxAllowedVoices
	}
	if cfg.maxBlockFrames < 64 {
		cfg.maxBlockFrames = 64
	}
	if cfg.periodMillis < minPeriodMillis {
		cfg.periodMillis = minPeriodMillis
	} else if cfg.periodMillis > maxPeriodMillis {
		cfg.periodMillis = maxPeriodMillis
	}

	e := &Engine{
		backend:        backend,
		sampleRate:     cfg.sampleRate,
		maxBlockFrames: cfg.maxBlockFrames,
		periodMillis:   cfg.periodMillis,
		appName:        cfg.appName,
		streamName:     cfg.streamName,
		outputID:       cfg.outputID,
		onDisconnect:   cfg.onDisconnect,
		cmdRing:        cmdring.NewCommandRing(defaultRingCapacity),
		evRing:         cmdring.NewEventRing(defaultRingCapacity),
		nextBus:        1,
		voices:         make([]voiceSlot, cfg.maxVoices),
		retiring:       make([]voiceSlot, retiringPoolSize),
		voiceTmpL:      make([]float32, cfg.maxBlockFrames),
		voiceTmpR:      make([]float32, cfg.maxBlockFrames),
		masterLimiter:  dsp.NewLimiter(cfg.sampleRate, cfg.limiterCfg),
		groupIDs:       make(map[string]uint32),
		nextGroupID:    1,
		cache:          make(map[string]*SoundBuffer),
		activeStreams:  make(map[VoiceID]*streamHandle),
	}

	// Pre-allocate voice slots (including embedded SVF filters).
	for i := range e.voices {
		e.voices[i] = newVoiceSlot(cfg.sampleRate)
	}
	for i := range e.retiring {
		e.retiring[i] = newVoiceSlot(cfg.sampleRate)
	}

	// Initialize MasterBus (ID 0).
	e.busMeta[MasterBus] = busMeta{
		active: true,
		name:   "Master",
		parent: MasterBus,
	}
	e.buses[MasterBus].bufL = make([]float32, cfg.maxBlockFrames)
	e.buses[MasterBus].bufR = make([]float32, cfg.maxBlockFrames)
	e.buses[MasterBus].gain = pcm.NewGainRamp(1.0)

	snap, err := buildGraphSnapshot(&e.busMeta)
	if err != nil {
		return nil, err
	}
	e.graph.Store(snap)

	if err := backend.Init(); err != nil {
		_ = backend.Close()
		return nil, err
	}
	device, err := backend.Open(e.deviceConfig(cfg.outputID), e.callback)
	if err != nil {
		_ = backend.Close()
		return nil, err
	}
	if device == nil {
		_ = backend.Close()
		return nil, errors.New("engine: audio backend returned a nil device")
	}
	e.device = device
	if err := device.Start(); err != nil {
		_ = device.Close()
		_ = backend.Close()
		return nil, err
	}
	return e, nil
}

func (e *Engine) deviceConfig(outputID moho.DeviceID) moho.DeviceConfig {
	return moho.DeviceConfig{
		OutputID:           outputID,
		SampleRate:         uint32(e.sampleRate),
		Channels:           2,
		PeriodMillis:       e.periodMillis,
		PlaybackOnly:       true,
		AppName:            e.appName,
		PlaybackStreamName: e.streamName,
		OnDisconnect:       e.onDisconnect,
	}
}

// SampleRate returns the engine output sample rate in Hz.
func (e *Engine) SampleRate() int { return e.sampleRate }

// ListOutputDevices returns the available playback endpoints reported by the
// underlying audio backend.
func (e *Engine) ListOutputDevices() ([]moho.DeviceInfo, error) {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return nil, errors.New("engine: closed")
	}
	_, playback, err := e.backend.ListDevices()
	if err != nil {
		return nil, err
	}
	return playback, nil
}

// SwitchOutputDevice hot-swaps the active playback device without resetting
// the bus graph, preloaded sound cache, or active voice slots.
func (e *Engine) SwitchOutputDevice(id moho.DeviceID) error {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if e.device != nil {
		_ = e.device.Stop()
		_ = e.device.Close()
		e.device = nil
	}
	dev, err := e.backend.Open(e.deviceConfig(id), e.callback)
	if err != nil {
		return err
	}
	if dev == nil {
		return errors.New("engine: audio backend returned a nil device")
	}
	if err := dev.Start(); err != nil {
		_ = dev.Close()
		return err
	}
	e.device = dev
	e.outputID = id
	return nil
}

// Diagnostics returns cumulative lock-free engine counters.
func (e *Engine) Diagnostics() Diagnostics {
	return Diagnostics{
		Callbacks:     e.callbacks.Load(),
		StreamStarves: e.streamStarves.Load(),
		DroppedCmds:   e.droppedCmds.Load(),
	}
}

func (e *Engine) pushCmd(cmd cmdring.Command) bool {
	if !e.cmdRing.Push(cmd) {
		e.droppedCmds.Add(1)
		return false
	}
	return true
}

// reapFadedBusSendsLocked clears topological edges for bus aux sends whose
// fade-out ramp has completed on the audio thread. Caller must hold controlMu.
func (e *Engine) reapFadedBusSendsLocked() bool {
	changed := false
	for id := BusID(0); id < MaxBuses; id++ {
		m := &e.busMeta[id]
		if !m.active {
			continue
		}
		for s := range MaxAuxSends {
			if m.sendFadingOut[s] && e.buses[id].sendFadeDone[s].Load() {
				m.sendActive[s] = false
				m.sendFadingOut[s] = false
				changed = true
			}
		}
	}
	return changed
}

func (e *Engine) durationToFrames(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	f := int64(math.Round(d.Seconds() * float64(e.sampleRate)))
	if f <= 0 {
		return 0
	}
	if f > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(f)
}

// CreateBus adds a new bus to the audio graph and publishes an updated
// topologically sorted evaluation order.
func (e *Engine) CreateBus(cfg BusConfig) (BusID, error) {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return 0, errors.New("engine: closed")
	}
	if int(e.nextBus) >= MaxBuses {
		return 0, ErrBusLimitReached
	}
	if int(cfg.Parent) >= MaxBuses || !e.busMeta[cfg.Parent].active {
		return 0, ErrInvalidBus
	}

	gain := cfg.Gain
	if !pcm.ValidGain(gain) {
		gain = 1.0
	}

	id := e.nextBus
	e.buses[id].bufL = make([]float32, e.maxBlockFrames)
	e.buses[id].bufR = make([]float32, e.maxBlockFrames)
	e.buses[id].gain = pcm.NewGainRamp(gain)
	e.busMeta[id] = busMeta{
		active: true,
		name:   cfg.Name,
		parent: cfg.Parent,
	}

	e.reapFadedBusSendsLocked()
	snap, err := buildGraphSnapshot(&e.busMeta)
	if err != nil {
		e.busMeta[id] = busMeta{}
		e.buses[id].bufL = nil
		e.buses[id].bufR = nil
		return 0, err
	}
	e.nextBus++
	e.graph.Store(snap)
	return id, nil
}

// AddEffect appends a [dsp.Processor] to the given bus's effect chain.
func (e *Engine) AddEffect(bus BusID, proc dsp.Processor) error {
	if proc == nil {
		return errors.New("engine: nil processor")
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active {
		return ErrInvalidBus
	}

	proc.SetSampleRate(e.sampleRate)
	e.busMeta[bus].effects = append(e.busMeta[bus].effects, proc)
	snap, err := buildGraphSnapshot(&e.busMeta)
	if err != nil {
		e.busMeta[bus].effects = e.busMeta[bus].effects[:len(e.busMeta[bus].effects)-1]
		return err
	}
	e.graph.Store(snap)
	return nil
}

// SetBusSidechain binds source as the sidechain control bus for any
// [dsp.SidechainProcessor] on bus, re-sorting the evaluation graph and
// rejecting cycles.
func (e *Engine) SetBusSidechain(bus, source BusID) error {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active ||
		int(source) >= MaxBuses || !e.busMeta[source].active {
		return ErrInvalidBus
	}

	e.reapFadedBusSendsLocked()
	prevSrc := e.busMeta[bus].sidechainSource
	prevHas := e.busMeta[bus].hasSidechain
	e.busMeta[bus].sidechainSource = source
	e.busMeta[bus].hasSidechain = true

	snap, err := buildGraphSnapshot(&e.busMeta)
	if err != nil {
		e.busMeta[bus].sidechainSource = prevSrc
		e.busMeta[bus].hasSidechain = prevHas
		return err
	}
	e.graph.Store(snap)
	return nil
}

// SetBusGain schedules a smooth gain change on bus over ramp.
func (e *Engine) SetBusGain(bus BusID, gain float64, ramp time.Duration) error {
	if !pcm.ValidGain(gain) {
		return errors.New("engine: bus gain must be finite and >= 0")
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active {
		return ErrInvalidBus
	}

	if !e.pushCmd(cmdring.Command{
		Kind:       cmdring.CmdSetBusGain,
		BusID:      uint16(bus),
		RampFrames: e.durationToFrames(ramp),
		F0:         float32(gain),
	}) {
		return ErrCommandRingFull
	}
	return nil
}

// SetBusSend configures a bus-level auxiliary send slot [0..MaxAuxSends-1]
// routing bus to target. Setting gain == 0 disables the send.
func (e *Engine) SetBusSend(bus BusID, slot int, target BusID, gain float64, preFader bool, ramp time.Duration) error {
	if slot < 0 || slot >= MaxAuxSends {
		return ErrInvalidSendSlot
	}
	if !pcm.ValidGain(gain) {
		return errors.New("engine: send gain must be finite and >= 0")
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active ||
		int(target) >= MaxBuses || !e.busMeta[target].active {
		return ErrInvalidBus
	}

	e.reapFadedBusSendsLocked()
	prevTarget := e.busMeta[bus].sendTargets[slot]
	prevActive := e.busMeta[bus].sendActive[slot]
	prevFadingOut := e.busMeta[bus].sendFadingOut[slot]
	prevSnap := e.graph.Load()
	rampFrames := e.durationToFrames(ramp)
	active := gain > 0
	fadingOut := !active && rampFrames > 0 && prevActive
	// Keep the topological edge active while fading out an active send so the
	// target bus continues to be evaluated after the source bus during the ramp;
	// reapFadedBusSendsLocked removes the edge once the audio thread finishes.
	if active {
		e.busMeta[bus].sendTargets[slot] = target
		e.busMeta[bus].sendActive[slot] = true
		e.busMeta[bus].sendFadingOut[slot] = false
	} else if fadingOut {
		e.busMeta[bus].sendActive[slot] = true
		e.busMeta[bus].sendFadingOut[slot] = true
	} else {
		e.busMeta[bus].sendTargets[slot] = target
		e.busMeta[bus].sendActive[slot] = false
		e.busMeta[bus].sendFadingOut[slot] = false
	}

	snap, err := buildGraphSnapshot(&e.busMeta)
	if err != nil {
		e.busMeta[bus].sendTargets[slot] = prevTarget
		e.busMeta[bus].sendActive[slot] = prevActive
		e.busMeta[bus].sendFadingOut[slot] = prevFadingOut
		return err
	}
	e.graph.Store(snap)

	if fadingOut {
		e.buses[bus].sendFadeDone[slot].Store(false)
	}

	var flags uint16
	if active {
		flags |= sendFlagActive
	}
	if preFader {
		flags |= sendFlagPreFader
	}
	if !e.pushCmd(cmdring.Command{
		Kind:       cmdring.CmdSetBusSend,
		BusID:      uint16(bus),
		TargetID:   uint16(target),
		ParamID:    uint32(slot),
		Flags:      flags,
		RampFrames: rampFrames,
		F0:         float32(gain),
	}) {
		e.busMeta[bus].sendTargets[slot] = prevTarget
		e.busMeta[bus].sendActive[slot] = prevActive
		e.busMeta[bus].sendFadingOut[slot] = prevFadingOut
		e.graph.Store(prevSnap)
		return ErrCommandRingFull
	}
	return nil
}

// SetBusPaused pauses or resumes a bus without blocking the audio callback.
func (e *Engine) SetBusPaused(bus BusID, paused bool) error {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active {
		return ErrInvalidBus
	}

	var flags uint16
	if paused {
		flags = 1
	}
	if !e.pushCmd(cmdring.Command{
		Kind:  cmdring.CmdSetBusPaused,
		BusID: uint16(bus),
		Flags: flags,
	}) {
		return ErrCommandRingFull
	}
	return nil
}

// SetEffectParam enqueues a lock-free parameter update for effectIdx on bus.
// The target effect must implement [ParamSetter].
func (e *Engine) SetEffectParam(bus BusID, effectIdx int, paramID uint32, value float32) error {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active {
		return ErrInvalidBus
	}
	if effectIdx < 0 || effectIdx >= len(e.busMeta[bus].effects) {
		return errors.New("engine: invalid effect index")
	}
	if !e.pushCmd(cmdring.Command{
		Kind:     cmdring.CmdSetEffectParam,
		BusID:    uint16(bus),
		TargetID: uint16(effectIdx),
		ParamID:  paramID,
		F0:       value,
	}) {
		return ErrCommandRingFull
	}
	return nil
}

// BusMetrics returns the most recent lock-free PeakL, PeakR, and RMS levels for bus.
func (e *Engine) BusMetrics(bus BusID) BusMetrics {
	if int(bus) >= MaxBuses {
		return BusMetrics{}
	}
	return e.buses[bus].loadMetrics()
}

func (e *Engine) internGroupLocked(name string) uint32 {
	if name == "" {
		return 0
	}
	if id, ok := e.groupIDs[name]; ok {
		return id
	}
	if e.nextGroupID >= maxGroups {
		return 0
	}
	id := e.nextGroupID
	e.nextGroupID++
	e.groupIDs[name] = id
	return id
}

// SetGroupLimit configures the maximum number of concurrent voices allowed in
// group (<= 0 disables the limit). Excess voices trigger priority stealing with
// a 5 ms anti-click fade-out.
func (e *Engine) SetGroupLimit(group string, maxConcurrent int) {
	if group == "" {
		return
	}
	e.controlMu.Lock()
	id := e.internGroupLocked(group)
	e.controlMu.Unlock()
	if id == 0 {
		return
	}
	if maxConcurrent < 0 {
		maxConcurrent = 0
	}
	e.groupLimits[id].Store(int32(maxConcurrent))
}

func resolvePlayParams(params PlayParams, buf *SoundBuffer) (gain, pitch, panL, panR, lpfHz, hpfHz float64, loop pcm.LoopPoints) {
	gain = params.Gain
	if !pcm.ValidGain(gain) {
		gain = 1.0
	}
	pitch = params.Pitch
	if !pcm.ValidGain(pitch) || pitch == 0 {
		pitch = 1.0
	}
	if params.HasExplicitPan || params.PanL > 0 || params.PanR > 0 {
		panL = params.PanL
		panR = params.PanR
		if !pcm.ValidGain(panL) {
			panL = 0
		}
		if !pcm.ValidGain(panR) {
			panR = 0
		}
	} else {
		pL, pR := pcm.PanGains(params.Pan)
		panL, panR = float64(pL), float64(pR)
	}
	lpfHz = params.LowPassCutoffHz
	if lpfHz <= 0 || math.IsNaN(lpfHz) {
		lpfHz = 20000.0
	}
	hpfHz = params.HighPassCutoffHz
	if hpfHz < 0 || math.IsNaN(hpfHz) {
		hpfHz = 0
	}

	if params.Loop {
		start := params.LoopStartFrame
		end := params.LoopEndFrame
		if buf != nil {
			if end <= start {
				if buf.Loop.Enabled && buf.Loop.End > buf.Loop.Start {
					start = buf.Loop.Start
					end = buf.Loop.End
				} else {
					start = 0
					end = buf.Frames()
				}
			}
		}
		loop = pcm.LoopPoints{Start: start, End: end, Enabled: true}
	}
	return
}

// Play starts playback of a pre-decoded [SoundBuffer] on the audio thread.
func (e *Engine) Play(buf *SoundBuffer, params PlayParams) (VoiceID, error) {
	if buf == nil || buf.Frames() == 0 {
		return 0, errors.New("engine: empty sound buffer")
	}

	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return 0, errors.New("engine: closed")
	}
	if int(params.Bus) >= MaxBuses || !e.busMeta[params.Bus].active {
		return 0, ErrInvalidBus
	}

	gain, pitch, panL, panR, lpfHz, hpfHz, loop := resolvePlayParams(params, buf)
	e.nextVoiceID++
	id := e.nextVoiceID
	groupID := e.internGroupLocked(params.Group)

	payload := &playVoicePayload{
		buf:             buf,
		groupID:         groupID,
		priority:        params.Priority,
		gain:            gain,
		pitch:           pitch,
		panL:            panL,
		panR:            panR,
		lpfHz:           lpfHz,
		hpfHz:           hpfHz,
		itdL:            params.ITDLeftSamples,
		itdR:            params.ITDRightSamples,
		startFrame:      params.StartFrame,
		loop:            loop,
		protected:       params.Protected,
		playDuringPause: params.PlayDuringPause,
		sends:           params.Sends,
	}

	if !e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdPlayVoice,
		BusID:   uint16(params.Bus),
		VoiceID: uint64(id),
		Payload: payload,
	}) {
		return 0, ErrCommandRingFull
	}
	return id, nil
}

// PlayStream starts asynchronous streaming playback fed over a lock-free
// [moho.PCMRing] (zero shared mutex with the audio callback).
func (e *Engine) PlayStream(format pcm.Format, opener func() (io.ReadCloser, error), params PlayParams) (VoiceID, error) {
	if opener == nil {
		return 0, errors.New("engine: nil stream opener")
	}
	if _, err := format.FrameBytes(); err != nil {
		return 0, err
	}

	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return 0, errors.New("engine: closed")
	}
	if int(params.Bus) >= MaxBuses || !e.busMeta[params.Bus].active {
		return 0, ErrInvalidBus
	}

	gain, pitch, panL, panR, lpfHz, hpfHz, _ := resolvePlayParams(params, nil)
	e.nextVoiceID++
	id := e.nextVoiceID
	groupID := e.internGroupLocked(params.Group)

	handle := newStreamHandle(format.SampleRate, format.Channels, e.maxBlockFrames, e.sampleRate)
	e.activeStreams[id] = handle

	e.workers.Add(1)
	go func() {
		defer e.workers.Done()
		runStreamWorker(format, opener, params.Loop, handle)
	}()

	payload := &playVoicePayload{
		stream:          handle,
		groupID:         groupID,
		priority:        params.Priority,
		gain:            gain,
		pitch:           pitch,
		panL:            panL,
		panR:            panR,
		lpfHz:           lpfHz,
		hpfHz:           hpfHz,
		itdL:            params.ITDLeftSamples,
		itdR:            params.ITDRightSamples,
		protected:       params.Protected,
		playDuringPause: params.PlayDuringPause,
		sends:           params.Sends,
	}

	if !e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdPlayVoice,
		BusID:   uint16(params.Bus),
		VoiceID: uint64(id),
		Payload: payload,
	}) {
		handle.signalStop()
		delete(e.activeStreams, id)
		return 0, ErrCommandRingFull
	}
	return id, nil
}

// PlayLiveStream starts low-latency streaming playback fed directly from a
// caller-owned [moho.PCMRing] containing interleaved float32 LE PCM frames.
// Unlike [Engine.PlayStream], PlayLiveStream does not spawn a background
// worker goroutine and never closes ring; the caller retains ownership of ring.
func (e *Engine) PlayLiveStream(sampleRate, channels int, ring *moho.PCMRing, params PlayParams) (VoiceID, error) {
	if ring == nil {
		return 0, errors.New("engine: nil PCM ring")
	}
	if sampleRate <= 0 {
		return 0, errors.New("engine: invalid stream sample rate")
	}
	if channels != 1 && channels != 2 {
		return 0, errors.New("engine: stream channels must be 1 or 2")
	}

	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if e.closed.Load() {
		return 0, errors.New("engine: closed")
	}
	if int(params.Bus) >= MaxBuses || !e.busMeta[params.Bus].active {
		return 0, ErrInvalidBus
	}

	gain, pitch, panL, panR, lpfHz, hpfHz, _ := resolvePlayParams(params, nil)
	e.nextVoiceID++
	id := e.nextVoiceID
	groupID := e.internGroupLocked(params.Group)

	handle := newLiveStreamHandle(sampleRate, channels, e.maxBlockFrames, e.sampleRate, ring)

	payload := &playVoicePayload{
		stream:          handle,
		groupID:         groupID,
		priority:        params.Priority,
		gain:            gain,
		pitch:           pitch,
		panL:            panL,
		panR:            panR,
		lpfHz:           lpfHz,
		hpfHz:           hpfHz,
		itdL:            params.ITDLeftSamples,
		itdR:            params.ITDRightSamples,
		protected:       params.Protected,
		playDuringPause: params.PlayDuringPause,
		sends:           params.Sends,
	}

	if !e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdPlayVoice,
		BusID:   uint16(params.Bus),
		VoiceID: uint64(id),
		Payload: payload,
	}) {
		return 0, ErrCommandRingFull
	}
	return id, nil
}

// StopVoice immediately stops a playing voice.
func (e *Engine) StopVoice(id VoiceID) {
	if id == 0 {
		return
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return
	}
	if h, ok := e.activeStreams[id]; ok {
		h.signalStop()
		delete(e.activeStreams, id)
	}
	e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdStopVoice,
		VoiceID: uint64(id),
	})
}

// FadeOutAndStop smoothly fades a voice to silence over duration and stops it.
func (e *Engine) FadeOutAndStop(id VoiceID, duration time.Duration) {
	if id == 0 {
		return
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return
	}
	e.pushCmd(cmdring.Command{
		Kind:       cmdring.CmdFadeOutVoice,
		VoiceID:    uint64(id),
		RampFrames: e.durationToFrames(duration),
	})
}

// SetVoiceParams enqueues a zero-allocation parameter update for an active voice.
func (e *Engine) SetVoiceParams(id VoiceID, params VoiceParams, ramp time.Duration) {
	if id == 0 {
		return
	}
	var flags uint16
	cmd := cmdring.Command{
		Kind:       cmdring.CmdSetVoiceParams,
		VoiceID:    uint64(id),
		RampFrames: e.durationToFrames(ramp),
	}
	if params.HasGain && pcm.ValidGain(params.Gain) {
		flags |= vpFlagGain
		cmd.F0 = float32(params.Gain)
	}
	if params.HasPitch && pcm.ValidGain(params.Pitch) && params.Pitch > 0 {
		flags |= vpFlagPitch
		cmd.F1 = float32(params.Pitch)
	}
	if params.HasPan && pcm.ValidGain(params.PanL) && pcm.ValidGain(params.PanR) {
		flags |= vpFlagPan
		cmd.F2 = float32(params.PanL)
		cmd.F3 = float32(params.PanR)
	}
	if params.HasLowPass {
		flags |= vpFlagLowPass
		cmd.F4 = float32(params.LowPassHz)
	}
	if params.HasHighPass {
		flags |= vpFlagHighPass
		cmd.F5 = float32(params.HighPassHz)
	}
	if params.HasITD {
		flags |= vpFlagITD
		cmd.F6 = params.ITDLeft
		cmd.F7 = params.ITDRight
	}
	if flags == 0 {
		return
	}
	cmd.Flags = flags

	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return
	}
	e.pushCmd(cmd)
}

// SetVoiceBus reroutes an active voice to bus on the audio thread.
func (e *Engine) SetVoiceBus(id VoiceID, bus BusID) error {
	if id == 0 {
		return nil
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(bus) >= MaxBuses || !e.busMeta[bus].active {
		return ErrInvalidBus
	}
	if !e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdSetVoiceBus,
		VoiceID: uint64(id),
		BusID:   uint16(bus),
	}) {
		return ErrCommandRingFull
	}
	return nil
}

// SetVoicePriority updates the stealing priority of an active voice.
func (e *Engine) SetVoicePriority(id VoiceID, priority float32) {
	if id == 0 || math.IsNaN(float64(priority)) {
		return
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return
	}
	e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdSetVoicePriority,
		VoiceID: uint64(id),
		F0:      priority,
	})
}

// SetVoicePaused pauses or resumes a single active voice with a 5 ms anti-click ramp.
func (e *Engine) SetVoicePaused(id VoiceID, paused bool) {
	if id == 0 {
		return
	}
	var flags uint16
	if paused {
		flags = 1
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return
	}
	e.pushCmd(cmdring.Command{
		Kind:    cmdring.CmdSetVoicePaused,
		VoiceID: uint64(id),
		Flags:   flags,
	})
}

// SetVoiceSend updates an auxiliary send slot [0..MaxAuxSends-1] on an active voice.
func (e *Engine) SetVoiceSend(id VoiceID, slot int, target BusID, gain float64, preFader bool, ramp time.Duration) error {
	if id == 0 {
		return nil
	}
	if slot < 0 || slot >= MaxAuxSends {
		return ErrInvalidSendSlot
	}
	if !pcm.ValidGain(gain) {
		return errors.New("engine: send gain must be finite and >= 0")
	}
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	if e.closed.Load() {
		return errors.New("engine: closed")
	}
	if int(target) >= MaxBuses || !e.busMeta[target].active {
		return ErrInvalidBus
	}

	flags := sendFlagVoice
	if gain > 0 {
		flags |= sendFlagActive
	}
	if preFader {
		flags |= sendFlagPreFader
	}
	if !e.pushCmd(cmdring.Command{
		Kind:       cmdring.CmdSetBusSend,
		VoiceID:    uint64(id),
		TargetID:   uint16(target),
		ParamID:    uint32(slot),
		Flags:      flags,
		RampFrames: e.durationToFrames(ramp),
		F0:         float32(gain),
	}) {
		return ErrCommandRingFull
	}
	return nil
}

// Update drains completed voice events from the reverse event ring, releases
// finished streaming workers, and returns the VoiceIDs that finished since the
// previous Update call.
func (e *Engine) Update() []VoiceID {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	var finished []VoiceID
	for ev, ok := e.evRing.Pop(); ok; ev, ok = e.evRing.Pop() {
		if ev.Kind == cmdring.EventVoiceFinished && ev.VoiceID != 0 {
			vid := VoiceID(ev.VoiceID)
			if h, exists := e.activeStreams[vid]; exists {
				h.signalStop()
				delete(e.activeStreams, vid)
			}
			finished = append(finished, vid)
		}
	}
	// Reclaim any finished stream whose EventVoiceFinished was dropped on evRing overflow.
	for vid, h := range e.activeStreams {
		if h.stopped.Load() {
			delete(e.activeStreams, vid)
		}
	}
	if !e.closed.Load() && e.reapFadedBusSendsLocked() {
		if snap, err := buildGraphSnapshot(&e.busMeta); err == nil {
			e.graph.Store(snap)
		}
	}
	return finished
}

// Close stops the audio device, stops all streaming workers, and releases the backend.
func (e *Engine) Close() error {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()

	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}

	var result error
	if e.device != nil {
		result = errors.Join(result, e.device.Stop(), e.device.Close())
	}
	for id, h := range e.activeStreams {
		h.signalStop()
		delete(e.activeStreams, id)
	}
	clear(e.cache)
	e.workers.Wait()
	if e.backend != nil {
		result = errors.Join(result, e.backend.Close())
	}
	return result
}

// callback is the real-time audio callback invoked by the native backend.
// It performs zero heap allocations and acquires zero mutexes.
func (e *Engine) callback(output, _ []byte, frameCount uint32) {
	e.callbacks.Add(1)
	totalFrames := min(len(output)/8, int(frameCount))
	if totalFrames <= 0 {
		clear(output)
		return
	}

	offset := 0
	for offset < totalFrames {
		chunk := min(totalFrames-offset, e.maxBlockFrames)
		e.renderBlock(output[offset*8:(offset+chunk)*8], chunk)
		offset += chunk
	}
}

func (e *Engine) renderBlock(output []byte, n int) {
	snap := e.graph.Load()
	if snap == nil {
		clear(output)
		return
	}

	// 1. Drain all pending control commands lock-free.
	for cmd, ok := e.cmdRing.Pop(); ok; cmd, ok = e.cmdRing.Pop() {
		e.applyCommand(cmd, snap)
	}

	// 2. Clear planar buffers of all active buses.
	for _, id := range snap.evalOrder {
		b := &e.buses[id]
		clear(b.bufL[:n])
		clear(b.bufR[:n])
		b.hasPlayDuringPause = false
	}

	// 3. Render active voices and retiring fade-out voices into their bus & sends.
	for i := range e.voices {
		if e.voices[i].active {
			e.renderVoice(&e.voices[i], n, snap)
		}
	}
	for i := range e.retiring {
		if e.retiring[i].active {
			e.renderVoice(&e.retiring[i], n, snap)
		}
	}

	// 4. Evaluate buses in topological order (leaves -> parents -> MasterBus).
	for _, id := range snap.evalOrder {
		b := &e.buses[id]
		bs := &snap.buses[id]
		bufL := b.bufL[:n]
		bufR := b.bufR[:n]

		if b.paused && !b.hasPlayDuringPause {
			clear(bufL)
			clear(bufR)
			b.storeMetrics(0, 0, 0)
			continue
		}

		// Run bus DSP chain (including sidechain processors).
		for _, fx := range bs.effects {
			if bs.hasSidechain {
				if sc, ok := fx.(dsp.SidechainProcessor); ok {
					scBus := &e.buses[bs.sidechainSource]
					sc.ProcessSidechain(bufL, bufR, scBus.bufL[:n], scBus.bufR[:n])
					continue
				}
			}
			fx.Process(bufL, bufR)
		}

		// Pre-fader bus aux sends.
		for s := range MaxAuxSends {
			snd := &b.sends[s]
			if snd.Active && snd.PreFader && int(snd.Target) < MaxBuses && snap.buses[snd.Target].active {
				accumulatePlanarRamp(e.buses[snd.Target].bufL[:n], e.buses[snd.Target].bufR[:n], bufL, bufR, &snd.Gain)
				if b.hasPlayDuringPause {
					e.buses[snd.Target].hasPlayDuringPause = true
				}
				if !snd.Gain.Active() && snd.Gain.Target() == 0 {
					snd.Active = false
					b.sendFadeDone[s].Store(true)
				}
			}
		}

		// Apply bus gain ramp.
		applyPlanarGainRamp(bufL, bufR, &b.gain)

		// Compute and store lock-free bus metrics (PeakL, PeakR, RMS).
		peakL, peakR, rms := computePlanarMetrics(bufL, bufR)
		b.storeMetrics(peakL, peakR, rms)

		// Post-fader bus aux sends.
		for s := range MaxAuxSends {
			snd := &b.sends[s]
			if snd.Active && !snd.PreFader && int(snd.Target) < MaxBuses && snap.buses[snd.Target].active {
				accumulatePlanarRamp(e.buses[snd.Target].bufL[:n], e.buses[snd.Target].bufR[:n], bufL, bufR, &snd.Gain)
				if b.hasPlayDuringPause {
					e.buses[snd.Target].hasPlayDuringPause = true
				}
				if !snd.Gain.Active() && snd.Gain.Target() == 0 {
					snd.Active = false
					b.sendFadeDone[s].Store(true)
				}
			}
		}

		// Sum into parent bus.
		if id != MasterBus && int(bs.parent) < MaxBuses && snap.buses[bs.parent].active {
			parent := &e.buses[bs.parent]
			addPlanar(parent.bufL[:n], parent.bufR[:n], bufL, bufR)
			if b.hasPlayDuringPause {
				parent.hasPlayDuringPause = true
			}
		}
	}

	// 5. MasterBus brickwall limiter + planar L/R -> interleaved float32 LE.
	masterL := e.buses[MasterBus].bufL[:n]
	masterR := e.buses[MasterBus].bufR[:n]
	e.masterLimiter.Process(masterL, masterR)

	for i := range n {
		off := i * 8
		binary.LittleEndian.PutUint32(output[off:], math.Float32bits(masterL[i]))
		binary.LittleEndian.PutUint32(output[off+4:], math.Float32bits(masterR[i]))
	}
}

func (e *Engine) applyCommand(cmd cmdring.Command, snap *graphSnapshot) {
	switch cmd.Kind {
	case cmdring.CmdPlayVoice:
		p, ok := cmd.Payload.(*playVoicePayload)
		if !ok || p == nil {
			return
		}
		e.startVoice(VoiceID(cmd.VoiceID), BusID(cmd.BusID), p)

	case cmdring.CmdStopVoice:
		vid := VoiceID(cmd.VoiceID)
		for i := range e.voices {
			if e.voices[i].active && e.voices[i].id == vid {
				e.finishVoice(&e.voices[i])
				return
			}
		}

	case cmdring.CmdFadeOutVoice:
		vid := VoiceID(cmd.VoiceID)
		frames := int(cmd.RampFrames)
		for i := range e.voices {
			v := &e.voices[i]
			if v.active && v.id == vid {
				if frames <= 0 {
					e.finishVoice(v)
				} else {
					v.stopping = true
					v.gain.SetTarget(0, frames)
				}
				return
			}
		}

	case cmdring.CmdSetVoiceParams:
		vid := VoiceID(cmd.VoiceID)
		frames := int(cmd.RampFrames)
		for i := range e.voices {
			v := &e.voices[i]
			if v.active && v.id == vid {
				if cmd.Flags&vpFlagGain != 0 {
					v.gain.SetTarget(float64(cmd.F0), frames)
				}
				if cmd.Flags&vpFlagPitch != 0 {
					v.pitch.SetTarget(float64(cmd.F1), frames)
				}
				if cmd.Flags&vpFlagPan != 0 {
					v.panL.SetTarget(float64(cmd.F2), frames)
					v.panR.SetTarget(float64(cmd.F3), frames)
				}
				if cmd.Flags&vpFlagLowPass != 0 {
					v.lpfHz = float64(cmd.F4)
					v.lpf.SetCutoff(v.lpfHz)
				}
				if cmd.Flags&vpFlagHighPass != 0 {
					v.hpfHz = float64(cmd.F5)
					v.hpf.SetCutoff(v.hpfHz)
				}
				if cmd.Flags&vpFlagITD != 0 {
					v.itd.setTarget(cmd.F6, cmd.F7, frames == 0)
				}
				return
			}
		}

	case cmdring.CmdSetBusGain:
		if int(cmd.BusID) < MaxBuses {
			e.buses[cmd.BusID].gain.SetTarget(float64(cmd.F0), int(cmd.RampFrames))
		}

	case cmdring.CmdSetBusSend:
		slot := int(cmd.ParamID)
		if slot < 0 || slot >= MaxAuxSends {
			return
		}
		active := cmd.Flags&sendFlagActive != 0
		preFader := cmd.Flags&sendFlagPreFader != 0
		applySend := func(snd *AuxSend) {
			if active {
				snd.Target = BusID(cmd.TargetID)
				snd.PreFader = preFader
				snd.Active = true
				snd.Gain.SetTarget(float64(cmd.F0), int(cmd.RampFrames))
				return
			}
			if cmd.RampFrames > 0 && snd.Active {
				snd.Gain.SetTarget(0, int(cmd.RampFrames))
				return
			}
			snd.Gain.SetTarget(0, 0)
			snd.Active = false
		}
		if cmd.Flags&sendFlagVoice != 0 {
			vid := VoiceID(cmd.VoiceID)
			for i := range e.voices {
				v := &e.voices[i]
				if v.active && v.id == vid {
					applySend(&v.sends[slot])
					return
				}
			}
			return
		}
		if int(cmd.BusID) < MaxBuses {
			snd := &e.buses[cmd.BusID].sends[slot]
			applySend(snd)
			if !snd.Active {
				e.buses[cmd.BusID].sendFadeDone[slot].Store(true)
			}
		}

	case cmdring.CmdSetEffectParam:
		if int(cmd.BusID) < MaxBuses {
			effects := snap.buses[cmd.BusID].effects
			idx := int(cmd.TargetID)
			if idx >= 0 && idx < len(effects) {
				if ps, ok := effects[idx].(ParamSetter); ok {
					ps.SetParam(cmd.ParamID, cmd.F0)
				}
			}
		}

	case cmdring.CmdSetBusPaused:
		if int(cmd.BusID) < MaxBuses {
			e.buses[cmd.BusID].paused = cmd.Flags != 0
		}

	case cmdring.CmdSetVoiceBus:
		if int(cmd.BusID) >= MaxBuses || !snap.buses[cmd.BusID].active {
			return
		}
		vid := VoiceID(cmd.VoiceID)
		for i := range e.voices {
			v := &e.voices[i]
			if v.active && v.id == vid {
				v.bus = BusID(cmd.BusID)
				return
			}
		}

	case cmdring.CmdSetVoicePriority:
		vid := VoiceID(cmd.VoiceID)
		for i := range e.voices {
			v := &e.voices[i]
			if v.active && v.id == vid {
				v.priority = cmd.F0
				return
			}
		}

	case cmdring.CmdSetVoicePaused:
		vid := VoiceID(cmd.VoiceID)
		paused := cmd.Flags != 0
		rampFrames := int(math.Round(stealFadeMillis * 0.001 * float64(e.sampleRate)))
		if rampFrames < 1 {
			rampFrames = 1
		}
		for i := range e.voices {
			v := &e.voices[i]
			if v.active && v.id == vid {
				if v.paused == paused {
					return
				}
				v.paused = paused
				if paused {
					v.pauseGain.SetTarget(0, rampFrames)
				} else {
					v.pauseGain.SetTarget(1, rampFrames)
				}
				return
			}
		}
	}
}

func (e *Engine) startVoice(id VoiceID, bus BusID, p *playVoicePayload) {
	// 1. Enforce voice group polyphony limit if configured.
	if p.groupID > 0 && int(p.groupID) < maxGroups {
		if limit := int(e.groupLimits[p.groupID].Load()); limit > 0 {
			count := 0
			victimIdx := -1
			for i := range e.voices {
				v := &e.voices[i]
				if !v.active || v.groupID != p.groupID {
					continue
				}
				count++
				if !v.protected && v.priority <= p.priority {
					if victimIdx == -1 || isBetterVictim(v, &e.voices[victimIdx]) {
						victimIdx = i
					}
				}
			}
			if count >= limit {
				if victimIdx == -1 {
					e.declineVoice(id, p)
					return
				}
				e.retireVoiceForSteal(&e.voices[victimIdx])
				e.voiceSeq++
				e.voices[victimIdx].initFromPayload(id, e.voiceSeq, bus, p, e.sampleRate)
				return
			}
		}
	}

	// 2. Find a free slot in the voice pool.
	for i := range e.voices {
		if !e.voices[i].active {
			e.voiceSeq++
			e.voices[i].initFromPayload(id, e.voiceSeq, bus, p, e.sampleRate)
			return
		}
	}

	// 3. Pool full: steal the lowest-priority non-protected voice with 5 ms fade-out.
	victimIdx := -1
	for i := range e.voices {
		v := &e.voices[i]
		if v.protected || v.priority > p.priority {
			continue
		}
		if victimIdx == -1 || isBetterVictim(v, &e.voices[victimIdx]) {
			victimIdx = i
		}
	}
	if victimIdx == -1 {
		e.declineVoice(id, p)
		return
	}

	e.retireVoiceForSteal(&e.voices[victimIdx])
	e.voiceSeq++
	e.voices[victimIdx].initFromPayload(id, e.voiceSeq, bus, p, e.sampleRate)
}

func isBetterVictim(candidate, current *voiceSlot) bool {
	if candidate.priority != current.priority {
		return candidate.priority < current.priority
	}
	return candidate.started < current.started
}

func (e *Engine) declineVoice(id VoiceID, p *playVoicePayload) {
	if p.stream != nil {
		p.stream.signalStop()
	}
	e.evRing.Push(cmdring.Event{
		Kind:    cmdring.EventVoiceFinished,
		VoiceID: uint64(id),
	})
}

func (e *Engine) retireVoiceForSteal(v *voiceSlot) {
	fadeFrames := int(math.Round(stealFadeMillis * 0.001 * float64(e.sampleRate)))
	if fadeFrames < 1 {
		fadeFrames = 1
	}

	// Find a free retiring slot (or overwrite the quietest retiring slot).
	slotIdx := -1
	for i := range e.retiring {
		if !e.retiring[i].active {
			slotIdx = i
			break
		}
	}
	if slotIdx == -1 {
		slotIdx = 0
		for i := 1; i < len(e.retiring); i++ {
			if e.retiring[i].gain.Current() < e.retiring[slotIdx].gain.Current() {
				slotIdx = i
			}
		}
		e.finishVoice(&e.retiring[slotIdx])
	}
	v.copyPlaybackForFade(&e.retiring[slotIdx], fadeFrames)
}

func (e *Engine) finishVoice(v *voiceSlot) {
	vid := v.id
	if v.stream != nil {
		v.stream.signalStop()
	}
	v.clear()
	if vid != 0 {
		e.evRing.Push(cmdring.Event{
			Kind:    cmdring.EventVoiceFinished,
			VoiceID: uint64(vid),
		})
	}
}

func (e *Engine) renderVoice(v *voiceSlot, n int, snap *graphSnapshot) {
	if int(v.bus) >= MaxBuses || !snap.buses[v.bus].active {
		e.finishVoice(v)
		return
	}
	if e.buses[v.bus].paused && !v.playDuringPause {
		return
	}
	if v.paused && !v.pauseGain.Active() {
		return
	}

	tmpL := e.voiceTmpL[:n]
	tmpR := e.voiceTmpR[:n]
	var written int
	var finished bool

	if v.buf != nil {
		written, finished = renderStaticVoice(v, tmpL, tmpR)
	} else if v.stream != nil {
		written, finished = e.renderStreamVoice(v, tmpL, tmpR)
	} else {
		e.finishVoice(v)
		return
	}

	if written == 0 {
		if finished {
			e.finishVoice(v)
		}
		return
	}

	wL := tmpL[:written]
	wR := tmpR[:written]

	// Per-voice SVF (bypassed when cutoff is outside active range).
	if v.lpfHz < LowPassBypassHz {
		v.lpf.Process(wL, wR)
	}
	if v.hpfHz > HighPassBypassHz {
		v.hpf.Process(wL, wR)
	}

	// Per-voice ITD binaural micro-delay.
	v.itd.process(wL, wR)

	// Per-voice pause anti-click ramp (5 ms fade-out/fade-in).
	if v.pauseGain.Active() {
		for i := range written {
			pg := v.pauseGain.Next()
			wL[i] *= pg
			wR[i] *= pg
		}
	}

	// Pre-fader voice aux sends.
	for s := range MaxAuxSends {
		snd := &v.sends[s]
		if snd.Active && snd.PreFader && int(snd.Target) < MaxBuses && snap.buses[snd.Target].active {
			accumulatePlanarRamp(e.buses[snd.Target].bufL[:written], e.buses[snd.Target].bufR[:written], wL, wR, &snd.Gain)
			if !snd.Gain.Active() && snd.Gain.Target() == 0 {
				snd.Active = false
			}
		}
	}

	// Apply voice Gain + PanL/PanR in place.
	if !v.gain.Active() && !v.panL.Active() && !v.panR.Active() {
		gL := float32(v.gain.Target() * v.panL.Target())
		gR := float32(v.gain.Target() * v.panR.Target())
		for i := range written {
			wL[i] *= gL
			wR[i] *= gR
		}
	} else {
		for i := range written {
			g := v.gain.Next()
			wL[i] *= g * v.panL.Next()
			wR[i] *= g * v.panR.Next()
		}
	}

	// Sum into target bus.
	dstBus := &e.buses[v.bus]
	addPlanar(dstBus.bufL[:written], dstBus.bufR[:written], wL, wR)
	if v.playDuringPause {
		dstBus.hasPlayDuringPause = true
	}

	// Post-fader voice aux sends.
	for s := range MaxAuxSends {
		snd := &v.sends[s]
		if snd.Active && !snd.PreFader && int(snd.Target) < MaxBuses && snap.buses[snd.Target].active {
			accumulatePlanarRamp(e.buses[snd.Target].bufL[:written], e.buses[snd.Target].bufR[:written], wL, wR, &snd.Gain)
			if !snd.Gain.Active() && snd.Gain.Target() == 0 {
				snd.Active = false
			}
		}
	}

	if v.stopping && !v.gain.Active() && v.gain.Target() == 0 {
		finished = true
	}
	if finished {
		e.finishVoice(v)
	}
}

func renderStaticVoice(v *voiceSlot, dstL, dstR []float32) (int, bool) {
	n := len(dstL)
	buf := v.buf

	// Fast path: 1:1 sample rate, unity pitch, integer frame position -> direct copy.
	if !v.pitch.Active() && v.pitch.Target() == 1.0 && v.baseRatio == 1.0 && v.pos == math.Trunc(v.pos) {
		pos := int(v.pos)
		srcFrames := buf.Frames()
		looping := v.loop.Enabled && v.loop.End > v.loop.Start && v.loop.End <= srcFrames
		stereo := buf.IsStereo()

		written := 0
		for written < n {
			if looping {
				if pos >= v.loop.End {
					pos = v.loop.Start + (pos-v.loop.Start)%(v.loop.End-v.loop.Start)
				}
				avail := v.loop.End - pos
				chunk := min(n-written, avail)
				copy(dstL[written:written+chunk], buf.Left[pos:pos+chunk])
				if stereo {
					copy(dstR[written:written+chunk], buf.Right[pos:pos+chunk])
				} else {
					copy(dstR[written:written+chunk], buf.Left[pos:pos+chunk])
				}
				pos += chunk
				written += chunk
				if pos >= v.loop.End {
					pos = v.loop.Start
				}
			} else {
				if pos >= srcFrames {
					v.pos = float64(pos)
					return written, true
				}
				chunk := min(n-written, srcFrames-pos)
				copy(dstL[written:written+chunk], buf.Left[pos:pos+chunk])
				if stereo {
					copy(dstR[written:written+chunk], buf.Right[pos:pos+chunk])
				} else {
					copy(dstR[written:written+chunk], buf.Left[pos:pos+chunk])
				}
				pos += chunk
				written += chunk
				if pos >= srcFrames {
					v.pos = float64(pos)
					return written, true
				}
			}
		}
		v.pos = float64(pos)
		return written, false
	}

	// General 4-point Hermite resampling path.
	var written int
	var nextPos float64
	var done bool
	if buf.IsStereo() {
		written, nextPos, done = pcm.ResampleStereo(dstL, dstR, buf.Left, buf.Right, v.pos, v.baseRatio, &v.pitch, v.loop)
	} else {
		written, nextPos, done = pcm.ResampleMono(dstL, buf.Left, v.pos, v.baseRatio, &v.pitch, v.loop)
		copy(dstR[:written], dstL[:written])
	}
	v.pos = nextPos
	return written, done
}

func (e *Engine) renderStreamVoice(v *voiceSlot, dstL, dstR []float32) (int, bool) {
	sh := v.stream
	frameBytes := sh.channels * 4

	// Fast path: 1:1 sample rate, unity pitch, and no staged resampling frames.
	if !v.pitch.Active() && v.pitch.Target() == 1.0 && v.baseRatio == 1.0 && sh.bufLen == 0 {
		wantBytes := min(len(dstL)*frameBytes, len(sh.scratch))
		gotBytes := sh.ring.ReadBytes(sh.scratch[:wantBytes])
		gotFrames := gotBytes / frameBytes

		if sh.channels == 2 {
			for i := range gotFrames {
				off := i * 8
				dstL[i] = math.Float32frombits(binary.LittleEndian.Uint32(sh.scratch[off:]))
				dstR[i] = math.Float32frombits(binary.LittleEndian.Uint32(sh.scratch[off+4:]))
			}
		} else {
			for i := range gotFrames {
				s := math.Float32frombits(binary.LittleEndian.Uint32(sh.scratch[i*4:]))
				dstL[i] = s
				dstR[i] = s
			}
		}

		if sh.ring.Free() >= sh.ring.Cap()/2 {
			sh.signalWake()
		}

		if gotFrames < len(dstL) && !sh.live && sh.eof.Load() && sh.ring.Len() == 0 {
			return gotFrames, true
		}
		return e.finishStreamBlock(sh, dstL, dstR, gotFrames, len(dstL))
	}

	// Compact already-consumed staged frames while keeping 1 history sample for Hermite y0.
	if idx := int(sh.bufPos); idx > 1 {
		keepFrom := min(idx-1, sh.bufLen)
		rem := sh.bufLen - keepFrom
		copy(sh.bufL[:rem], sh.bufL[keepFrom:sh.bufLen])
		if sh.channels == 2 {
			copy(sh.bufR[:rem], sh.bufR[keepFrom:sh.bufLen])
		}
		sh.bufLen = rem
		sh.bufPos -= float64(keepFrom)
	}

	// Refill planar staging buffers from the lock-free stream ring.
	scratchFrames := len(sh.scratch) / frameBytes
	for space := len(sh.bufL) - sh.bufLen; space > 0 && scratchFrames > 0; {
		wantFrames := min(space, scratchFrames)
		gotBytes := sh.ring.ReadBytes(sh.scratch[:wantFrames*frameBytes])
		gotFrames := gotBytes / frameBytes
		if gotFrames == 0 {
			break
		}
		base := sh.bufLen
		if sh.channels == 2 {
			for i := range gotFrames {
				off := i * 8
				sh.bufL[base+i] = math.Float32frombits(binary.LittleEndian.Uint32(sh.scratch[off:]))
				sh.bufR[base+i] = math.Float32frombits(binary.LittleEndian.Uint32(sh.scratch[off+4:]))
			}
		} else {
			for i := range gotFrames {
				sh.bufL[base+i] = math.Float32frombits(binary.LittleEndian.Uint32(sh.scratch[i*4:]))
			}
		}
		sh.bufLen += gotFrames
		space -= gotFrames
	}

	if sh.ring.Free() >= sh.ring.Cap()/2 {
		sh.signalWake()
	}

	atEOF := !sh.live && sh.eof.Load() && sh.ring.Len() == 0
	if atEOF {
		if sh.bufLen == 0 || sh.bufPos >= float64(sh.bufLen) {
			return 0, true
		}
		var written int
		var nextPos float64
		var done bool
		if sh.channels == 2 {
			written, nextPos, done = pcm.ResampleStereo(dstL, dstR, sh.bufL[:sh.bufLen], sh.bufR[:sh.bufLen], sh.bufPos, v.baseRatio, &v.pitch, pcm.LoopPoints{})
		} else {
			written, nextPos, done = pcm.ResampleMono(dstL, sh.bufL[:sh.bufLen], sh.bufPos, v.baseRatio, &v.pitch, pcm.LoopPoints{})
			copy(dstR[:written], dstL[:written])
		}
		sh.bufPos = nextPos
		return written, done
	}

	// Mid-stream: require 2 lookahead frames (i+1, i+2) for seamless 4-point Hermite.
	n := len(dstL)
	pos := sh.bufPos
	bufLen := sh.bufLen
	baseRatio := v.baseRatio
	stereo := sh.channels == 2
	for f := range n {
		i := int(pos)
		if i+2 >= bufLen {
			sh.bufPos = pos
			return e.finishStreamBlock(sh, dstL, dstR, f, n)
		}
		t := float32(pos - float64(i))
		i0 := i - 1
		if i0 < 0 {
			i0 = 0
		}
		dstL[f] = pcm.Hermite4(sh.bufL[i0], sh.bufL[i], sh.bufL[i+1], sh.bufL[i+2], t)
		if stereo {
			dstR[f] = pcm.Hermite4(sh.bufR[i0], sh.bufR[i], sh.bufR[i+1], sh.bufR[i+2], t)
		} else {
			dstR[f] = dstL[f]
		}
		p := float64(v.pitch.Next())
		if p < 1e-4 {
			p = 1e-4
		}
		pos += baseRatio * p
	}
	sh.bufPos = pos
	return e.finishStreamBlock(sh, dstL, dstR, n, n)
}

// finishStreamBlock applies 4 ms anti-click fade-out on stream underrun and
// 4 ms fade-in when data resumes, incrementing streamStarves on underrun.
func (e *Engine) finishStreamBlock(sh *streamHandle, dstL, dstR []float32, got, n int) (int, bool) {
	if got > 0 {
		if sh.inUnderrun {
			sh.inUnderrun = false
			sh.fadeOutRem = 0
			sh.fadeInRem = sh.fadeFrames
		}
		if sh.fadeInRem > 0 {
			fadeTotal := float32(sh.fadeFrames)
			for i := 0; i < got && sh.fadeInRem > 0; i++ {
				done := fadeTotal - float32(sh.fadeInRem) + 1
				g := done / fadeTotal
				dstL[i] *= g
				dstR[i] *= g
				sh.fadeInRem--
			}
		}
		sh.lastL = dstL[got-1]
		sh.lastR = dstR[got-1]
		if got >= n {
			return got, false
		}
		e.streamStarves.Add(1)
		sh.inUnderrun = true
		sh.fadeInRem = 0
		if sh.lastL != 0 || sh.lastR != 0 {
			sh.fadeOutRem = sh.fadeFrames
		} else {
			sh.fadeOutRem = 0
		}
		written := got
		fadeTotal := float32(sh.fadeFrames)
		for written < n && sh.fadeOutRem > 0 {
			sh.fadeOutRem--
			g := float32(sh.fadeOutRem) / fadeTotal
			dstL[written] = sh.lastL * g
			dstR[written] = sh.lastR * g
			written++
		}
		if sh.fadeOutRem == 0 {
			sh.lastL = 0
			sh.lastR = 0
		}
		return written, false
	}

	e.streamStarves.Add(1)
	if !sh.inUnderrun {
		sh.inUnderrun = true
		sh.fadeInRem = 0
		if sh.lastL != 0 || sh.lastR != 0 {
			sh.fadeOutRem = sh.fadeFrames
		} else {
			sh.fadeOutRem = 0
		}
	}
	if sh.fadeOutRem == 0 {
		return 0, false
	}
	written := 0
	fadeTotal := float32(sh.fadeFrames)
	for written < n && sh.fadeOutRem > 0 {
		sh.fadeOutRem--
		g := float32(sh.fadeOutRem) / fadeTotal
		dstL[written] = sh.lastL * g
		dstR[written] = sh.lastR * g
		written++
	}
	if sh.fadeOutRem == 0 {
		sh.lastL = 0
		sh.lastR = 0
	}
	return written, false
}

func addPlanar(dstL, dstR, srcL, srcR []float32) {
	for i := range dstL {
		dstL[i] += srcL[i]
		dstR[i] += srcR[i]
	}
}

func applyPlanarGainRamp(bufL, bufR []float32, r *pcm.GainRamp) {
	if !r.Active() {
		g := float32(r.Target())
		if g == 1 {
			return
		}
		if g == 0 {
			clear(bufL)
			clear(bufR)
			return
		}
		for i := range bufL {
			bufL[i] *= g
			bufR[i] *= g
		}
		return
	}
	for i := range bufL {
		g := r.Next()
		bufL[i] *= g
		bufR[i] *= g
	}
}

func accumulatePlanarRamp(dstL, dstR, srcL, srcR []float32, r *pcm.GainRamp) {
	if !r.Active() {
		g := float32(r.Target())
		if g == 0 {
			return
		}
		if g == 1 {
			addPlanar(dstL, dstR, srcL, srcR)
			return
		}
		for i := range dstL {
			dstL[i] += srcL[i] * g
			dstR[i] += srcR[i] * g
		}
		return
	}
	for i := range dstL {
		g := r.Next()
		dstL[i] += srcL[i] * g
		dstR[i] += srcR[i] * g
	}
}

func computePlanarMetrics(bufL, bufR []float32) (peakL, peakR, rms float32) {
	n := len(bufL)
	if n == 0 {
		return 0, 0, 0
	}
	var sumSq float64
	for i := range n {
		l := bufL[i]
		r := bufR[i]
		aL := l
		if aL < 0 {
			aL = -aL
		}
		if aL > peakL {
			peakL = aL
		}
		aR := r
		if aR < 0 {
			aR = -aR
		}
		if aR > peakR {
			peakR = aR
		}
		sumSq += float64(l)*float64(l) + float64(r)*float64(r)
	}
	rms = float32(math.Sqrt(sumSq / float64(2*n)))
	return peakL, peakR, rms
}
