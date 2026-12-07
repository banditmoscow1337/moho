package voice_test

import (
	"encoding/binary"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/engine"
	"github.com/banditmoscow1337/moho/opus"
	"github.com/banditmoscow1337/moho/voice"
)

type playbackStubDevice struct{}

func (*playbackStubDevice) Start() error { return nil }
func (*playbackStubDevice) Stop() error  { return nil }
func (*playbackStubDevice) Close() error { return nil }

type playbackStubBackend struct {
	mu       sync.Mutex
	callback moho.DataCallback
}

func (*playbackStubBackend) Init() error  { return nil }
func (*playbackStubBackend) Close() error { return nil }
func (*playbackStubBackend) ListDevices() ([]moho.DeviceInfo, []moho.DeviceInfo, error) {
	return nil, []moho.DeviceInfo{{ID: "out", Name: "Stub Out"}}, nil
}
func (b *playbackStubBackend) Open(_ moho.DeviceConfig, cb moho.DataCallback) (moho.Device, error) {
	b.mu.Lock()
	b.callback = cb
	b.mu.Unlock()
	return &playbackStubDevice{}, nil
}

func (b *playbackStubBackend) render(frames int) (left, right []float32) {
	b.mu.Lock()
	cb := b.callback
	b.mu.Unlock()
	out := make([]byte, frames*8)
	cb(out, nil, uint32(frames))
	left = make([]float32, frames)
	right = make([]float32, frames)
	for i := range frames {
		off := i * 8
		left[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[off:]))
		right[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[off+4:]))
	}
	return left, right
}

func TestPeerSinkIdleStandby(t *testing.T) {
	factory := opus.NewFactory()
	sink, err := voice.NewPeerSink(voice.PeerSinkConfig{
		Codecs:           factory,
		JitterDepth:      2,
		RingFrames:       4096,
		IdleSilenceLimit: 3,
	})
	if err != nil {
		t.Fatalf("NewPeerSink: %v", err)
	}
	defer sink.Close()

	// Before any packet arrives, PumpFrame must not fill Ring with zeros.
	for range 10 {
		if sink.PumpFrame() {
			t.Fatal("PumpFrame returned true on empty unplayed sink")
		}
	}
	if sink.Ring().Len() != 0 {
		t.Fatalf("idle Ring.Len() = %d, want 0", sink.Ring().Len())
	}

	// Encode and push 4 speech frames.
	enc, err := factory.NewEncoder(voice.SampleRate, voice.Channels)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	defer enc.Close()

	pktBuf := make([]byte, voice.MaxEncodedSize)
	pushSeq := func(seq uint16) {
		n, err := enc.EncodeFloat32(makeMonoSineFrame(0.5, 440, int(seq)*voice.FrameSizeSamples), pktBuf)
		if err != nil {
			t.Fatalf("EncodeFloat32: %v", err)
		}
		sink.PushPacket(seq, pktBuf[:n])
	}

	// Prime JitterDepth=2 packets, then stream 2 more in lockstep so JitterBuffer
	// does not trim excess initial burst packets.
	pushSeq(1)
	pushSeq(2)
	pumped := 0
	if sink.PumpFrame() {
		pumped++
	}
	pushSeq(3)
	if sink.PumpFrame() {
		pumped++
	}
	pushSeq(4)
	if sink.PumpFrame() {
		pumped++
	}
	if sink.PumpFrame() {
		pumped++
	}
	if pumped != 4 || sink.Metrics().DecodedFrames != 4 {
		t.Fatalf("pumped = %d decoded = %d, want 4/4", pumped, sink.Metrics().DecodedFrames)
	}
	if !sink.Talking() || sink.RMS() < 0.1 {
		t.Fatalf("active PeerSink Talking=%v RMS=%v, want true / >=0.1", sink.Talking(), sink.RMS())
	}

	// Drain ring completely, then pump 20 empty frames -> must stop writing zeros after IdleSilenceLimit.
	drain := make([]byte, sink.Ring().Cap())
	sink.Ring().ReadBytes(drain)
	for range 20 {
		sink.PumpFrame()
	}
	// After 3 idle frames (max 3 * 3840 bytes), further empty frames must NOT keep filling Ring.
	afterStandby := sink.Ring().Len()
	for range 10 {
		sink.PumpFrame()
	}
	if sink.Ring().Len() != afterStandby {
		t.Fatalf("PeerSink kept flooding Ring in standby: %d -> %d", afterStandby, sink.Ring().Len())
	}
	if sink.Talking() || sink.RMS() != 0 {
		t.Fatalf("standby PeerSink Talking=%v RMS=%v, want false / 0", sink.Talking(), sink.RMS())
	}
}

func TestEndToEndCaptureOpusPeerSinkEnginePlayLiveStream(t *testing.T) {
	factory := opus.NewFactory()

	// 1. Setup playback moho/engine with a VoiceProximity bus.
	playBackend := &playbackStubBackend{}
	eng, err := engine.NewWithBackend(playBackend, engine.WithSampleRate(48000), engine.WithMaxVoices(16))
	if err != nil {
		t.Fatalf("engine.NewWithBackend: %v", err)
	}
	defer eng.Close()

	voiceBus, err := eng.CreateBus(engine.BusConfig{Name: "VoiceProximity", Parent: engine.MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus: %v", err)
	}
	if err := eng.AddEffect(voiceBus, dsp.NewSVF(48000, dsp.LowPass, 6000, dsp.DefaultQ, 0)); err != nil {
		t.Fatalf("AddEffect: %v", err)
	}

	// 2. Setup PeerSink and attach its Ring() to engine.PlayLiveStream.
	sink, err := voice.NewPeerSink(voice.PeerSinkConfig{
		Codecs:           factory,
		JitterDepth:      3,
		RingFrames:       4096,
		IdleSilenceLimit: 5,
	})
	if err != nil {
		t.Fatalf("NewPeerSink: %v", err)
	}
	defer sink.Close()

	params := engine.DefaultPlayParams()
	params.Bus = voiceBus
	params.HasExplicitPan = true
	params.PanL = 0.8
	params.PanR = 0.4
	if _, err := eng.PlayLiveStream(voice.SampleRate, voice.Channels, sink.Ring(), params); err != nil {
		t.Fatalf("PlayLiveStream: %v", err)
	}

	// 3. Setup Capture with simulated 10% packet loss and periodic packet reordering.
	capBackend := &captureStubBackend{
		inputs: []moho.DeviceInfo{{ID: "mic", Name: "Test Mic"}},
	}
	var netMu sync.Mutex
	var heldSeq uint16
	var heldPkt []byte
	var droppedPackets atomic.Int32

	capDev, err := voice.NewCapture(voice.CaptureConfig{
		Backend: capBackend,
		Codecs:  factory,
		InputID: "mic",
		Mode:    voice.TransmitPTT,
		OnPacket: func(seq uint16, packet []byte) {
			cp := make([]byte, len(packet))
			copy(cp, packet)

			netMu.Lock()
			defer netMu.Unlock()

			// Drop every 10th packet (10% packet loss) to exercise PLC.
			if seq > 4 && seq%10 == 0 {
				droppedPackets.Add(1)
				return
			}
			// Reorder pairs every 7th packet: hold seq, deliver after seq+1.
			if seq > 4 && seq%7 == 0 && heldPkt == nil {
				heldSeq = seq
				heldPkt = cp
				return
			}
			sink.PushPacket(seq, cp)
			if heldPkt != nil {
				sink.PushPacket(heldSeq, heldPkt)
				heldPkt = nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewCapture: %v", err)
	}
	defer capDev.Close()
	capDev.SetPTT(true)

	// 4. Drive 40 frames (800 ms) concurrently through Capture -> Opus -> PeerSink -> Engine.
	var maxPeak float32
	var maxBusRMS float32
	for f := range 40 {
		capBackend.feedFrame(makeMonoSineFrame(0.5, 440, f*voice.FrameSizeSamples))
		time.Sleep(4 * time.Millisecond)

		sink.PumpFrame()

		// Render two 10 ms blocks (20 ms total) per 20 ms voice frame.
		for range 2 {
			l, r := playBackend.render(480)
			for i := range l {
				if math.IsNaN(float64(l[i])) || math.IsInf(float64(l[i]), 0) ||
					math.IsNaN(float64(r[i])) || math.IsInf(float64(r[i]), 0) {
					t.Fatalf("non-finite output at frame %d sample %d: L=%v R=%v", f, i, l[i], r[i])
				}
				if l[i] > 1.0 || l[i] < -1.0 || r[i] > 1.0 || r[i] < -1.0 {
					t.Fatalf("out-of-bounds output at frame %d sample %d: L=%v R=%v", f, i, l[i], r[i])
				}
				if a := float32(math.Abs(float64(l[i]))); a > maxPeak {
					maxPeak = a
				}
			}
			if rms := eng.BusMetrics(voiceBus).RMS; rms > maxBusRMS {
				maxBusRMS = rms
			}
		}
	}

	// Flush any remaining queued frames.
	for range 6 {
		sink.PumpFrame()
		playBackend.render(480)
		playBackend.render(480)
	}

	sm := sink.Metrics()
	if sm.DecodedFrames < 20 {
		t.Fatalf("PeerSink DecodedFrames = %d, want >= 20", sm.DecodedFrames)
	}
	if sm.PLCFrames == 0 {
		t.Fatalf("expected PLCFrames > 0 under 10%% packet loss (dropped=%d), got 0", droppedPackets.Load())
	}
	if maxPeak < 0.1 {
		t.Fatalf("engine output peak = %v, want >= 0.1", maxPeak)
	}
	if maxBusRMS < 0.05 {
		t.Fatalf("VoiceProximity bus max RMS = %v, want >= 0.05", maxBusRMS)
	}
}
