package voice

import (
	"math"
	"sync"
	"sync/atomic"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/pcm"
	"github.com/banditmoscow1337/moho/voicebuf"
)

const (
	defaultPeerSinkRingFrames  = 4096 // ~85 ms @ 48 kHz mono float32
	defaultPeerSinkIdleLimit   = 5    // 5 * 20 ms = 100 ms before entering standby
	defaultPeerSinkTalkThresh  = float32(0.01)
)

// PeerSinkConfig configures a per-peer decoder feeding a lock-free [moho.PCMRing]
// suitable for [engine.Engine.PlayLiveStream].
type PeerSinkConfig struct {
	// Codecs creates the voice decoder (for example, opus.NewFactory()). Required.
	Codecs CodecFactory
	// JitterDepth sets target jitter buffer depth in 20 ms frames (default 3 = 60 ms).
	JitterDepth int
	// RingFrames sets the output PCMRing capacity in mono float32 frames (default 4096).
	RingFrames int
	// IdleSilenceLimit is the number of consecutive empty/buffering frames after
	// which PumpFrame stops pushing zeros into Ring so PlayLiveStream can enter
	// silent standby (default 5 = 100 ms).
	IdleSilenceLimit int
	// TalkingThreshold is the RMS threshold above which Talking returns true (default 0.01).
	TalkingThreshold float32
}

// PeerSinkMetrics holds lock-free cumulative decode telemetry for a [PeerSink].
type PeerSinkMetrics struct {
	RMS           float32
	Talking       bool
	DecodedFrames uint64
	PLCFrames     uint64
	DecodeErrors  uint64
	DroppedFrames uint64
}

// PeerSink decodes a single remote peer's Opus packets through a [JitterBuffer]
// into a lock-free mono float32 [moho.PCMRing] that can be passed directly to
// engine.Engine.PlayLiveStream(48000, 1, sink.Ring(), params).
type PeerSink struct {
	jb         *JitterBuffer
	ring       moho.PCMRing
	idleLimit  int
	talkThresh float32

	pumpMu      sync.Mutex
	decoded     []float32
	pcmBytes    []byte
	emptyFrames int
	hasPlayed   bool
	closed      atomic.Bool

	rmsBits       atomic.Uint32
	talking       atomic.Bool
	decodedFrames atomic.Uint64
	plcFrames     atomic.Uint64
	decodeErrors  atomic.Uint64
	droppedFrames atomic.Uint64
}

// NewPeerSink allocates a new per-peer jitter buffer, decoder, and output ring.
func NewPeerSink(cfg PeerSinkConfig) (*PeerSink, error) {
	if cfg.Codecs == nil {
		return nil, errNilCodecFactory
	}
	dec, err := cfg.Codecs.NewDecoder(SampleRate, Channels)
	if err != nil {
		return nil, err
	}

	jitterDepth := cfg.JitterDepth
	if jitterDepth <= 0 {
		jitterDepth = JitterBufferTarget
	}
	ringFrames := cfg.RingFrames
	if ringFrames <= 0 {
		ringFrames = defaultPeerSinkRingFrames
	}
	idleLimit := cfg.IdleSilenceLimit
	if idleLimit <= 0 {
		idleLimit = defaultPeerSinkIdleLimit
	}
	talkThresh := cfg.TalkingThreshold
	if talkThresh <= 0 {
		talkThresh = defaultPeerSinkTalkThresh
	}

	jb := NewJitterBuffer(jitterDepth)
	jb.decoder = dec

	return &PeerSink{
		jb:         jb,
		ring:       moho.NewFramedPCMRing(ringFrames, 4),
		idleLimit:  idleLimit,
		talkThresh: talkThresh,
		decoded:    make([]float32, FrameSizeSamples),
		pcmBytes:   make([]byte, frameBytes),
	}, nil
}

// Ring returns the lock-free mono float32 PCM ring buffer owned by this sink.
// Pass Ring() directly to engine.Engine.PlayLiveStream(48000, 1, sink.Ring(), params).
func (s *PeerSink) Ring() *moho.PCMRing {
	return &s.ring
}

// PushPacket enqueues an encoded packet for this peer into the jitter buffer.
// Safe for concurrent calls from network goroutines.
func (s *PeerSink) PushPacket(seq uint16, payload []byte) {
	if s.closed.Load() || len(payload) == 0 || len(payload) > MaxEncodedSize {
		return
	}
	buf := voicebuf.Get()
	*buf = append((*buf)[:0], payload...)
	s.jb.Push(seq, buf)
}

// PumpFrame pops one 20 ms frame (or runs PLC on packet loss) from the jitter
// buffer, decodes it into float32 PCM, updates atomic RMS/Talking metrics, and
// writes the samples into Ring().
//
// Returns true if audio samples were written to Ring, or false while buffering
// or in silent standby.
func (s *PeerSink) PumpFrame() bool {
	s.pumpMu.Lock()
	defer s.pumpMu.Unlock()

	if s.closed.Load() {
		return false
	}

	ptr, status := s.jb.PopWithStatus()
	switch status {
	case PopBuffering:
		s.emptyFrames++
		s.rmsBits.Store(0)
		s.talking.Store(false)
		if s.hasPlayed && s.emptyFrames <= s.idleLimit {
			s.ring.WriteSilence(frameBytes)
		}
		return false

	case PopPLC:
		s.plcFrames.Add(1)
		s.emptyFrames++
		if !s.hasPlayed || s.emptyFrames > s.idleLimit {
			s.rmsBits.Store(0)
			s.talking.Store(false)
			return false
		}
		n, err := s.jb.decode(nil, s.decoded)
		if err != nil || n <= 0 {
			s.decodeErrors.Add(1)
			clear(s.decoded)
			n = FrameSizeSamples
		}
		s.writeDecodedLocked(n)
		return true

	default: // PopData
		s.emptyFrames = 0
		s.hasPlayed = true
		var payload []byte
		if ptr != nil {
			payload = *ptr
		}
		n, err := s.jb.decode(payload, s.decoded)
		if ptr != nil {
			releasePacket(ptr)
		}
		if err != nil || n <= 0 {
			s.decodeErrors.Add(1)
			s.rmsBits.Store(0)
			s.talking.Store(false)
			return false
		}
		s.decodedFrames.Add(1)
		s.writeDecodedLocked(n)
		return true
	}
}

func (s *PeerSink) writeDecodedLocked(n int) {
	if n > len(s.decoded) {
		n = len(s.decoded)
	}
	var sumSq float64
	for i := range n {
		v := s.decoded[i]
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			v = 0
			s.decoded[i] = 0
		}
		sumSq += float64(v) * float64(v)
	}
	rms := float32(math.Sqrt(sumSq / float64(n)))
	s.rmsBits.Store(math.Float32bits(rms))
	s.talking.Store(rms >= s.talkThresh)

	nBytes := n * 4
	pcm.EncodeFloat32LE(s.pcmBytes[:nBytes], s.decoded[:n])
	written := s.ring.WriteBytes(s.pcmBytes[:nBytes])
	if written < nBytes {
		s.droppedFrames.Add(uint64((nBytes - written) / 4))
	}
}

// RMS returns the most recent decoded frame RMS level (safe for concurrent reads).
func (s *PeerSink) RMS() float32 {
	return math.Float32frombits(s.rmsBits.Load())
}

// Talking reports whether the peer's latest decoded frame exceeded TalkingThreshold.
func (s *PeerSink) Talking() bool {
	return s.talking.Load()
}

// Metrics returns a lock-free snapshot of cumulative decode statistics.
func (s *PeerSink) Metrics() PeerSinkMetrics {
	return PeerSinkMetrics{
		RMS:           s.RMS(),
		Talking:       s.Talking(),
		DecodedFrames: s.decodedFrames.Load(),
		PLCFrames:     s.plcFrames.Load(),
		DecodeErrors:  s.decodeErrors.Load(),
		DroppedFrames: s.droppedFrames.Load(),
	}
}

// JitterStats returns jitter buffer packet counters for this peer.
func (s *PeerSink) JitterStats() JitterStats {
	return s.jb.Stats()
}

// Close releases the jitter buffer packets and closes the underlying decoder.
func (s *PeerSink) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.pumpMu.Lock()
	defer s.pumpMu.Unlock()
	s.jb.Cleanup()
	s.rmsBits.Store(0)
	s.talking.Store(false)
	return nil
}
