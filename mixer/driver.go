// Package mixer implements a playback-only game sound and music mixer built on
// top of [github.com/banditmoscow1337/moho], supporting voice priority, protected sounds, asynchronous
// streaming, 8/16/24/32-bit float PCM conversion, and optional slog diagnostics.
package mixer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/pcm"
)

const (
	soundOutputRate  = 48000
	soundChunk       = 65536
	soundStreamAhead = soundChunk * 4
)

// VoiceID identifies a particular playback, even after its voice slot is reused.
// Zero means that a sound was declined because all eligible voices had higher priority.
type VoiceID uint64

// PCMFormat is an alias for [pcm.Format] preserved for backward compatibility.
type PCMFormat = pcm.Format

// Sound is a static PCM sound or a stream that supplies PCM through PCMOpener.
// Keep its fields and the PCM bytes unchanged while using it with a Driver.
// Distinct static sounds must have distinct names: preloaded data is cached by Name.
type Sound struct {
	Name       string
	Category   string
	Format     PCMFormat
	PCM        []byte
	Streaming  bool
	Protected  bool
	BaseVolume float64
	PCMOpener  func() (io.ReadCloser, error)
}

// OpenPCM opens a new reader at the beginning of a streaming sound.
func (s *Sound) OpenPCM() (io.ReadCloser, error) {
	if s == nil || s.PCMOpener == nil {
		return nil, errors.New("streaming sound has no PCM opener")
	}
	reader, err := s.PCMOpener()
	if err == nil && reader == nil {
		return nil, errors.New("PCM opener returned a nil reader")
	}
	return reader, err
}

type soundVoice struct {
	id, started                                   VoiceID
	name, category                                string
	priority, baseVolume, pan                     float64
	gain, panL, panR                              pcm.GainRamp
	sound                                         *Sound
	format                                        PCMFormat
	width                                         int
	pcm                                           []byte
	streamWake                                    chan struct{}
	streamStop                                    chan struct{}
	streaming, streamEOF, loop, protected, duringPause, done bool
	pos                                           float64 // source frames, including the fractional resampling position
}

// Driver plays game sounds and music on moho's native playback device.
// Call Update regularly (for example once per game tick) to release naturally
// completed voices and report stream errors. Streaming I/O runs on workers;
// neither Update nor the device callback reads files.
type Driver struct {
	controlMu             sync.Mutex // serializes public operations
	mu                    sync.Mutex // protects the voices from the device callback
	backend               moho.Backend
	device                moho.Device
	voices                []soundVoice
	cache                 map[string]cachedPCM
	master                pcm.GainRamp
	categoryGains         map[string]*pcm.GainRamp
	softClip              bool
	serial                VoiceID
	paused                bool
	closed                bool
	pendingErr            error
	workers               sync.WaitGroup
	streamStarves         atomic.Uint64
	mixerCallbacks        atomic.Uint64
	nonzeroMixerCallbacks atomic.Uint64
	logger                *slog.Logger
	reportInterval        time.Duration
	nextReport            time.Time           // accessed under controlMu
	lastReport            PlaybackDiagnostics // accessed under controlMu
}

// PlaybackDiagnostics reports cumulative mixer and native backend playback
// counters for the lifetime of a [Driver], including stream starvation,
// output FIFO underruns, and hardware reconnects.
type PlaybackDiagnostics struct {
	StreamStarves         uint64
	MixerCallbacks        uint64
	NonzeroMixerCallbacks uint64
	NativeCallbacks       uint64
	NativeUnderruns       uint64
	NativeMissingFrames   uint64
	NativeReconnects      uint64
	NativeOpenFailures    uint64
	LastReconnectError    string
}

// Diagnostics returns a snapshot of cumulative mixer and native backend
// counters. Calling Diagnostics on a nil Driver returns a zero value.
func (d *Driver) Diagnostics() PlaybackDiagnostics {
	if d == nil {
		return PlaybackDiagnostics{}
	}
	stats := PlaybackDiagnostics{
		StreamStarves:         d.streamStarves.Load(),
		MixerCallbacks:        d.mixerCallbacks.Load(),
		NonzeroMixerCallbacks: d.nonzeroMixerCallbacks.Load(),
	}
	if output, ok := d.backend.(moho.OutputStatsProvider); ok {
		stats.NativeCallbacks, stats.NativeUnderruns, stats.NativeMissingFrames = output.OutputStats()
	}
	if device, ok := d.device.(moho.ReconnectStatsProvider); ok {
		stats.NativeReconnects, stats.NativeOpenFailures, stats.LastReconnectError = device.ReconnectStats()
	}
	return stats
}

type cachedPCM struct {
	format PCMFormat
	data   []byte
}

const (
	defaultPeriodMillis uint32 = 10
	minPeriodMillis     uint32 = 5
	maxPeriodMillis     uint32 = 20
)

type driverConfig struct {
	appName        string
	streamName     string
	logger         *slog.Logger
	reportInterval time.Duration
	softClip       bool
	periodMillis   uint32
}

// Option configures a Driver created by New or NewWithBackend.
type Option func(*driverConfig)

// WithAppName sets the application name reported to OS audio servers.
func WithAppName(name string) Option {
	return func(c *driverConfig) { c.appName = name }
}

// WithStreamName sets the playback stream label reported to OS audio servers.
func WithStreamName(name string) Option {
	return func(c *driverConfig) { c.streamName = name }
}

// WithDiagnosticsLogger enables periodic structured diagnostics logging inside
// Update(). Passing a nil logger disables diagnostic logging.
func WithDiagnosticsLogger(logger *slog.Logger, interval time.Duration) Option {
	return func(c *driverConfig) {
		c.logger = logger
		c.reportInterval = interval
	}
}

// WithSoftClip enables smooth tanh soft-clipping above 0.95 on the final
// mixed output instead of hard clamping at [-1, 1].
func WithSoftClip(enabled bool) Option {
	return func(c *driverConfig) { c.softClip = enabled }
}

// WithPeriodMillis sets the target audio device period in milliseconds.
// Values are clamped to [5, 20] ms; the default is 10 ms.
func WithPeriodMillis(ms uint32) Option {
	return func(c *driverConfig) { c.periodMillis = ms }
}

// New opens a playback-only device with a bounded number of voices.
func New(maxVoices int, opts ...Option) (*Driver, error) {
	return NewWithBackend(maxVoices, moho.NewDefaultBackend(), opts...)
}

// NewWithBackend uses a caller-supplied backend. Driver takes ownership
// of it and closes it on Close or when device initialization fails.
func NewWithBackend(maxVoices int, backend moho.Backend, opts ...Option) (*Driver, error) {
	if maxVoices < 1 || maxVoices > 128 {
		return nil, errors.New("voice pool must be between 1 and 128")
	}
	if backend == nil {
		return nil, errors.New("audio backend is nil")
	}
	cfg := driverConfig{
		appName:        "moho",
		streamName:     "Audio playback",
		reportInterval: 3 * time.Second,
		periodMillis:   defaultPeriodMillis,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.reportInterval <= 0 {
		cfg.reportInterval = 3 * time.Second
	}
	if cfg.periodMillis < minPeriodMillis {
		cfg.periodMillis = minPeriodMillis
	} else if cfg.periodMillis > maxPeriodMillis {
		cfg.periodMillis = maxPeriodMillis
	}
	d := &Driver{
		backend: backend, voices: make([]soundVoice, maxVoices), cache: make(map[string]cachedPCM),
		master: pcm.NewGainRamp(1.0), categoryGains: make(map[string]*pcm.GainRamp), softClip: cfg.softClip,
		logger: cfg.logger, reportInterval: cfg.reportInterval, nextReport: time.Now().Add(cfg.reportInterval),
	}
	if err := backend.Init(); err != nil {
		_ = backend.Close()
		return nil, err
	}
	device, err := backend.Open(moho.DeviceConfig{
		SampleRate: soundOutputRate, Channels: 2, PeriodMillis: cfg.periodMillis, PlaybackOnly: true,
		AppName: cfg.appName, PlaybackStreamName: cfg.streamName,
	}, d.callback)
	if err != nil {
		_ = backend.Close()
		return nil, err
	}
	if device == nil {
		_ = backend.Close()
		return nil, errors.New("audio backend returned a nil device")
	}
	d.device = device
	if err := device.Start(); err != nil {
		_ = device.Close()
		_ = backend.Close()
		return nil, err
	}
	return d, nil
}

func (d *Driver) staticPCM(sound *Sound) ([]byte, error) {
	if cached, ok := d.cache[sound.Name]; ok {
		if cached.format != sound.Format {
			return nil, fmt.Errorf("sound %s: cached PCM format differs", sound.Name)
		}
		return cached.data, nil
	}
	width, err := sound.Format.FrameBytes()
	if err != nil {
		return nil, err
	}
	if len(sound.PCM) == 0 || len(sound.PCM)%width != 0 {
		return nil, fmt.Errorf("sound %s: invalid PCM buffer size", sound.Name)
	}
	pcm := append([]byte(nil), sound.PCM...)
	d.cache[sound.Name] = cachedPCM{format: sound.Format, data: pcm}
	return pcm, nil
}

// Preload validates and caches a static sound by name.
func (d *Driver) Preload(sound *Sound) error {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if d.closed || sound == nil || sound.Streaming {
		return errors.New("cannot preload closed driver or streaming sound")
	}
	_, err := d.staticPCM(sound)
	return err
}

// Unload removes a static sound from the preload cache. Currently playing
// voices retain their slice reference until they finish.
func (d *Driver) Unload(name string) {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if !d.closed && d.cache != nil {
		delete(d.cache, name)
	}
}

// Play starts a voice, or returns the existing voice for a looping sound name.
// A low-priority request may return ID zero and a nil error. Streaming sources
// open asynchronously; their I/O errors are returned by Update.
func (d *Driver) Play(sound *Sound, priority float64, loop bool) (VoiceID, error) {
	return d.play(sound, priority, loop, false)
}

// PlayDuringPause starts a sound while PauseAll is in effect.
func (d *Driver) PlayDuringPause(sound *Sound, priority float64, loop bool) (VoiceID, error) {
	return d.play(sound, priority, loop, true)
}

func (d *Driver) play(sound *Sound, priority float64, loop, duringPause bool) (VoiceID, error) {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if d.closed {
		return 0, errors.New("audio is closed")
	}
	if sound == nil || math.IsNaN(priority) || math.IsNaN(sound.BaseVolume) ||
		math.IsInf(sound.BaseVolume, 0) || sound.BaseVolume < 0 {
		return 0, errors.New("invalid sound or priority")
	}
	if sound.Streaming && sound.PCMOpener == nil {
		return 0, errors.New("streaming sound has no PCM opener")
	}
	width, err := sound.Format.FrameBytes()
	if err != nil {
		return 0, err
	}
	if loop {
		d.mu.Lock()
		for i := range d.voices {
			v := &d.voices[i]
			if v.id != 0 && v.name == sound.Name && v.loop {
				if duringPause && d.paused {
					v.duringPause = true
				}
				id := v.id
				d.mu.Unlock()
				return id, nil
			}
		}
		d.mu.Unlock()
	}
	if err := d.updateLocked(); err != nil {
		return 0, err
	}
	d.mu.Lock()
	slot := -1
	for i := range d.voices {
		if d.voices[i].id == 0 {
			slot = i
			break
		}
	}
	if slot < 0 {
		for i := range d.voices {
			v := &d.voices[i]
			if v.protected || (v.loop && v.category == "music") {
				continue
			}
			if slot < 0 || v.priority < d.voices[slot].priority ||
				(v.priority == d.voices[slot].priority && v.started < d.voices[slot].started) {
				slot = i
			}
		}
		if slot < 0 || priority < d.voices[slot].priority {
			d.mu.Unlock()
			return 0, nil
		}
	}
	d.mu.Unlock()
	d.releaseLocked(&d.voices[slot])
	var pcmData []byte
	if !sound.Streaming {
		pcmData, err = d.staticPCM(sound)
		if err != nil {
			return 0, err
		}
	} else {
		pcmData = make([]byte, 0, soundStreamAhead+soundChunk)
	}
	d.serial++
	if d.serial == 0 {
		d.serial++
	}
	v := &d.voices[slot]
	var wake, stop chan struct{}
	if sound.Streaming {
		wake, stop = make(chan struct{}, 1), make(chan struct{})
	}
	d.mu.Lock()
	*v = soundVoice{
		id: d.serial, started: d.serial, name: sound.Name, category: sound.Category,
		priority: priority, baseVolume: sound.BaseVolume, gain: pcm.NewGainRamp(1.0),
		panL: pcm.NewGainRamp(1.0), panR: pcm.NewGainRamp(1.0), sound: sound, format: sound.Format, width: width,
		pcm: pcmData, streamWake: wake, streamStop: stop, streaming: sound.Streaming,
		loop: loop, protected: sound.Protected, duringPause: duringPause && d.paused,
	}
	d.mu.Unlock()
	if sound.Streaming {
		d.workers.Add(1)
		go d.feedStream(v, d.serial, sound, width, loop, wake, stop)
	}
	return d.serial, nil
}

// feedStream owns the reader and decodes ahead without holding either driver
// mutex during I/O. A reused voice slot is identified by its unique ID.
func (d *Driver) feedStream(v *soundVoice, id VoiceID, sound *Sound, width int, loop bool, wake, stop <-chan struct{}) {
	defer d.workers.Done()
	var stream io.ReadCloser
	var streamErr error
	defer func() {
		if stream != nil {
			streamErr = errors.Join(streamErr, stream.Close())
		}
		if streamErr != nil {
			d.mu.Lock()
			if v.id == id {
				if d.pendingErr == nil {
					d.pendingErr = streamErr
				}
				v.done = true
			}
			d.mu.Unlock()
		}
	}()

	bytesSinceOpen := 0
	data := make([]byte, soundChunk)
	for {
		d.mu.Lock()
		active := v.id == id && v.streaming && !v.done
		queued := len(v.pcm)
		d.mu.Unlock()
		if !active {
			return
		}
		if queued >= soundStreamAhead {
			select {
			case <-wake:
			case <-stop:
				return
			}
			continue
		}
		select {
		case <-stop:
			return
		default:
		}
		if stream == nil {
			var err error
			stream, err = sound.OpenPCM()
			if err != nil {
				streamErr = err
				return
			}
			bytesSinceOpen = 0
		}
		n, err := io.ReadFull(stream, data)
		if n%width != 0 {
			streamErr = fmt.Errorf("sound %s: incomplete PCM frame", sound.Name)
			return
		}
		if n > 0 {
			d.mu.Lock()
			if v.id != id || !v.streaming || v.done {
				d.mu.Unlock()
				return
			}
			v.pcm = append(v.pcm, data[:n]...)
			d.mu.Unlock()
			bytesSinceOpen += n
		}
		if err == nil {
			continue
		}
		if err != io.EOF && err != io.ErrUnexpectedEOF {
			streamErr = fmt.Errorf("sound %s: read PCM: %w", sound.Name, err)
			return
		}
		if !loop {
			d.mu.Lock()
			if v.id == id {
				v.streamEOF = true
				if len(v.pcm) == 0 {
					v.done = true
					streamErr = fmt.Errorf("sound %s: empty PCM stream", sound.Name)
				}
			}
			d.mu.Unlock()
			return
		}
		if bytesSinceOpen == 0 {
			streamErr = fmt.Errorf("sound %s: empty PCM stream", sound.Name)
			return
		}
		// Once a tiny looping stream is fully buffered, use the static
		// playback path so its wrap does not depend on worker scheduling.
		d.mu.Lock()
		smallLoop := v.id == id && bytesSinceOpen <= soundChunk &&
			len(v.pcm) == bytesSinceOpen && v.pos == 0
		if smallLoop {
			v.streaming = false
		}
		d.mu.Unlock()
		if smallLoop {
			return
		}
		if streamErr = stream.Close(); streamErr != nil {
			stream = nil
			return
		}
		stream = nil
	}
}

// Update reclaims completed voices and reports asynchronous stream errors.
// When configured via WithDiagnosticsLogger, it logs periodic dropout deltas.
func (d *Driver) Update() error {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	err := d.updateLocked()
	if d.logger != nil && time.Now().After(d.nextReport) {
		stats := d.Diagnostics()
		reason := ""
		if stats.NativeReconnects > d.lastReport.NativeReconnects {
			reason = stats.LastReconnectError
		}
		d.logger.Info("moho audio diagnostics",
			"mixer_calls", stats.MixerCallbacks-d.lastReport.MixerCallbacks,
			"mixed_nonzero", stats.NonzeroMixerCallbacks-d.lastReport.NonzeroMixerCallbacks,
			"native_callbacks", stats.NativeCallbacks-d.lastReport.NativeCallbacks,
			"stream_starves", stats.StreamStarves-d.lastReport.StreamStarves,
			"fifo_underruns", stats.NativeUnderruns-d.lastReport.NativeUnderruns,
			"fifo_missing_frames", stats.NativeMissingFrames-d.lastReport.NativeMissingFrames,
			"reconnects", stats.NativeReconnects-d.lastReport.NativeReconnects,
			"reopen_failures", stats.NativeOpenFailures-d.lastReport.NativeOpenFailures,
			"reconnect_reason", reason,
		)
		d.lastReport = stats
		d.nextReport = time.Now().Add(d.reportInterval)
	}
	return err
}

func (d *Driver) updateLocked() error {
	if d.closed {
		return nil
	}
	d.mu.Lock()
	pendingErr := d.pendingErr
	d.pendingErr = nil
	d.mu.Unlock()
	for i := range d.voices {
		v := &d.voices[i]
		d.mu.Lock()
		done := v.done
		d.mu.Unlock()
		if done {
			d.releaseLocked(v)
		}
	}
	return pendingErr
}

func (d *Driver) releaseLocked(v *soundVoice) {
	d.mu.Lock()
	stop := v.streamStop
	*v = soundVoice{}
	d.mu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// StopVoice stops a single playback; unknown IDs have no effect.
func (d *Driver) StopVoice(id VoiceID) {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if d.closed || id == 0 {
		return
	}
	for i := range d.voices {
		if d.voices[i].id == id {
			d.releaseLocked(&d.voices[i])
			return
		}
	}
}

// StopSound stops all voices with the given sound name.
func (d *Driver) StopSound(name string) {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if d.closed {
		return
	}
	for i := range d.voices {
		if d.voices[i].id != 0 && d.voices[i].name == name {
			d.releaseLocked(&d.voices[i])
		}
	}
}

// StopAll stops every active voice.
func (d *Driver) StopAll() {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if d.closed {
		return
	}
	for i := range d.voices {
		d.releaseLocked(&d.voices[i])
	}
}

// PauseAll suspends existing voices and starts made by Play.
func (d *Driver) PauseAll() {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.paused {
		return
	}
	d.paused = true
	for i := range d.voices {
		d.voices[i].duringPause = false
	}
}

// ResumeAll resumes voices suspended by PauseAll.
func (d *Driver) ResumeAll() {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	d.mu.Lock()
	d.paused = false
	d.mu.Unlock()
}

// SetMasterGain sets the gain of every voice immediately, from silence at 0 to
// full at 1. Use [pcm.DBToGain] to convert from decibels.
func (d *Driver) SetMasterGain(gain float64) error {
	return d.RampMasterGain(gain, 0)
}

// RampMasterGain smoothly ramps the master gain to gain (in [0, 1]) over
// duration to prevent audible clicks. If duration <= 0, the gain changes immediately.
func (d *Driver) RampMasterGain(gain float64, duration time.Duration) error {
	if gain < 0 || gain > 1 || math.IsNaN(gain) {
		return errors.New("audio gain must be in [0,1]")
	}
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	d.mu.Lock()
	d.master.SetTargetDuration(gain, duration, soundOutputRate)
	d.mu.Unlock()
	return nil
}

// MasterGain returns the current target master gain.
func (d *Driver) MasterGain() float64 {
	d.mu.Lock()
	g := d.master.Target()
	d.mu.Unlock()
	return g
}

// SetVoiceGain sets the linear gain multiplier for a single active voice
// immediately (1.0 = unity, >= 0).
func (d *Driver) SetVoiceGain(id VoiceID, gain float64) error {
	return d.RampVoiceGain(id, gain, 0)
}

// RampVoiceGain smoothly ramps the linear gain multiplier for a single active
// voice over duration. If duration <= 0, the gain changes immediately.
func (d *Driver) RampVoiceGain(id VoiceID, gain float64, duration time.Duration) error {
	if !pcm.ValidGain(gain) {
		return errors.New("voice gain must be finite and >= 0")
	}
	if id == 0 {
		return errors.New("voice not found")
	}
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("audio is closed")
	}
	for i := range d.voices {
		if d.voices[i].id == id && !d.voices[i].done {
			d.voices[i].gain.SetTargetDuration(gain, duration, soundOutputRate)
			return nil
		}
	}
	return errors.New("voice not found")
}

// VoiceGain returns the current target linear gain for an active voice.
func (d *Driver) VoiceGain(id VoiceID) (float64, bool) {
	if id == 0 {
		return 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.voices {
		if d.voices[i].id == id && !d.voices[i].done {
			return d.voices[i].gain.Target(), true
		}
	}
	return 0, false
}

// SetVoicePan sets the stereo balance/pan for a single active voice immediately
// in [-1, 1] (-1 = full left, 0 = center unity, +1 = full right).
func (d *Driver) SetVoicePan(id VoiceID, pan float64) error {
	return d.RampVoicePan(id, pan, 0)
}

// RampVoicePan smoothly ramps the stereo balance/pan for a single active voice
// to pan (in [-1, 1]) over duration to avoid audible clicks.
func (d *Driver) RampVoicePan(id VoiceID, pan float64, duration time.Duration) error {
	if !pcm.ValidPan(pan) {
		return errors.New("voice pan must be in [-1,1]")
	}
	if id == 0 {
		return errors.New("voice not found")
	}
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("audio is closed")
	}
	left, right := pcm.BalanceGains(pan)
	for i := range d.voices {
		if d.voices[i].id == id && !d.voices[i].done {
			d.voices[i].pan = pan
			d.voices[i].panL.SetTargetDuration(float64(left), duration, soundOutputRate)
			d.voices[i].panR.SetTargetDuration(float64(right), duration, soundOutputRate)
			return nil
		}
	}
	return errors.New("voice not found")
}

// VoicePan returns the current target stereo pan in [-1, 1] for an active voice.
func (d *Driver) VoicePan(id VoiceID) (float64, bool) {
	if id == 0 {
		return 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.voices {
		if d.voices[i].id == id && !d.voices[i].done {
			return d.voices[i].pan, true
		}
	}
	return 0, false
}

// SetCategoryGain sets the linear gain multiplier for all voices with the given
// Sound.Category immediately (1.0 = unity, >= 0).
func (d *Driver) SetCategoryGain(category string, gain float64) error {
	return d.RampCategoryGain(category, gain, 0)
}

// RampCategoryGain smoothly ramps the linear gain multiplier for all voices
// with the given Sound.Category over duration.
func (d *Driver) RampCategoryGain(category string, gain float64, duration time.Duration) error {
	if !pcm.ValidGain(gain) {
		return errors.New("category gain must be finite and >= 0")
	}
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("audio is closed")
	}
	r, ok := d.categoryGains[category]
	if !ok {
		ramp := pcm.NewGainRamp(1.0)
		r = &ramp
		d.categoryGains[category] = r
	}
	r.SetTargetDuration(gain, duration, soundOutputRate)
	return nil
}

// CategoryGain returns the current target linear gain for a category (1.0 if unset).
func (d *Driver) CategoryGain(category string) float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r, ok := d.categoryGains[category]; ok {
		return r.Target()
	}
	return 1.0
}

// Close stops playback, closes streams and releases the native backend.
func (d *Driver) Close() error {
	if d == nil {
		return nil
	}
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	if d.closed {
		return nil
	}
	// Stop waits for the final callback before closing the streams.
	var result error
	if d.device != nil {
		result = errors.Join(result, d.device.Stop(), d.device.Close())
	}
	for i := range d.voices {
		d.releaseLocked(&d.voices[i])
	}
	d.workers.Wait()
	if d.backend != nil {
		result = errors.Join(result, d.backend.Close())
	}
	d.mu.Lock()
	d.closed = true
	d.cache = nil
	result = errors.Join(result, d.pendingErr)
	d.mu.Unlock()
	return result
}

// callback mixes directly into the backend's little-endian float32 output.
// It holds no stream I/O or user callback and allocates no per-frame storage.
func (d *Driver) callback(output, _ []byte, frameCount uint32) {
	d.mixerCallbacks.Add(1)
	clear(output)
	frames := min(len(output)/8, int(frameCount))
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	for vi := range d.voices {
		v := &d.voices[vi]
		if v.id == 0 || v.done || d.paused && !v.duringPause {
			continue
		}
		catRamp := d.categoryGains[v.category]
		ramping := v.gain.Active() || v.panL.Active() || v.panR.Active() || (catRamp != nil && catRamp.Active())
		var constGainL, constGainR float32
		if !ramping {
			cg := 1.0
			if catRamp != nil {
				cg = catRamp.Target()
			}
			base := v.gain.Target() * cg * v.baseVolume
			constGainL = float32(base * v.panL.Target())
			constGainR = float32(base * v.panR.Target())
		}
		for frame := 0; frame < frames; frame++ {
			left, right, ok := v.nextFrame()
			if !ok {
				if v.streaming && !v.streamEOF {
					d.streamStarves.Add(1)
				}
				break
			}
			gainL, gainR := constGainL, constGainR
			if ramping {
				vg := v.gain.Next()
				pl := v.panL.Next()
				pr := v.panR.Next()
				cg := float32(1)
				if catRamp != nil {
					cg = catRamp.At(frame)
				}
				base := vg * cg * float32(v.baseVolume)
				gainL = base * pl
				gainR = base * pr
			}
			i := frame * 8
			left = math.Float32frombits(binary.LittleEndian.Uint32(output[i:])) + left*gainL
			right = math.Float32frombits(binary.LittleEndian.Uint32(output[i+4:])) + right*gainR
			binary.LittleEndian.PutUint32(output[i:], math.Float32bits(left))
			binary.LittleEndian.PutUint32(output[i+4:], math.Float32bits(right))
		}
		if v.streaming {
			drop := min(int(v.pos), len(v.pcm)/v.width)
			if drop > 0 {
				dropBytes := drop * v.width
				rem := copy(v.pcm, v.pcm[dropBytes:])
				v.pcm = v.pcm[:rem]
				v.pos -= float64(drop)
			}
			if v.streamEOF && len(v.pcm) == 0 {
				v.done = true
			} else if len(v.pcm) < soundStreamAhead {
				select {
				case v.streamWake <- struct{}{}:
				default:
				}
			}
		}
	}
	for _, cr := range d.categoryGains {
		cr.Advance(frames)
	}
	mixed := output[:frames*8]
	d.master.ApplyBytesLE(mixed, 2)
	var nonzero bool
	if d.softClip {
		nonzero = pcm.SoftClipBytesLE(mixed)
	} else {
		nonzero = pcm.ClampBytesLE(mixed)
	}
	if nonzero {
		d.nonzeroMixerCallbacks.Add(1)
	}
}

func (v *soundVoice) nextFrame() (float32, float32, bool) {
	frames := len(v.pcm) / v.width
	if frames == 0 {
		if v.streamEOF {
			v.done = true
		}
		return 0, 0, false
	}
	if v.format.SampleRate == soundOutputRate {
		index := int(v.pos)
		if index >= frames {
			if v.loop && !v.streaming {
				index %= frames
			} else {
				if !v.streaming || v.streamEOF {
					v.done = true
				}
				return 0, 0, false
			}
		}
		left, right := v.sample(index)
		v.pos = float64(index + 1)
		return left, right, true
	}
	if v.loop && !v.streaming && v.pos >= float64(frames) {
		v.pos = math.Mod(v.pos, float64(frames))
	}
	if v.pos >= float64(frames) {
		if !v.streaming || v.streamEOF {
			v.done = true
		}
		return 0, 0, false
	}
	index := int(v.pos)
	next := index + 1
	if next >= frames {
		if v.loop && !v.streaming {
			next = 0
		} else {
			next = index
		}
	}
	l0, r0 := v.sample(index)
	l1, r1 := v.sample(next)
	frac := float32(v.pos - float64(index))
	v.pos += float64(v.format.SampleRate) / soundOutputRate
	return l0 + (l1-l0)*frac, r0 + (r1-r0)*frac, true
}

func decodeSample(data []byte, i, bits int) float32 {
	switch bits {
	case 8:
		return (float32(data[i]) - 128) / 128
	case 16:
		return float32(int16(binary.LittleEndian.Uint16(data[i:]))) / 32768
	case 24:
		v := int32(data[i]) | int32(data[i+1])<<8 | int32(int8(data[i+2]))<<16
		return float32(v) / 8388608
	case 32:
		return pcm.ClampSample(math.Float32frombits(binary.LittleEndian.Uint32(data[i:])))
	default:
		return 0
	}
}

func (v *soundVoice) sample(frame int) (float32, float32) {
	index := frame * v.width
	bits := v.format.BitsPerSample
	left := decodeSample(v.pcm, index, bits)
	if v.format.Channels == 1 {
		return left, left
	}
	return left, decodeSample(v.pcm, index+bits/8, bits)
}
