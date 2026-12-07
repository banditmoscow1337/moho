package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/pcm"
)

type stubBackend struct {
	config   moho.DeviceConfig
	callback moho.DataCallback
	closed   bool
}

func (b *stubBackend) Init() error { return nil }
func (b *stubBackend) ListDevices() ([]moho.DeviceInfo, []moho.DeviceInfo, error) {
	return nil, []moho.DeviceInfo{{ID: "stub", Name: "Stub Speaker"}}, nil
}
func (b *stubBackend) Open(cfg moho.DeviceConfig, cb moho.DataCallback) (moho.Device, error) {
	b.config = cfg
	b.callback = cb
	return &stubDevice{}, nil
}
func (b *stubBackend) Close() error { b.closed = true; return nil }

type stubDevice struct{}

func (d *stubDevice) Start() error { return nil }
func (d *stubDevice) Stop() error  { return nil }
func (d *stubDevice) Close() error { return nil }

func makeSineBuffer(name string, sr, frames int, freqHz, amp float64, stereo bool) *SoundBuffer {
	left := make([]float32, frames)
	w := 2.0 * math.Pi * freqHz / float64(sr)
	for i := range frames {
		left[i] = float32(amp * math.Sin(w*float64(i)))
	}
	var right []float32
	if stereo {
		right = make([]float32, frames)
		copy(right, left)
	}
	return &SoundBuffer{
		Name:       name,
		SampleRate: sr,
		Left:       left,
		Right:      right,
	}
}

func renderFrames(b *stubBackend, frames int) (left, right []float32) {
	out := make([]byte, frames*8)
	b.callback(out, nil, uint32(frames))
	left = make([]float32, frames)
	right = make([]float32, frames)
	for i := range frames {
		off := i * 8
		left[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[off:]))
		right[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[off+4:]))
	}
	return left, right
}

func TestBusGraphTopoSortAndCycleDetection(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(16))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	if tb.config.PeriodMillis != 10 {
		t.Fatalf("default PeriodMillis = %d, want 10", tb.config.PeriodMillis)
	}

	sfx, err := eng.CreateBus(BusConfig{Name: "SFX", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(SFX): %v", err)
	}
	weapons, err := eng.CreateBus(BusConfig{Name: "Weapons", Parent: sfx, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(Weapons): %v", err)
	}
	music, err := eng.CreateBus(BusConfig{Name: "Music", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(Music): %v", err)
	}
	reverbAux, err := eng.CreateBus(BusConfig{Name: "ReverbAux", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(ReverbAux): %v", err)
	}

	if err := eng.SetBusSend(sfx, 0, reverbAux, 0.35, false, 0); err != nil {
		t.Fatalf("SetBusSend(SFX -> ReverbAux): %v", err)
	}
	if err := eng.SetBusSidechain(music, weapons); err != nil {
		t.Fatalf("SetBusSidechain(Music <- Weapons): %v", err)
	}

	// Verify topological order invariants.
	snap := eng.graph.Load()
	pos := make(map[BusID]int, len(snap.evalOrder))
	for i, id := range snap.evalOrder {
		pos[id] = i
	}
	if pos[weapons] >= pos[sfx] {
		t.Errorf("Weapons (%d) must evaluate before SFX (%d)", pos[weapons], pos[sfx])
	}
	if pos[weapons] >= pos[music] {
		t.Errorf("Weapons (%d) must evaluate before sidechained Music (%d)", pos[weapons], pos[music])
	}
	if pos[sfx] >= pos[reverbAux] {
		t.Errorf("SFX (%d) must evaluate before Aux target ReverbAux (%d)", pos[sfx], pos[reverbAux])
	}
	if snap.evalOrder[len(snap.evalOrder)-1] != MasterBus {
		t.Errorf("MasterBus must evaluate last, got order %v", snap.evalOrder)
	}

	// Cycle checks: sidechain cycle & aux-send cycle & self-send.
	if err := eng.SetBusSidechain(weapons, music); !errors.Is(err, ErrCycleDetected) {
		t.Errorf("expected ErrCycleDetected for sidechain cycle, got %v", err)
	}
	if err := eng.SetBusSend(reverbAux, 0, sfx, 0.2, false, 0); !errors.Is(err, ErrCycleDetected) {
		t.Errorf("expected ErrCycleDetected for aux-send cycle, got %v", err)
	}
	if err := eng.SetBusSend(sfx, 1, sfx, 0.2, false, 0); !errors.Is(err, ErrCycleDetected) {
		t.Errorf("expected ErrCycleDetected for self-send, got %v", err)
	}
}

func TestBusSidechainDuckingAndAuxReverb(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(16))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	weapons, _ := eng.CreateBus(BusConfig{Name: "Weapons", Parent: MasterBus, Gain: 1.0})
	music, _ := eng.CreateBus(BusConfig{Name: "Music", Parent: MasterBus, Gain: 1.0})
	reverbAux, _ := eng.CreateBus(BusConfig{Name: "ReverbAux", Parent: MasterBus, Gain: 1.0})

	ducker := dsp.NewCompressor(48000, dsp.CompressorConfig{
		ThresholdDB: -20.0,
		Ratio:       8.0,
		KneeDB:      2.0,
		AttackMs:    2.0,
		ReleaseMs:   40.0,
		Detection:   dsp.DetectPeak,
	})
	if err := eng.AddEffect(music, ducker); err != nil {
		t.Fatalf("AddEffect(ducker): %v", err)
	}
	if err := eng.SetBusSidechain(music, weapons); err != nil {
		t.Fatalf("SetBusSidechain: %v", err)
	}

	revCfg := dsp.PresetHall
	revCfg.WetOnly = true
	if err := eng.AddEffect(reverbAux, dsp.NewReverb(48000, revCfg)); err != nil {
		t.Fatalf("AddEffect(reverb): %v", err)
	}
	if err := eng.SetBusSend(weapons, 0, reverbAux, 0.5, false, 0); err != nil {
		t.Fatalf("SetBusSend: %v", err)
	}

	// Start continuous music.
	musicBuf := makeSineBuffer("music", 48000, 4800, 440, 0.3, true)
	mp := DefaultPlayParams()
	mp.Bus = music
	mp.Loop = true
	if _, err := eng.Play(musicBuf, mp); err != nil {
		t.Fatalf("Play music: %v", err)
	}

	// Baseline music level without weapons.
	renderFrames(tb, 480)
	baseMusicRMS := eng.BusMetrics(music).RMS
	if baseMusicRMS < 0.15 {
		t.Fatalf("baseline music RMS = %v, want >= 0.15", baseMusicRMS)
	}

	// Fire loud weapon burst -> ducks music and feeds ReverbAux.
	shotBuf := makeSineBuffer("shot", 48000, 4800, 150, 0.9, false)
	wp := DefaultPlayParams()
	wp.Bus = weapons
	if _, err := eng.Play(shotBuf, wp); err != nil {
		t.Fatalf("Play shot: %v", err)
	}

	for range 6 {
		renderFrames(tb, 480)
	}
	duckedMusicRMS := eng.BusMetrics(music).RMS
	if duckedMusicRMS >= baseMusicRMS*0.6 {
		t.Errorf("Music not ducked by Weapons sidechain: base=%.4f ducked=%.4f", baseMusicRMS, duckedMusicRMS)
	}
	if revRMS := eng.BusMetrics(reverbAux).RMS; revRMS <= 1e-4 {
		t.Errorf("ReverbAux RMS = %e, want > 1e-4 from Weapons AuxSend", revRMS)
	}
}

func TestVoiceStealingAndGroupLimit(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(2))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	eng.SetGroupLimit("gunshot", 2)
	buf := makeSineBuffer("tone", 48000, 4800, 440, 0.4, false)

	// Start 1 protected low-priority voice and 1 normal low-priority voice.
	p1 := DefaultPlayParams()
	p1.Group = "gunshot"
	p1.Priority = 1
	p1.Protected = true
	p1.Loop = true
	v1, _ := eng.Play(buf, p1)

	p2 := DefaultPlayParams()
	p2.Group = "gunshot"
	p2.Priority = 2
	p2.Loop = true
	v2, _ := eng.Play(buf, p2)

	// 3rd voice with higher priority steals v2 (not protected v1) with 5 ms fade-out.
	p3 := DefaultPlayParams()
	p3.Group = "gunshot"
	p3.Priority = 5
	p3.Loop = true
	v3, _ := eng.Play(buf, p3)

	// Render 20 ms (960 frames) so the 5 ms (240 frames) retiring fade completes.
	for range 2 {
		renderFrames(tb, 480)
	}

	finished := eng.Update()
	foundV2 := false
	for _, id := range finished {
		if id == v2 {
			foundV2 = true
		}
		if id == v1 || id == v3 {
			t.Errorf("unexpected finished voice %d (v1=%d v2=%d v3=%d)", id, v1, v2, v3)
		}
	}
	if !foundV2 {
		t.Errorf("expected stolen voice v2 (%d) in Update() finished list, got %v", v2, finished)
	}
}

func TestPerVoiceSVFITDAndFadeOut(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// Impulse with ITD: right ear delayed by 24 samples.
	imp := &SoundBuffer{
		Name:       "impulse",
		SampleRate: 48000,
		Left:       make([]float32, 480),
	}
	imp.Left[0] = 0.8

	p := DefaultPlayParams()
	p.ITDLeftSamples = 0
	p.ITDRightSamples = 24
	if _, err := eng.Play(imp, p); err != nil {
		t.Fatalf("Play impulse: %v", err)
	}

	// Account for 3 ms (144 samples) master limiter lookahead.
	l, r := renderFrames(tb, 480)
	peakIdxL, peakIdxR := 0, 0
	for i := range l {
		if math.Abs(float64(l[i])) > math.Abs(float64(l[peakIdxL])) {
			peakIdxL = i
		}
		if math.Abs(float64(r[i])) > math.Abs(float64(r[peakIdxR])) {
			peakIdxR = i
		}
	}
	if diff := peakIdxR - peakIdxL; diff < 22 || diff > 26 {
		t.Errorf("ITD peak offset R-L = %d samples (L=%d R=%d), want ~24", diff, peakIdxL, peakIdxR)
	}

	// Per-voice LPF @ 500 Hz should attenuate an 8000 Hz tone strongly.
	hiBuf := makeSineBuffer("hi", 48000, 4800, 8000, 0.5, false)
	hp := DefaultPlayParams()
	hp.LowPassCutoffHz = 500
	hp.Loop = true
	vid, _ := eng.Play(hiBuf, hp)
	for range 4 {
		renderFrames(tb, 480)
	}
	if rms := eng.BusMetrics(MasterBus).RMS; rms > 0.05 {
		t.Errorf("per-voice LPF@500Hz on 8kHz tone RMS = %.4f, want < 0.05", rms)
	}

	// FadeOutAndStop completes cleanly.
	eng.FadeOutAndStop(vid, 10*time.Millisecond)
	for range 4 {
		renderFrames(tb, 480)
	}
	finished := eng.Update()
	found := false
	for _, id := range finished {
		if id == vid {
			found = true
		}
	}
	if !found {
		t.Errorf("expected faded-out voice %d in Update(), got %v", vid, finished)
	}
}

func TestStreamingOnPCMRing(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// Build 1920 frames (40 ms @ 48 kHz) of 16-bit stereo PCM sine wave.
	const frames = 1920
	raw := make([]byte, frames*4)
	for i := range frames {
		s := int16(16000 * math.Sin(2.0*math.Pi*440.0*float64(i)/48000.0))
		binary.LittleEndian.PutUint16(raw[i*4:], uint16(s))
		binary.LittleEndian.PutUint16(raw[i*4+2:], uint16(s))
	}

	format := pcm.Format{Channels: 2, BitsPerSample: 16, SampleRate: 48000}
	vid, err := eng.PlayStream(format, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}, DefaultPlayParams())
	if err != nil {
		t.Fatalf("PlayStream: %v", err)
	}

	// Give the streaming worker a brief moment to pre-fill PCMRing.
	time.Sleep(15 * time.Millisecond)

	var maxSample float32
	finished := false
	for range 20 {
		l, _ := renderFrames(tb, 480)
		for _, s := range l {
			if a := float32(math.Abs(float64(s))); a > maxSample {
				maxSample = a
			}
		}
		for _, id := range eng.Update() {
			if id == vid {
				finished = true
			}
		}
		if finished {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if maxSample < 0.2 {
		t.Fatalf("streaming voice maxSample = %v, want >= 0.2", maxSample)
	}
	if !finished {
		t.Fatalf("streaming voice %d did not finish", vid)
	}
}

func TestConcurrentControlAndCallbackRace(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(64))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	sfx, _ := eng.CreateBus(BusConfig{Name: "SFX", Parent: MasterBus, Gain: 1.0})
	buf := makeSineBuffer("fx", 48000, 960, 440, 0.3, false)

	done := make(chan struct{})
	var wg sync.WaitGroup

	// Simulated audio callback goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		out := make([]byte, 480*8)
		for {
			select {
			case <-done:
				return
			default:
				tb.callback(out, nil, 480)
			}
		}
	}()

	// Game-thread concurrent control calls.
	for i := range 100 {
		p := DefaultPlayParams()
		p.Bus = sfx
		p.Pitch = 0.8 + float64(i%5)*0.1
		if vid, err := eng.Play(buf, p); err == nil {
			eng.SetVoiceParams(vid, VoiceParams{
				HasGain:    true,
				Gain:       0.5,
				HasLowPass: true,
				LowPassHz:  2000,
			}, 5*time.Millisecond)
		}
		_ = eng.SetBusGain(sfx, 0.8, 5*time.Millisecond)
		_ = eng.BusMetrics(sfx)
		_ = eng.Update()
	}

	close(done)
	wg.Wait()
}

func setupBenchmarkEngine(tb *stubBackend, voiceCount int) *Engine {
	eng, err := NewWithBackend(tb, WithMaxVoices(128))
	if err != nil {
		panic(err)
	}

	sfx, _ := eng.CreateBus(BusConfig{Name: "SFX", Parent: MasterBus, Gain: 1.0})
	weapons, _ := eng.CreateBus(BusConfig{Name: "Weapons", Parent: sfx, Gain: 1.0})
	music, _ := eng.CreateBus(BusConfig{Name: "Music", Parent: MasterBus, Gain: 0.8})
	reverbAux, _ := eng.CreateBus(BusConfig{Name: "ReverbAux", Parent: MasterBus, Gain: 1.0})

	revCfg := dsp.PresetHall
	revCfg.WetOnly = true
	_ = eng.AddEffect(reverbAux, dsp.NewReverb(48000, revCfg))
	_ = eng.SetBusSend(sfx, 0, reverbAux, 0.3, false, 0)

	_ = eng.AddEffect(music, dsp.NewCompressor(48000, dsp.DefaultCompressorConfig()))
	_ = eng.SetBusSidechain(music, weapons)

	buf := makeSineBuffer("bench", 48000, 4800, 440, 0.05, false)
	buses := [3]BusID{sfx, weapons, music}
	for i := range voiceCount {
		p := DefaultPlayParams()
		p.Bus = buses[i%3]
		p.Loop = true
		p.Pan = -0.8 + 1.6*float64(i)/float64(max(voiceCount-1, 1))
		if i%4 == 0 {
			// Exercise per-voice SVF + Hermite pitch on a quarter of voices.
			p.Pitch = 1.05
			p.LowPassCutoffHz = 6000
		}
		_, _ = eng.Play(buf, p)
	}
	return eng
}

func TestCallbackZeroAllocs(t *testing.T) {
	tb := &stubBackend{}
	eng := setupBenchmarkEngine(tb, 16)
	defer eng.Close()

	out := make([]byte, 480*8)
	// Warmup to drain initial CmdPlayVoice commands.
	tb.callback(out, nil, 480)

	allocs := testing.AllocsPerRun(100, func() {
		tb.callback(out, nil, 480)
	})
	if allocs != 0 {
		t.Fatalf("Engine callback allocs = %v, want 0", allocs)
	}
}

func BenchmarkEngineCallback(b *testing.B) {
	tb := &stubBackend{}
	eng := setupBenchmarkEngine(tb, 64)
	defer eng.Close()

	out := make([]byte, 480*8) // 10 ms @ 48 kHz stereo float32
	// Drain initial CmdPlayVoice commands before timing.
	tb.callback(out, nil, 480)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tb.callback(out, nil, 480)
	}
}

func TestPlayStreamResampling(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// 24000 Hz mono sine (1000 frames = ~41.67 ms -> ~2000 frames @ 48 kHz).
	srcFrames := 1000
	raw := make([]byte, srcFrames*4)
	for i := range srcFrames {
		s := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/24000.0))
		binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(s))
	}
	format := pcm.Format{Channels: 1, BitsPerSample: 32, SampleRate: 24000}
	p := DefaultPlayParams()
	vid, err := eng.PlayStream(format, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}, p)
	if err != nil {
		t.Fatalf("PlayStream: %v", err)
	}

	// Wait briefly for stream worker to push frames into the ring.
	time.Sleep(10 * time.Millisecond)

	totalNonZero := 0
	finished := false
	for range 30 {
		l, _ := renderFrames(tb, 480)
		for _, s := range l {
			if math.Abs(float64(s)) > 1e-4 {
				totalNonZero++
			}
		}
		for _, id := range eng.Update() {
			if id == vid {
				finished = true
			}
		}
		if finished {
			break
		}
		if totalNonZero == 0 {
			time.Sleep(2 * time.Millisecond)
		}
	}
	if !finished {
		t.Fatalf("resampled stream did not finish")
	}
	// At 24 kHz -> 48 kHz (2x ratio), ~2000 output frames should be rendered,
	// well above the 1000 source frames that a 1:1 copy would produce.
	if totalNonZero < 1700 {
		t.Fatalf("resampled stream non-zero frames = %d, want >= 1700", totalNonZero)
	}
}

func TestSetBusSendSmoothFadeOut(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	sfx, err := eng.CreateBus(BusConfig{Name: "SFX", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(SFX): %v", err)
	}
	aux, err := eng.CreateBus(BusConfig{Name: "Aux", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(Aux): %v", err)
	}
	if err := eng.SetBusSend(sfx, 0, aux, 1.0, false, 0); err != nil {
		t.Fatalf("SetBusSend(on): %v", err)
	}

	// Constant DC-like sine on SFX.
	buf := makeSineBuffer("tone", 48000, 4800, 440, 0.5, false)
	p := DefaultPlayParams()
	p.Bus = sfx
	p.Loop = true
	if _, err := eng.Play(buf, p); err != nil {
		t.Fatalf("Play: %v", err)
	}
	renderFrames(tb, 480)

	// Fade out the aux send over 20 ms (960 frames); the first 10 ms block must
	// still deliver non-zero energy to aux rather than cutting immediately.
	if err := eng.SetBusSend(sfx, 0, aux, 0.0, false, 20*time.Millisecond); err != nil {
		t.Fatalf("SetBusSend(fadeout): %v", err)
	}
	renderFrames(tb, 480)
	mid := eng.BusMetrics(aux)
	if mid.PeakL < 0.05 {
		t.Fatalf("Aux peak mid-fade = %f, want >= 0.05 (fade-out was cut immediately)", mid.PeakL)
	}

	// After the 20 ms ramp completes, aux must be silent.
	renderFrames(tb, 480)
	renderFrames(tb, 480)
	end := eng.BusMetrics(aux)
	if end.PeakL > 1e-4 {
		t.Fatalf("Aux peak after fade = %f, want ~0", end.PeakL)
	}
}

func peakSlice(buf []float32) float32 {
	var peak float32
	for _, s := range buf {
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
	}
	return peak
}

func TestPlayDuringPauseOnPausedBus(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	uiBus, err := eng.CreateBus(BusConfig{Name: "UI", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus: %v", err)
	}
	if err := eng.SetBusPaused(uiBus, true); err != nil {
		t.Fatalf("SetBusPaused(uiBus): %v", err)
	}
	if err := eng.SetBusPaused(MasterBus, true); err != nil {
		t.Fatalf("SetBusPaused(Master): %v", err)
	}

	buf := makeSineBuffer("click", 48000, 4800, 440, 0.5, false)

	// Normal voice on paused bus must remain silent.
	normal := DefaultPlayParams()
	normal.Bus = uiBus
	normal.Loop = true
	if _, err := eng.Play(buf, normal); err != nil {
		t.Fatalf("Play(normal): %v", err)
	}
	l, _ := renderFrames(tb, 480)
	if peakSlice(l) > 1e-6 {
		t.Fatalf("normal voice on paused bus produced peak %f, want 0", peakSlice(l))
	}

	// Voice with PlayDuringPause must be heard even when both its bus and parent are paused.
	bg := DefaultPlayParams()
	bg.Bus = uiBus
	bg.Loop = true
	bg.PlayDuringPause = true
	if _, err := eng.Play(buf, bg); err != nil {
		t.Fatalf("Play(PlayDuringPause): %v", err)
	}
	l, _ = renderFrames(tb, 480)
	if peakSlice(l) < 0.1 {
		t.Fatalf("PlayDuringPause voice produced peak %f, want >= 0.1", peakSlice(l))
	}
}

func TestPlayExplicitZeroPan(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	buf := makeSineBuffer("far", 48000, 4800, 440, 0.8, false)
	p := DefaultPlayParams()
	p.HasExplicitPan = true
	p.PanL = 0
	p.PanR = 0
	if _, err := eng.Play(buf, p); err != nil {
		t.Fatalf("Play: %v", err)
	}
	l, r := renderFrames(tb, 480)
	if peakSlice(l) > 1e-6 || peakSlice(r) > 1e-6 {
		t.Fatalf("HasExplicitPan(0, 0) produced peak L=%f R=%f, want 0", peakSlice(l), peakSlice(r))
	}
}

func TestSetEffectParamBuiltinDSP(t *testing.T) {
	// Compile-time check that all built-in dsp processors satisfy ParamSetter.
	var (
		_ ParamSetter = (*dsp.SVF)(nil)
		_ ParamSetter = (*dsp.Biquad)(nil)
		_ ParamSetter = (*dsp.StereoDelay)(nil)
		_ ParamSetter = (*dsp.Compressor)(nil)
		_ ParamSetter = (*dsp.Limiter)(nil)
		_ ParamSetter = (*dsp.Reverb)(nil)
	)

	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	bus, err := eng.CreateBus(BusConfig{Name: "FX", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus: %v", err)
	}
	flt := dsp.NewSVF(48000, dsp.LowPass, 18000, dsp.DefaultQ, 0)
	flt.SetSmoothingMs(0)
	if err := eng.AddEffect(bus, flt); err != nil {
		t.Fatalf("AddEffect: %v", err)
	}

	if err := eng.SetEffectParam(bus, 0, dsp.ParamFilterCutoff, 300); err != nil {
		t.Fatalf("SetEffectParam: %v", err)
	}
	renderFrames(tb, 480)
	if flt.Cutoff() != 300 {
		t.Fatalf("SVF cutoff after SetEffectParam = %v, want 300", flt.Cutoff())
	}
}

func TestSetBusSendFadeOutClearsTopologyEdge(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	busA, err := eng.CreateBus(BusConfig{Name: "A", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(A): %v", err)
	}
	busB, err := eng.CreateBus(BusConfig{Name: "B", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(B): %v", err)
	}

	if err := eng.SetBusSend(busA, 0, busB, 0.5, false, 0); err != nil {
		t.Fatalf("SetBusSend(A->B): %v", err)
	}
	renderFrames(tb, 480)

	// Fade out A -> B over 10 ms (480 frames).
	if err := eng.SetBusSend(busA, 0, busB, 0.0, false, 10*time.Millisecond); err != nil {
		t.Fatalf("SetBusSend(A->B fadeout): %v", err)
	}
	renderFrames(tb, 480)
	renderFrames(tb, 480)

	// Once the fade-out completes, reversing the send (B -> A) must not report a cycle.
	if err := eng.SetBusSend(busB, 0, busA, 0.5, false, 0); err != nil {
		t.Fatalf("SetBusSend(B->A) after A->B fadeout failed: %v", err)
	}
}

type switchableDevice struct {
	id       moho.DeviceID
	callback moho.DataCallback
	mu       sync.Mutex
	stop     chan struct{}
	done     chan struct{}
	stopped  atomic.Bool
	closed   atomic.Bool
	onEvent  func(string)
	startErr error
}

func (d *switchableDevice) Start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.startErr != nil {
		return d.startErr
	}
	if d.onEvent != nil {
		d.onEvent("start:" + string(d.id))
	}
	if d.callback != nil {
		d.stop = make(chan struct{})
		d.done = make(chan struct{})
		stop, done := d.stop, d.done
		go func() {
			defer close(done)
			out := make([]byte, 480*8)
			ticker := time.NewTicker(2 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					d.callback(out, nil, 480)
				}
			}
		}()
	}
	return nil
}

func (d *switchableDevice) Stop() error {
	d.mu.Lock()
	done := d.done
	if done != nil {
		close(d.stop)
		d.done = nil
	}
	d.mu.Unlock()
	if done != nil {
		<-done
	}
	if d.stopped.CompareAndSwap(false, true) && d.onEvent != nil {
		d.onEvent("stop:" + string(d.id))
	}
	return nil
}

func (d *switchableDevice) Close() error {
	_ = d.Stop()
	if d.closed.CompareAndSwap(false, true) && d.onEvent != nil {
		d.onEvent("close:" + string(d.id))
	}
	return nil
}

type switchableBackend struct {
	mu          sync.Mutex
	playback    []moho.DeviceInfo
	openedCfgs  []moho.DeviceConfig
	events      []string
	failOpenFor moho.DeviceID
}

func (b *switchableBackend) Init() error { return nil }
func (b *switchableBackend) Close() error { return nil }

func (b *switchableBackend) ListDevices() ([]moho.DeviceInfo, []moho.DeviceInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return nil, append([]moho.DeviceInfo(nil), b.playback...), nil
}

func (b *switchableBackend) record(ev string) {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
}

func (b *switchableBackend) Open(cfg moho.DeviceConfig, cb moho.DataCallback) (moho.Device, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failOpenFor != "" && cfg.OutputID == b.failOpenFor {
		return nil, errors.New("device unavailable")
	}
	b.openedCfgs = append(b.openedCfgs, cfg)
	return &switchableDevice{
		id:       cfg.OutputID,
		callback: cb,
		onEvent:  b.record,
	}, nil
}

func TestEngineSwitchOutputDevice(t *testing.T) {
	var disconnectErr atomic.Pointer[error]
	backend := &switchableBackend{
		playback: []moho.DeviceInfo{
			{ID: "speakers", Name: "Desk Speakers"},
			{ID: "headphones", Name: "USB Headphones"},
		},
		failOpenFor: "broken",
	}

	eng, err := NewWithBackend(
		backend,
		WithSampleRate(48000),
		WithPeriodMillis(10),
		WithAppName("moho-test"),
		WithStreamName("game-audio"),
		WithOutputDevice("speakers"),
		WithOnDisconnect(func(err error) { disconnectErr.Store(&err) }),
	)
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// Verify initial options propagated to backend.Open.
	backend.mu.Lock()
	if len(backend.openedCfgs) != 1 {
		backend.mu.Unlock()
		t.Fatalf("openedCfgs = %d, want 1", len(backend.openedCfgs))
	}
	initCfg := backend.openedCfgs[0]
	backend.mu.Unlock()
	if initCfg.OutputID != "speakers" || !initCfg.PlaybackOnly || initCfg.OnDisconnect == nil {
		t.Fatalf("initial DeviceConfig = %+v, want OutputID=speakers PlaybackOnly=true OnDisconnect!=nil", initCfg)
	}

	// Verify ListOutputDevices delegates to backend.ListDevices.
	devs, err := eng.ListOutputDevices()
	if err != nil {
		t.Fatalf("ListOutputDevices: %v", err)
	}
	if len(devs) != 2 || devs[0].ID != "speakers" || devs[1].ID != "headphones" {
		t.Fatalf("ListOutputDevices = %+v, want speakers and headphones", devs)
	}

	// Create bus + DSP effect + looping voice before switching devices.
	sfx, err := eng.CreateBus(BusConfig{Name: "SFX", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus: %v", err)
	}
	if err := eng.AddEffect(sfx, dsp.NewSVF(48000, dsp.LowPass, 4000, dsp.DefaultQ, 0)); err != nil {
		t.Fatalf("AddEffect: %v", err)
	}
	buf := makeSineBuffer("loop", 48000, 4800, 440, 0.5, false)
	p := DefaultPlayParams()
	p.Bus = sfx
	p.Loop = true
	if _, err := eng.Play(buf, p); err != nil {
		t.Fatalf("Play: %v", err)
	}

	// Wait for active rendering on initial device.
	deadline := time.Now().Add(time.Second)
	for eng.BusMetrics(sfx).RMS < 0.05 {
		if time.Now().After(deadline) {
			t.Fatalf("initial device did not render SFX audio (RMS=%v)", eng.BusMetrics(sfx).RMS)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Hot-swap output device while audio callbacks are running.
	if err := eng.SwitchOutputDevice("headphones"); err != nil {
		t.Fatalf("SwitchOutputDevice(headphones): %v", err)
	}

	cbBefore := eng.Diagnostics().Callbacks
	deadline = time.Now().Add(time.Second)
	for eng.Diagnostics().Callbacks < cbBefore+5 {
		if time.Now().After(deadline) {
			t.Fatalf("new device did not advance callbacks: before=%d now=%d", cbBefore, eng.Diagnostics().Callbacks)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rms := eng.BusMetrics(sfx).RMS; rms < 0.05 {
		t.Fatalf("SFX RMS after SwitchOutputDevice = %v, want >= 0.05", rms)
	}
	if rms := eng.BusMetrics(MasterBus).RMS; rms < 0.05 {
		t.Fatalf("Master RMS after SwitchOutputDevice = %v, want >= 0.05", rms)
	}

	// Verify device lifecycle ordering and preserved DeviceConfig fields.
	backend.mu.Lock()
	events := append([]string(nil), backend.events...)
	secondCfg := backend.openedCfgs[1]
	backend.mu.Unlock()
	wantEvents := []string{"start:speakers", "stop:speakers", "close:speakers", "start:headphones"}
	if len(events) != len(wantEvents) {
		t.Fatalf("lifecycle events = %v, want %v", events, wantEvents)
	}
	for i := range wantEvents {
		if events[i] != wantEvents[i] {
			t.Fatalf("lifecycle events[%d] = %q, want %q (all=%v)", i, events[i], wantEvents[i], events)
		}
	}
	if secondCfg.OutputID != "headphones" || secondCfg.SampleRate != 48000 || secondCfg.PeriodMillis != 10 ||
		secondCfg.AppName != "moho-test" || secondCfg.PlaybackStreamName != "game-audio" ||
		!secondCfg.PlaybackOnly || secondCfg.OnDisconnect == nil {
		t.Fatalf("switched DeviceConfig = %+v, fields not preserved", secondCfg)
	}

	// Verify OnDisconnect callback works through the switched device config.
	simErr := errors.New("headphones unplugged")
	secondCfg.OnDisconnect(simErr)
	if got := disconnectErr.Load(); got == nil || *got != simErr {
		t.Fatalf("OnDisconnect got %v, want %v", got, simErr)
	}

	// Failed switch returns an error, and a subsequent switch recovers cleanly.
	if err := eng.SwitchOutputDevice("broken"); err == nil {
		t.Fatal("SwitchOutputDevice(broken) expected error, got nil")
	}
	if err := eng.SwitchOutputDevice("speakers"); err != nil {
		t.Fatalf("SwitchOutputDevice(speakers) recovery failed: %v", err)
	}

	// Operations after Close must fail cleanly.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := eng.ListOutputDevices(); err == nil {
		t.Fatal("ListOutputDevices after Close expected error")
	}
	if err := eng.SwitchOutputDevice("headphones"); err == nil {
		t.Fatal("SwitchOutputDevice after Close expected error")
	}
}

func TestStartFrameAndLoopedStartFrame(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// Buffer of 1000 frames: [0..499] = 0.0, [500..999] = 0.5.
	buf := &SoundBuffer{
		Name:       "step",
		SampleRate: 48000,
		Left:       make([]float32, 1000),
	}
	for i := 500; i < 1000; i++ {
		buf.Left[i] = 0.5
	}

	p := DefaultPlayParams()
	p.HasExplicitPan = true
	p.PanL = 1.0
	p.PanR = 1.0
	p.StartFrame = 500
	vid, err := eng.Play(buf, p)
	if err != nil {
		t.Fatalf("Play(StartFrame=500): %v", err)
	}

	// First 480-frame block should immediately hit the 0.5 region.
	l, _ := renderFrames(tb, 480)
	if peak := peakSlice(l); peak < 0.4 {
		t.Fatalf("StartFrame=500 first block peak = %v, want >= 0.4", peak)
	}
	// Only 20 frames remain, so the second block finishes the voice.
	renderFrames(tb, 480)
	finished := eng.Update()
	found := false
	for _, id := range finished {
		if id == vid {
			found = true
		}
	}
	if !found {
		t.Fatalf("StartFrame=500 voice %d did not finish after 500 frames, got %v", vid, finished)
	}

	// Out-of-range StartFrame clamps cleanly to [0, Frames-1].
	pClamp := p
	pClamp.StartFrame = 9999
	vClamp, err := eng.Play(buf, pClamp)
	if err != nil {
		t.Fatalf("Play(StartFrame=9999): %v", err)
	}
	renderFrames(tb, 480)
	found = false
	for _, id := range eng.Update() {
		if id == vClamp {
			found = true
		}
	}
	if !found {
		t.Fatalf("clamped StartFrame=9999 voice %d did not finish on first block", vClamp)
	}

	// Looped buffer with LoopPoints [200, 600): [0..399] = 0.0, [400..599] = 0.5.
	// StartFrame=800 wraps into 200 + (800-200)%400 = 400 (the 0.5 region).
	loopBuf := &SoundBuffer{
		Name:       "loop_step",
		SampleRate: 48000,
		Left:       make([]float32, 800),
	}
	for i := 400; i < 600; i++ {
		loopBuf.Left[i] = 0.5
	}
	pLoop := DefaultPlayParams()
	pLoop.HasExplicitPan = true
	pLoop.PanL = 1.0
	pLoop.PanR = 1.0
	pLoop.Loop = true
	pLoop.LoopStartFrame = 200
	pLoop.LoopEndFrame = 600
	pLoop.StartFrame = 800
	if _, err := eng.Play(loopBuf, pLoop); err != nil {
		t.Fatalf("Play(loop StartFrame=800): %v", err)
	}
	l, _ = renderFrames(tb, 480)
	if peak := peakSlice(l); peak < 0.4 {
		t.Fatalf("looped StartFrame=800 first block peak = %v, want >= 0.4", peak)
	}
}

func TestSetVoiceBusPriorityAndPaused(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(2))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	busA, err := eng.CreateBus(BusConfig{Name: "Proximity", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(A): %v", err)
	}
	busB, err := eng.CreateBus(BusConfig{Name: "Radio", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(B): %v", err)
	}

	buf := makeSineBuffer("voice", 48000, 4800, 440, 0.5, false)

	// 1. SetVoiceBus reroutes a playing voice between buses.
	p1 := DefaultPlayParams()
	p1.Bus = busA
	p1.Priority = 1
	p1.Loop = true
	v1, err := eng.Play(buf, p1)
	if err != nil {
		t.Fatalf("Play(v1): %v", err)
	}
	renderFrames(tb, 480)
	if eng.BusMetrics(busA).RMS < 0.1 || eng.BusMetrics(busB).RMS > 1e-6 {
		t.Fatalf("before SetVoiceBus: A=%.4f B=%.4f", eng.BusMetrics(busA).RMS, eng.BusMetrics(busB).RMS)
	}
	if err := eng.SetVoiceBus(v1, BusID(99)); !errors.Is(err, ErrInvalidBus) {
		t.Fatalf("SetVoiceBus(invalid) = %v, want ErrInvalidBus", err)
	}
	if err := eng.SetVoiceBus(v1, busB); err != nil {
		t.Fatalf("SetVoiceBus(busB): %v", err)
	}
	renderFrames(tb, 480)
	if eng.BusMetrics(busA).RMS > 1e-6 || eng.BusMetrics(busB).RMS < 0.1 {
		t.Fatalf("after SetVoiceBus: A=%.4f B=%.4f", eng.BusMetrics(busA).RMS, eng.BusMetrics(busB).RMS)
	}

	// 2. SetVoicePaused pauses with 5 ms fade-out and resumes cleanly.
	eng.SetVoicePaused(v1, true)
	// First 10 ms block contains the 5 ms anti-click ramp down to silence.
	renderFrames(tb, 480)
	// Subsequent block must be completely silent while keeping the voice alive.
	renderFrames(tb, 480)
	if rms := eng.BusMetrics(busB).RMS; rms > 1e-6 {
		t.Fatalf("paused voice busB RMS = %v, want 0", rms)
	}
	if finished := eng.Update(); len(finished) != 0 {
		t.Fatalf("paused voice unexpectedly finished: %v", finished)
	}
	eng.SetVoicePaused(v1, false)
	renderFrames(tb, 480)
	renderFrames(tb, 480)
	if rms := eng.BusMetrics(busB).RMS; rms < 0.1 {
		t.Fatalf("resumed voice busB RMS = %v, want >= 0.1", rms)
	}

	// 3. SetVoicePriority updates stealing order (pool size is 2).
	p2 := DefaultPlayParams()
	p2.Bus = busA
	p2.Priority = 5
	p2.Loop = true
	v2, err := eng.Play(buf, p2)
	if err != nil {
		t.Fatalf("Play(v2): %v", err)
	}
	// Raise v1 above v2 so v2 becomes the steal victim.
	eng.SetVoicePriority(v1, 10)
	renderFrames(tb, 480)

	p3 := DefaultPlayParams()
	p3.Bus = busA
	p3.Priority = 6
	p3.Loop = true
	v3, err := eng.Play(buf, p3)
	if err != nil {
		t.Fatalf("Play(v3): %v", err)
	}
	for range 2 {
		renderFrames(tb, 480)
	}
	finished := eng.Update()
	foundV2 := false
	for _, id := range finished {
		if id == v2 {
			foundV2 = true
		}
		if id == v1 || id == v3 {
			t.Fatalf("wrong voice stolen: finished=%v (v1=%d v2=%d v3=%d)", finished, v1, v2, v3)
		}
	}
	if !foundV2 {
		t.Fatalf("expected v2 (%d) to be stolen after raising v1 priority, got %v", v2, finished)
	}
}

func TestPlayLiveStreamAndUnderrunSmoothing(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// Parameter validation.
	ring := moho.NewFramedPCMRing(4096, 4)
	if _, err := eng.PlayLiveStream(48000, 1, nil, DefaultPlayParams()); err == nil {
		t.Fatal("PlayLiveStream(nil ring) expected error")
	}
	if _, err := eng.PlayLiveStream(0, 1, &ring, DefaultPlayParams()); err == nil {
		t.Fatal("PlayLiveStream(0 rate) expected error")
	}
	if _, err := eng.PlayLiveStream(48000, 3, &ring, DefaultPlayParams()); err == nil {
		t.Fatal("PlayLiveStream(3 ch) expected error")
	}

	p := DefaultPlayParams()
	p.HasExplicitPan = true
	p.PanL = 1.0
	p.PanR = 1.0
	vid, err := eng.PlayLiveStream(48000, 1, &ring, p)
	if err != nil {
		t.Fatalf("PlayLiveStream: %v", err)
	}

	writeConst := func(frames int, val float32) {
		raw := make([]byte, frames*4)
		bits := math.Float32bits(val)
		for i := range frames {
			binary.LittleEndian.PutUint32(raw[i*4:], bits)
		}
		if n := ring.WriteBytes(raw); n != len(raw) {
			t.Fatalf("ring.WriteBytes = %d, want %d", n, len(raw))
		}
	}

	maxDelta := func(s []float32) float32 {
		var md float32
		for i := 1; i < len(s); i++ {
			d := s[i] - s[i-1]
			if d < 0 {
				d = -d
			}
			if d > md {
				md = d
			}
		}
		return md
	}

	// Feed 600 frames of constant 0.5: block 1 consumes 480, block 2 underruns after 120.
	writeConst(600, 0.5)
	l1, _ := renderFrames(tb, 480)
	if peak := peakSlice(l1); peak < 0.4 {
		t.Fatalf("live stream block 1 peak = %v, want >= 0.4", peak)
	}
	if st := eng.Diagnostics().StreamStarves; st != 0 {
		t.Fatalf("StreamStarves after full block = %d, want 0", st)
	}

	// Block 2 hits partial underrun -> must fade out smoothly (no 0.5 -> 0.0 step click).
	l2, _ := renderFrames(tb, 480)
	if st := eng.Diagnostics().StreamStarves; st == 0 {
		t.Fatal("expected StreamStarves > 0 on partial underrun")
	}
	if md := maxDelta(l2); md > 0.05 {
		t.Fatalf("underrun fade-out max sample step = %v, want <= 0.05 (click detected)", md)
	}

	// Empty standby blocks settle to silence while keeping the live voice alive.
	renderFrames(tb, 480)
	l4, _ := renderFrames(tb, 480)
	if peak := peakSlice(l4); peak > 1e-5 {
		t.Fatalf("empty live stream peak = %v, want ~0", peak)
	}
	if finished := eng.Update(); len(finished) != 0 {
		t.Fatalf("live stream should not self-terminate on underrun: %v", finished)
	}

	// Resume data -> must fade in smoothly without a step click.
	writeConst(960, 0.5)
	l5, _ := renderFrames(tb, 480)
	if md := maxDelta(l5); md > 0.05 {
		t.Fatalf("underrun fade-in max sample step = %v, want <= 0.05 (click detected)", md)
	}
	if peak := peakSlice(l5); peak < 0.4 {
		t.Fatalf("resumed live stream peak = %v, want >= 0.4", peak)
	}

	// StopVoice terminates the voice while caller retains ownership of ring.
	eng.StopVoice(vid)
	renderFrames(tb, 480)
	found := false
	for _, id := range eng.Update() {
		if id == vid {
			found = true
		}
	}
	if !found {
		t.Fatalf("stopped live voice %d not reported by Update()", vid)
	}
	writeConst(16, 0.25)
	if ring.Len() == 0 {
		t.Fatal("external ring unusable after StopVoice")
	}
}

type trackingReadCloser struct {
	*bytes.Reader
	closes *atomic.Int32
}

func (r *trackingReadCloser) Close() error {
	r.closes.Add(1)
	return nil
}

func TestPlayStreamAudioWAVAndOggOpus(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithSampleRate(48000), WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	if _, err := eng.PlayStreamAudio(nil, DefaultPlayParams()); err == nil {
		t.Fatal("PlayStreamAudio(nil) expected error")
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"WAV", buildTestWAV(1920, 48000, 0, 0)},
		{"OggOpus", buildTestOggOpusAsset(t, "0", "0")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var closes atomic.Int32
			vid, err := eng.PlayStreamAudio(func() (io.ReadCloser, error) {
				return &trackingReadCloser{Reader: bytes.NewReader(tc.data), closes: &closes}, nil
			}, DefaultPlayParams())
			if err != nil {
				t.Fatalf("PlayStreamAudio(%s): %v", tc.name, err)
			}

			time.Sleep(15 * time.Millisecond)
			var maxSample float32
			finished := false
			for range 40 {
				l, _ := renderFrames(tb, 480)
				if p := peakSlice(l); p > maxSample {
					maxSample = p
				}
				for _, id := range eng.Update() {
					if id == vid {
						finished = true
					}
				}
				if finished {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if maxSample < 0.1 {
				t.Fatalf("PlayStreamAudio(%s) maxSample = %v, want >= 0.1", tc.name, maxSample)
			}
			if !finished {
				t.Fatalf("PlayStreamAudio(%s) voice %d did not finish", tc.name, vid)
			}
			// Wait briefly for stream worker defer closeReader to complete.
			deadline := time.Now().Add(time.Second)
			for closes.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(2 * time.Millisecond)
			}
			if closes.Load() != 1 {
				t.Fatalf("PlayStreamAudio(%s) underlying Close calls = %d, want 1", tc.name, closes.Load())
			}
		})
	}

	// Invalid bus must still close the probed source reader cleanly.
	var errCloses atomic.Int32
	badParams := DefaultPlayParams()
	badParams.Bus = BusID(99)
	if _, err := eng.PlayStreamAudio(func() (io.ReadCloser, error) {
		return &trackingReadCloser{Reader: bytes.NewReader(cases[0].data), closes: &errCloses}, nil
	}, badParams); !errors.Is(err, ErrInvalidBus) {
		t.Fatalf("PlayStreamAudio(invalid bus) = %v, want ErrInvalidBus", err)
	}
	if errCloses.Load() != 1 {
		t.Fatalf("failed PlayStreamAudio source Close calls = %d, want 1", errCloses.Load())
	}
}
