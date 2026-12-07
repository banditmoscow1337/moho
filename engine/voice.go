package engine

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync/atomic"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/pcm"
)

// VoiceID uniquely identifies a playing voice even after its pool slot is reused.
type VoiceID uint64

const (
	// MaxITDSamples is the maximum per-ear interaural time delay (~1 ms @ 48 kHz).
	MaxITDSamples = 48
	itdBufSize    = 64 // power of two >= MaxITDSamples + 2
	itdBufMask    = itdBufSize - 1

	// LowPassBypassHz is the cutoff threshold at or above which the per-voice
	// low-pass SVF is bypassed for zero CPU overhead.
	LowPassBypassHz = 19500.0
	// HighPassBypassHz is the cutoff threshold at or below which the per-voice
	// high-pass SVF is bypassed.
	HighPassBypassHz = 20.0

	stealFadeMillis    = 5.0
	underrunFadeMillis = 4.0
	streamRingFrames   = 8192 // ~170 ms @ 48 kHz per streaming voice
)

// SoundBuffer holds pre-decoded planar float32 PCM data for zero-allocation
// playback on the audio thread.
type SoundBuffer struct {
	Name       string
	SampleRate int
	Left       []float32
	Right      []float32 // Nil for mono buffers.
	Loop       pcm.LoopPoints
}

// Frames returns the number of PCM frames in the buffer.
func (s *SoundBuffer) Frames() int {
	if s == nil {
		return 0
	}
	if len(s.Right) > 0 {
		return min(len(s.Left), len(s.Right))
	}
	return len(s.Left)
}

// IsStereo reports whether the buffer carries separate left and right channels.
func (s *SoundBuffer) IsStereo() bool {
	return s != nil && len(s.Right) > 0
}

// NewSoundBufferFromPCM converts raw interleaved little-endian 8/16/24/32-bit
// PCM bytes described by format into a planar float32 [SoundBuffer].
func NewSoundBufferFromPCM(name string, format pcm.Format, data []byte) (*SoundBuffer, error) {
	frameBytes, err := format.FrameBytes()
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%frameBytes != 0 {
		return nil, errors.New("engine: invalid PCM buffer length")
	}
	frames := len(data) / frameBytes
	bytesPerSample := format.BitsPerSample / 8

	left := make([]float32, frames)
	var right []float32
	if format.Channels == 2 {
		right = make([]float32, frames)
	}

	for f := range frames {
		off := f * frameBytes
		left[f] = decodeSampleBytes(data, off, format.BitsPerSample)
		if format.Channels == 2 {
			right[f] = decodeSampleBytes(data, off+bytesPerSample, format.BitsPerSample)
		}
	}

	return &SoundBuffer{
		Name:       name,
		SampleRate: format.SampleRate,
		Left:       left,
		Right:      right,
	}, nil
}

func decodeSampleBytes(buf []byte, off, bits int) float32 {
	switch bits {
	case 8:
		return (float32(buf[off]) - 128.0) / 128.0
	case 16:
		v := int16(binary.LittleEndian.Uint16(buf[off:]))
		return float32(v) / 32768.0
	case 24:
		v := int32(buf[off]) | int32(buf[off+1])<<8 | int32(int8(buf[off+2]))<<16
		return float32(v) / 8388608.0
	case 32:
		return math.Float32frombits(binary.LittleEndian.Uint32(buf[off:]))
	default:
		return 0
	}
}

// SendLevel configures one auxiliary send slot on a voice.
type SendLevel struct {
	Target   BusID
	Gain     float64
	PreFader bool
	Active   bool
}

// PlayParams configures a voice started via [Engine.Play] or [Engine.PlayStream].
type PlayParams struct {
	Bus              BusID
	Group            string
	Priority         float32
	Gain             float64
	Pitch            float64
	Pan              float64 // Stereo pan [-1..1] used when HasExplicitPan is false and PanL/PanR are 0.
	HasExplicitPan   bool    // Use PanL and PanR verbatim (even when both are 0, e.g. from spatial.Compute).
	PanL             float64 // Explicit left pan/ILD gain (overrides Pan when HasExplicitPan or > 0).
	PanR             float64 // Explicit right pan/ILD gain (overrides Pan when HasExplicitPan or > 0).
	LowPassCutoffHz  float64 // >= 19500 Hz bypasses per-voice LPF.
	HighPassCutoffHz float64 // <= 20 Hz bypasses per-voice HPF.
	ITDLeftSamples   float32 // 0..48 samples.
	ITDRightSamples  float32 // 0..48 samples.
	StartFrame       int // Initial PCM frame offset for static SoundBuffer playback.
	Loop             bool
	LoopStartFrame   int
	LoopEndFrame     int
	Protected        bool
	PlayDuringPause  bool
	Sends            [MaxAuxSends]SendLevel
}

// DefaultPlayParams returns sensible defaults for playing a voice at unity gain
// and pitch with filters bypassed.
func DefaultPlayParams() PlayParams {
	return PlayParams{
		Bus:              MasterBus,
		Gain:             1.0,
		Pitch:            1.0,
		LowPassCutoffHz:  20000.0,
		HighPassCutoffHz: 0.0,
	}
}

// VoiceParams carries live parameter updates applied via [Engine.SetVoiceParams].
type VoiceParams struct {
	HasGain     bool
	Gain        float64
	HasPitch    bool
	Pitch       float64
	HasPan      bool
	PanL        float64
	PanR        float64
	HasLowPass  bool
	LowPassHz   float64
	HasHighPass bool
	HighPassHz  float64
	HasITD      bool
	ITDLeft     float32
	ITDRight    float32
}

// itdDelay is an embedded, zero-allocation fractional stereo delay line
// supporting up to MaxITDSamples (~1 ms @ 48 kHz) per ear.
type itdDelay struct {
	bufL   [itdBufSize]float32
	bufR   [itdBufSize]float32
	w      int
	delL   float32
	delR   float32
	targL  float32
	targR  float32
	active bool
}

func (d *itdDelay) reset() {
	clear(d.bufL[:])
	clear(d.bufR[:])
	d.w = 0
	d.delL, d.delR = 0, 0
	d.targL, d.targR = 0, 0
	d.active = false
}

func (d *itdDelay) setTarget(leftSamples, rightSamples float32, immediate bool) {
	if leftSamples < 0 || leftSamples != leftSamples {
		leftSamples = 0
	} else if leftSamples > MaxITDSamples {
		leftSamples = MaxITDSamples
	}
	if rightSamples < 0 || rightSamples != rightSamples {
		rightSamples = 0
	} else if rightSamples > MaxITDSamples {
		rightSamples = MaxITDSamples
	}
	d.targL = leftSamples
	d.targR = rightSamples
	if immediate {
		d.delL = leftSamples
		d.delR = rightSamples
	}
	d.active = d.delL > 0 || d.delR > 0 || d.targL > 0 || d.targR > 0
}

func (d *itdDelay) process(left, right []float32) {
	if !d.active {
		return
	}
	w := d.w
	delL, delR := d.delL, d.delR
	targL, targR := d.targL, d.targR
	const slew = float32(0.05)

	for i := range left {
		if delL != targL {
			diff := targL - delL
			if diff > -1e-4 && diff < 1e-4 {
				delL = targL
			} else {
				delL += diff * slew
			}
		}
		if delR != targR {
			diff := targR - delR
			if diff > -1e-4 && diff < 1e-4 {
				delR = targR
			} else {
				delR += diff * slew
			}
		}

		d.bufL[w] = left[i]
		d.bufR[w] = right[i]

		if delL > 0 {
			dInt := int(delL)
			frac := delL - float32(dInt)
			idx0 := (w - dInt) & itdBufMask
			idx1 := (idx0 - 1) & itdBufMask
			left[i] = d.bufL[idx0]*(1-frac) + d.bufL[idx1]*frac
		}
		if delR > 0 {
			dInt := int(delR)
			frac := delR - float32(dInt)
			idx0 := (w - dInt) & itdBufMask
			idx1 := (idx0 - 1) & itdBufMask
			right[i] = d.bufR[idx0]*(1-frac) + d.bufR[idx1]*frac
		}

		w = (w + 1) & itdBufMask
	}

	d.w = w
	d.delL, d.delR = delL, delR
	if delL == 0 && delR == 0 && targL == 0 && targR == 0 {
		d.active = false
	}
}

// streamHandle bridges a background streaming worker goroutine and the
// real-time audio callback via lock-free moho.PCMRing (zero shared mutex).
type streamHandle struct {
	ring       *moho.PCMRing
	ownedRing  moho.PCMRing // backing storage for non-live streams
	live       bool
	channels   int
	sampleRate int
	eof        atomic.Bool
	wake       chan struct{}
	stop       chan struct{}
	stopped    atomic.Bool
	scratch    []byte    // audio-callback-only scratch buffer (pre-allocated)
	bufL       []float32 // audio-callback-only planar staging buffer for Hermite resampling
	bufR       []float32 // nil for mono streams
	bufLen     int
	bufPos     float64
	// Audio-callback-only underrun anti-click fade state.
	lastL      float32
	lastR      float32
	fadeFrames int
	fadeOutRem int
	fadeInRem  int
	inUnderrun bool
	err        atomic.Pointer[error]
}

func streamFadeFrames(outputRate int) int {
	f := int(math.Round(underrunFadeMillis * 0.001 * float64(outputRate)))
	if f < 1 {
		f = 1
	}
	return f
}

func newStreamHandle(sampleRate, channels, maxBlockFrames, outputRate int) *streamHandle {
	if channels != 2 {
		channels = 1
	}
	frameBytes := channels * 4 // decoded float32 PCM
	stageCap := max(maxBlockFrames*4, 4096) + 16
	var bufR []float32
	if channels == 2 {
		bufR = make([]float32, stageCap)
	}
	sh := &streamHandle{
		ownedRing:  moho.NewFramedPCMRing(streamRingFrames, frameBytes),
		channels:   channels,
		sampleRate: sampleRate,
		wake:       make(chan struct{}, 1),
		stop:       make(chan struct{}),
		scratch:    make([]byte, maxBlockFrames*frameBytes),
		bufL:       make([]float32, stageCap),
		bufR:       bufR,
		fadeFrames: streamFadeFrames(outputRate),
	}
	sh.ring = &sh.ownedRing
	return sh
}

func newLiveStreamHandle(sampleRate, channels, maxBlockFrames, outputRate int, ring *moho.PCMRing) *streamHandle {
	if channels != 2 {
		channels = 1
	}
	frameBytes := channels * 4
	stageCap := max(maxBlockFrames*4, 4096) + 16
	var bufR []float32
	if channels == 2 {
		bufR = make([]float32, stageCap)
	}
	return &streamHandle{
		ring:       ring,
		live:       true,
		channels:   channels,
		sampleRate: sampleRate,
		scratch:    make([]byte, maxBlockFrames*frameBytes),
		bufL:       make([]float32, stageCap),
		bufR:       bufR,
		fadeFrames: streamFadeFrames(outputRate),
	}
}

func (s *streamHandle) signalStop() {
	if s.stopped.CompareAndSwap(false, true) && s.stop != nil {
		close(s.stop)
	}
}

func (s *streamHandle) signalWake() {
	if s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// playVoicePayload is pre-allocated on the game thread and handed to the audio
// callback via cmdring.Command.Payload.
type playVoicePayload struct {
	buf             *SoundBuffer
	stream          *streamHandle
	groupID         uint32
	priority        float32
	gain            float64
	pitch           float64
	panL            float64
	panR            float64
	lpfHz           float64
	hpfHz           float64
	itdL            float32
	itdR            float32
	startFrame      int
	loop            pcm.LoopPoints
	protected       bool
	playDuringPause bool
	sends           [MaxAuxSends]SendLevel
}

// voiceSlot holds all audio-thread state for a single active or retiring voice.
type voiceSlot struct {
	id              VoiceID
	started         uint64
	active          bool
	stopping        bool
	paused          bool
	pauseGain       pcm.GainRamp
	bus             BusID
	groupID         uint32
	priority        float32
	protected       bool
	playDuringPause bool

	buf       *SoundBuffer
	stream    *streamHandle
	pos       float64
	baseRatio float64
	loop      pcm.LoopPoints

	gain pcm.GainRamp
	pitch pcm.GainRamp
	panL pcm.GainRamp
	panR pcm.GainRamp

	lpf   *dsp.SVF
	hpf   *dsp.SVF
	lpfHz float64
	hpfHz float64
	itd   itdDelay

	sends [MaxAuxSends]AuxSend
}

func newVoiceSlot(sampleRate int) voiceSlot {
	return voiceSlot{
		lpf:   dsp.NewSVF(sampleRate, dsp.LowPass, LowPassBypassHz, dsp.DefaultQ, 0),
		hpf:   dsp.NewSVF(sampleRate, dsp.HighPass, HighPassBypassHz, dsp.DefaultQ, 0),
		lpfHz: LowPassBypassHz,
		hpfHz: HighPassBypassHz,
	}
}

func (v *voiceSlot) clear() {
	v.id = 0
	v.started = 0
	v.active = false
	v.stopping = false
	v.paused = false
	v.pauseGain = pcm.NewGainRamp(1.0)
	v.bus = MasterBus
	v.groupID = 0
	v.priority = 0
	v.protected = false
	v.playDuringPause = false
	v.buf = nil
	v.stream = nil
	v.pos = 0
	v.baseRatio = 1.0
	v.loop = pcm.LoopPoints{}
	v.lpfHz = LowPassBypassHz
	v.hpfHz = HighPassBypassHz
	v.itd.reset()
	for i := range MaxAuxSends {
		v.sends[i] = AuxSend{}
	}
}

func (v *voiceSlot) initFromPayload(id VoiceID, seq uint64, bus BusID, p *playVoicePayload, outputRate int) {
	v.clear()
	v.id = id
	v.started = seq
	v.active = true
	v.bus = bus
	v.groupID = p.groupID
	v.priority = p.priority
	v.protected = p.protected
	v.playDuringPause = p.playDuringPause
	v.buf = p.buf
	v.stream = p.stream
	v.loop = p.loop

	if p.buf != nil {
		if frames := p.buf.Frames(); frames > 0 {
			sf := p.startFrame
			if sf < 0 {
				sf = 0
			}
			if p.loop.Enabled && p.loop.End > p.loop.Start && p.loop.End <= frames {
				if sf >= p.loop.End {
					loopLen := p.loop.End - p.loop.Start
					sf = p.loop.Start + (sf-p.loop.Start)%loopLen
				}
			} else if sf >= frames {
				sf = frames - 1
			}
			v.pos = float64(sf)
		}
	}

	srcRate := outputRate
	if p.buf != nil && p.buf.SampleRate > 0 {
		srcRate = p.buf.SampleRate
	} else if p.stream != nil && p.stream.sampleRate > 0 {
		srcRate = p.stream.sampleRate
	}
	v.baseRatio = float64(srcRate) / float64(outputRate)

	v.gain = pcm.NewGainRamp(p.gain)
	v.pitch = pcm.NewGainRamp(p.pitch)
	v.panL = pcm.NewGainRamp(p.panL)
	v.panR = pcm.NewGainRamp(p.panR)

	v.lpfHz = p.lpfHz
	v.hpfHz = p.hpfHz
	v.lpf.Reset()
	v.lpf.SetParamsImmediate(dsp.LowPass, p.lpfHz, dsp.DefaultQ, 0)
	v.hpf.Reset()
	v.hpf.SetParamsImmediate(dsp.HighPass, p.hpfHz, dsp.DefaultQ, 0)
	v.itd.setTarget(p.itdL, p.itdR, true)

	for i := range MaxAuxSends {
		if p.sends[i].Active {
			v.sends[i] = AuxSend{
				Target:   p.sends[i].Target,
				Gain:     pcm.NewGainRamp(p.sends[i].Gain),
				PreFader: p.sends[i].PreFader,
				Active:   true,
			}
		}
	}
}

// copyPlaybackForFade copies active playback state into a retiring slot for
// 5 ms anti-click fade-out when stealing a voice.
func (v *voiceSlot) copyPlaybackForFade(dst *voiceSlot, fadeFrames int) {
	dst.id = v.id
	dst.started = v.started
	dst.active = true
	dst.stopping = true
	dst.paused = v.paused
	dst.pauseGain = v.pauseGain
	dst.bus = v.bus
	dst.groupID = 0
	dst.priority = -1
	dst.protected = false
	dst.playDuringPause = v.playDuringPause
	dst.buf = v.buf
	dst.stream = v.stream
	dst.pos = v.pos
	dst.baseRatio = v.baseRatio
	dst.loop = v.loop
	dst.gain = v.gain
	dst.gain.SetTarget(0, fadeFrames)
	dst.pitch = v.pitch
	dst.panL = v.panL
	dst.panR = v.panR
	dst.lpfHz = v.lpfHz
	dst.hpfHz = v.hpfHz
	*dst.lpf = *v.lpf
	*dst.hpf = *v.hpf
	dst.itd = v.itd
	dst.sends = v.sends
}

// runStreamWorker reads raw PCM from opener, converts to interleaved float32
// frames, and pushes them into handle.ring without sharing a mutex with the
// audio callback.
func runStreamWorker(format pcm.Format, opener func() (io.ReadCloser, error), loop bool, handle *streamHandle) {
	frameBytes, err := format.FrameBytes()
	if err != nil {
		handle.err.Store(&err)
		handle.eof.Store(true)
		return
	}
	bytesPerSample := format.BitsPerSample / 8
	outFrameBytes := format.Channels * 4

	const chunkFrames = 2048
	rawBuf := make([]byte, chunkFrames*frameBytes)
	outBuf := make([]byte, chunkFrames*outFrameBytes)

	var reader io.ReadCloser
	closeReader := func() {
		if reader != nil {
			_ = reader.Close()
			reader = nil
		}
	}
	defer closeReader()

	openNext := func() error {
		closeReader()
		r, openErr := opener()
		if openErr != nil {
			return openErr
		}
		if r == nil {
			return errors.New("engine: stream opener returned nil reader")
		}
		reader = r
		return nil
	}

	if err := openNext(); err != nil {
		handle.err.Store(&err)
		handle.eof.Store(true)
		return
	}

	var leftover []byte
	for {
		select {
		case <-handle.stop:
			return
		default:
		}

		// Wait if the ring buffer is mostly full.
		if handle.ring.Free() < outFrameBytes*256 {
			select {
			case <-handle.stop:
				return
			case <-handle.wake:
				continue
			}
		}

		maxFrames := min(chunkFrames, handle.ring.Free()/outFrameBytes)
		if maxFrames <= 0 {
			continue
		}
		wantBytes := maxFrames * frameBytes
		start := copy(rawBuf, leftover)
		leftover = leftover[:0]

		n, readErr := reader.Read(rawBuf[start:wantBytes])
		total := start + n
		wholeFrames := total / frameBytes
		rem := total % frameBytes
		if rem > 0 {
			leftover = append(leftover, rawBuf[wholeFrames*frameBytes:total]...)
		}

		if wholeFrames > 0 {
			for f := range wholeFrames {
				srcOff := f * frameBytes
				dstOff := f * outFrameBytes
				sL := decodeSampleBytes(rawBuf, srcOff, format.BitsPerSample)
				binary.LittleEndian.PutUint32(outBuf[dstOff:], math.Float32bits(sL))
				if format.Channels == 2 {
					sR := decodeSampleBytes(rawBuf, srcOff+bytesPerSample, format.BitsPerSample)
					binary.LittleEndian.PutUint32(outBuf[dstOff+4:], math.Float32bits(sR))
				}
			}
			outBytes := outBuf[:wholeFrames*outFrameBytes]
			for len(outBytes) > 0 {
				written := handle.ring.WriteBytes(outBytes)
				outBytes = outBytes[written:]
				if len(outBytes) > 0 {
					select {
					case <-handle.stop:
						return
					case <-handle.wake:
					}
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if loop {
					leftover = leftover[:0]
					if err := openNext(); err != nil {
						handle.err.Store(&err)
						handle.eof.Store(true)
						return
					}
					continue
				}
				handle.eof.Store(true)
				return
			}
			handle.err.Store(&readErr)
			handle.eof.Store(true)
			return
		}
	}
}
