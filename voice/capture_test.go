package voice_test

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/opus"
	"github.com/banditmoscow1337/moho/pcm"
	"github.com/banditmoscow1337/moho/voice"
)

type captureStubDevice struct {
	id      moho.DeviceID
	onEvent func(string)
	stopped atomic.Bool
	closed  atomic.Bool
}

func (d *captureStubDevice) Start() error {
	if d.onEvent != nil {
		d.onEvent("start:" + string(d.id))
	}
	return nil
}

func (d *captureStubDevice) Stop() error {
	if d.stopped.CompareAndSwap(false, true) && d.onEvent != nil {
		d.onEvent("stop:" + string(d.id))
	}
	return nil
}

func (d *captureStubDevice) Close() error {
	_ = d.Stop()
	if d.closed.CompareAndSwap(false, true) && d.onEvent != nil {
		d.onEvent("close:" + string(d.id))
	}
	return nil
}

type captureStubBackend struct {
	mu          sync.Mutex
	inputs      []moho.DeviceInfo
	configs     []moho.DeviceConfig
	callback    moho.DataCallback
	events      []string
	failOpenFor moho.DeviceID
}

func (b *captureStubBackend) Init() error  { return nil }
func (b *captureStubBackend) Close() error { return nil }

func (b *captureStubBackend) ListDevices() ([]moho.DeviceInfo, []moho.DeviceInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]moho.DeviceInfo(nil), b.inputs...), nil, nil
}

func (b *captureStubBackend) record(ev string) {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
}

func (b *captureStubBackend) Open(cfg moho.DeviceConfig, cb moho.DataCallback) (moho.Device, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failOpenFor != "" && cfg.InputID == b.failOpenFor {
		return nil, errors.New("mic unavailable")
	}
	b.configs = append(b.configs, cfg)
	b.callback = cb
	return &captureStubDevice{id: cfg.InputID, onEvent: b.record}, nil
}

func (b *captureStubBackend) feedFrame(samples []float32) {
	b.mu.Lock()
	cb := b.callback
	b.mu.Unlock()
	if cb == nil {
		return
	}
	raw := make([]byte, len(samples)*4)
	pcm.EncodeFloat32LE(raw, samples)
	cb(nil, raw, uint32(len(samples)))
}

func makeMonoSineFrame(amp float64, freqHz float64, startSample int) []float32 {
	out := make([]float32, voice.FrameSizeSamples)
	w := 2.0 * math.Pi * freqHz / float64(voice.SampleRate)
	for i := range out {
		out[i] = float32(amp * math.Sin(w*float64(startSample+i)))
	}
	return out
}

func TestCaptureVADAndTailFrames(t *testing.T) {
	tb := &captureStubBackend{
		inputs: []moho.DeviceInfo{{ID: "mic-1", Name: "Built-in Mic"}},
	}

	var pktMu sync.Mutex
	var seqs []uint16
	gateCfg := dsp.NoiseGateConfig{
		ThresholdDB:  -36.0,
		HysteresisDB: 4.0,
		AttackMs:     1.0,
		HoldMs:       20.0,
		ReleaseMs:    20.0,
		FloorDB:      -60.0,
	}

	capDev, err := voice.NewCapture(voice.CaptureConfig{
		Backend:    tb,
		Codecs:     opus.NewFactory(),
		InputID:    "mic-1",
		Mode:       voice.TransmitVAD,
		Gate:       &gateCfg,
		TailFrames: 2,
		OnPacket: func(seq uint16, packet []byte) {
			if len(packet) == 0 {
				t.Errorf("received empty packet for seq %d", seq)
			}
			pktMu.Lock()
			seqs = append(seqs, seq)
			pktMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewCapture: %v", err)
	}
	defer capDev.Close()

	// Verify capture-only 48 kHz mono 20 ms config.
	tb.mu.Lock()
	cfg := tb.configs[0]
	tb.mu.Unlock()
	if !cfg.CaptureOnly || cfg.PlaybackOnly || cfg.SampleRate != 48000 || cfg.Channels != 1 || cfg.PeriodMillis != 20 {
		t.Fatalf("unexpected DeviceConfig: %+v", cfg)
	}

	// 1. Silence produces 0 packets.
	silence := make([]float32, voice.FrameSizeSamples)
	for range 4 {
		tb.feedFrame(silence)
	}
	time.Sleep(30 * time.Millisecond)
	if m := capDev.Metrics(); m.EncodedPackets != 0 || m.Talking {
		t.Fatalf("silence metrics = %+v, want 0 packets and Talking=false", m)
	}

	// 2. Loud speech opens VAD and emits monotonic Opus packets.
	for i := range 6 {
		tb.feedFrame(makeMonoSineFrame(0.5, 440, i*voice.FrameSizeSamples))
		time.Sleep(3 * time.Millisecond)
	}
	deadline := time.Now().Add(time.Second)
	for capDev.Metrics().EncodedPackets < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("VAD did not emit packets: %+v", capDev.Metrics())
		}
		time.Sleep(5 * time.Millisecond)
	}
	m := capDev.Metrics()
	if !m.Talking || m.RMS < 0.1 || m.Peak < 0.3 {
		t.Fatalf("active VAD metrics = %+v, want Talking=true RMS>=0.1 Peak>=0.3", m)
	}

	// 3. Return to silence: emits hold + 2 silent tail frames, then stops transmitting.
	for range 10 {
		tb.feedFrame(silence)
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	afterSilence := capDev.Metrics()
	if afterSilence.Talking {
		t.Fatalf("expected Talking=false after silence, got %+v", afterSilence)
	}
	// Additional silence frames must not emit more packets.
	for range 4 {
		tb.feedFrame(silence)
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if capDev.Metrics().EncodedPackets != afterSilence.EncodedPackets {
		t.Fatalf("packets continued after tail: before=%d after=%d", afterSilence.EncodedPackets, capDev.Metrics().EncodedPackets)
	}

	// Verify monotonic sequence numbers.
	pktMu.Lock()
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("non-monotonic seq at [%d]: %d -> %d", i, seqs[i-1], seqs[i])
		}
	}
	pktMu.Unlock()
}

func TestCapturePTTMuteAndSwitchInputDevice(t *testing.T) {
	tb := &captureStubBackend{
		inputs: []moho.DeviceInfo{
			{ID: "mic-a", Name: "Mic A"},
			{ID: "mic-b", Name: "Mic B"},
		},
		failOpenFor: "broken-mic",
	}

	var packets atomic.Uint64
	capDev, err := voice.NewCapture(voice.CaptureConfig{
		Backend:    tb,
		Codecs:     opus.NewFactory(),
		InputID:    "mic-a",
		Mode:       voice.TransmitPTT,
		TailFrames: 1,
		OnPacket: func(_ uint16, _ []byte) {
			packets.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewCapture: %v", err)
	}
	defer capDev.Close()

	// ListInputDevices returns backend capture devices.
	devs, err := capDev.ListInputDevices()
	if err != nil || len(devs) != 2 || devs[0].ID != "mic-a" || devs[1].ID != "mic-b" {
		t.Fatalf("ListInputDevices = %+v, err=%v", devs, err)
	}

	// PTT inactive -> no packets even on loud audio.
	loud := makeMonoSineFrame(0.5, 440, 0)
	for range 3 {
		tb.feedFrame(loud)
	}
	time.Sleep(30 * time.Millisecond)
	if packets.Load() != 0 {
		t.Fatalf("PTT inactive emitted %d packets, want 0", packets.Load())
	}

	// Activate PTT -> transmits.
	capDev.SetPTT(true)
	for range 3 {
		tb.feedFrame(loud)
		time.Sleep(3 * time.Millisecond)
	}
	deadline := time.Now().Add(time.Second)
	for packets.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("PTT active emitted %d packets, want >= 3", packets.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Mute suppresses transmission (after 1 tail frame).
	capDev.SetMute(true)
	for range 4 {
		tb.feedFrame(loud)
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	mutedCount := packets.Load()
	for range 3 {
		tb.feedFrame(loud)
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(25 * time.Millisecond)
	if packets.Load() != mutedCount {
		t.Fatalf("muted capture still emitted packets: %d -> %d", mutedCount, packets.Load())
	}
	capDev.SetMute(false)

	// Input gain validation.
	if err := capDev.SetInputGain(-1); err == nil {
		t.Fatal("SetInputGain(-1) expected error")
	}
	if err := capDev.SetInputGain(1.5); err != nil {
		t.Fatalf("SetInputGain(1.5): %v", err)
	}

	// SwitchInputDevice hot-swaps mic-a -> mic-b cleanly.
	if err := capDev.SwitchInputDevice("mic-b"); err != nil {
		t.Fatalf("SwitchInputDevice(mic-b): %v", err)
	}
	tb.mu.Lock()
	events := append([]string(nil), tb.events...)
	tb.mu.Unlock()
	want := []string{"start:mic-a", "stop:mic-a", "close:mic-a", "start:mic-b"}
	if len(events) != len(want) {
		t.Fatalf("switch lifecycle = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("switch lifecycle[%d] = %q, want %q", i, events[i], want[i])
		}
	}

	before := packets.Load()
	for range 3 {
		tb.feedFrame(loud)
		time.Sleep(3 * time.Millisecond)
	}
	deadline = time.Now().Add(time.Second)
	for packets.Load() < before+3 {
		if time.Now().After(deadline) {
			t.Fatalf("switched capture did not emit packets: before=%d now=%d", before, packets.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Failed switch returns error and allows subsequent recovery.
	if err := capDev.SwitchInputDevice("broken-mic"); err == nil {
		t.Fatal("SwitchInputDevice(broken-mic) expected error")
	}
	if err := capDev.SwitchInputDevice("mic-a"); err != nil {
		t.Fatalf("SwitchInputDevice(mic-a) recovery: %v", err)
	}
}
