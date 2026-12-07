package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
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
