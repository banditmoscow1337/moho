package engine

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/pcm"
	"github.com/banditmoscow1337/moho/spatial"
)

type stressBackend struct {
	callback moho.DataCallback
	dev      *stressDevice
}

func (b *stressBackend) Init() error { return nil }
func (b *stressBackend) ListDevices() ([]moho.DeviceInfo, []moho.DeviceInfo, error) {
	return nil, []moho.DeviceInfo{{ID: "stress", Name: "Stress Speaker"}}, nil
}
func (b *stressBackend) Open(_ moho.DeviceConfig, cb moho.DataCallback) (moho.Device, error) {
	b.callback = cb
	b.dev = &stressDevice{
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	return b.dev, nil
}
func (b *stressBackend) Close() error { return nil }

type stressDevice struct {
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	started  bool
}

func (d *stressDevice) Start() error { return nil }
func (d *stressDevice) Stop() error {
	d.stopOnce.Do(func() { close(d.stopCh) })
	if d.started {
		<-d.doneCh
	}
	return nil
}
func (d *stressDevice) Close() error { return nil }

func TestStress128VoicesStealingStreamingAndConcurrentClose(t *testing.T) {
	sb := &stressBackend{}
	eng, err := NewWithBackend(sb, WithMaxVoices(128), WithPeriodMillis(10))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}

	sfx, err := eng.CreateBus(BusConfig{Name: "SFX", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(SFX): %v", err)
	}
	weapons, err := eng.CreateBus(BusConfig{Name: "Weapons", Parent: sfx, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(Weapons): %v", err)
	}
	music, err := eng.CreateBus(BusConfig{Name: "Music", Parent: MasterBus, Gain: 0.9})
	if err != nil {
		t.Fatalf("CreateBus(Music): %v", err)
	}
	reverbAux, err := eng.CreateBus(BusConfig{Name: "ReverbAux", Parent: MasterBus, Gain: 1.0})
	if err != nil {
		t.Fatalf("CreateBus(ReverbAux): %v", err)
	}

	revCfg := dsp.PresetHall
	revCfg.WetOnly = true
	_ = eng.AddEffect(reverbAux, dsp.NewReverb(48000, revCfg))
	_ = eng.SetBusSend(sfx, 0, reverbAux, 0.3, false, 0)
	_ = eng.AddEffect(music, dsp.NewCompressor(48000, dsp.DefaultCompressorConfig()))
	_ = eng.SetBusSidechain(music, weapons)
	eng.SetGroupLimit("sfx", 64)

	// Start simulated audio callback thread with strict finite + [-1, +1] checks.
	var callbackErr sync.Mutex
	var firstErr error
	sb.dev.started = true
	go func() {
		defer close(sb.dev.doneCh)
		out := make([]byte, 480*8)
		for {
			select {
			case <-sb.dev.stopCh:
				return
			default:
				sb.callback(out, nil, 480)
				for i := 0; i < len(out); i += 4 {
					s := math.Float32frombits(binary.LittleEndian.Uint32(out[i:]))
					if math.IsNaN(float64(s)) || math.IsInf(float64(s), 0) || s > 1.0 || s < -1.0 {
						callbackErr.Lock()
						if firstErr == nil {
							firstErr = &sampleOutOfBoundsError{val: s}
						}
						callbackErr.Unlock()
						return
					}
				}
			}
		}
	}()

	// Prepare static and streaming test assets.
	buf := makeSineBuffer("stress_tone", 48000, 2400, 440, 0.25, false)
	streamRaw := make([]byte, 4800*4) // 100 ms 16-bit stereo
	for i := range 4800 {
		s := int16(10000 * math.Sin(2.0*math.Pi*220.0*float64(i)/48000.0))
		binary.LittleEndian.PutUint16(streamRaw[i*4:], uint16(s))
		binary.LittleEndian.PutUint16(streamRaw[i*4+2:], uint16(s))
	}
	streamFmt := pcm.Format{Channels: 2, BitsPerSample: 16, SampleRate: 48000}

	// Start 4 streaming voices on Music bus.
	for range 4 {
		sp := DefaultPlayParams()
		sp.Bus = music
		sp.Loop = true
		sp.Protected = true
		if _, err := eng.PlayStream(streamFmt, func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(streamRaw)), nil
		}, sp); err != nil {
			t.Fatalf("PlayStream: %v", err)
		}
	}

	// Start a live-stream voice fed concurrently (simulating VoIP PeerSink).
	liveRing := moho.NewFramedPCMRing(4096, 4)
	liveParams := DefaultPlayParams()
	liveParams.Bus = sfx
	liveParams.Protected = true
	if _, err := eng.PlayLiveStream(48000, 1, &liveRing, liveParams); err != nil {
		t.Fatalf("PlayLiveStream: %v", err)
	}
	liveStop := make(chan struct{})
	var liveWG sync.WaitGroup
	liveWG.Add(1)
	go func() {
		defer liveWG.Done()
		chunk := make([]byte, 480*4)
		for i := range 480 {
			s := float32(0.15 * math.Sin(2.0*math.Pi*330.0*float64(i)/48000.0))
			binary.LittleEndian.PutUint32(chunk[i*4:], math.Float32bits(s))
		}
		for {
			select {
			case <-liveStop:
				return
			default:
				_ = liveRing.WriteBytes(chunk)
				time.Sleep(500 * time.Microsecond)
			}
		}
	}()

	listener := spatial.DefaultListener()
	env := spatial.DefaultEnvironment()

	var wg sync.WaitGroup
	// Spawn 4 concurrent control goroutines hammering 128+ voices, spatial params, and bus gains.
	for worker := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			var ids []VoiceID
			for iter := range 60 {
				src := spatial.DefaultSource()
				angle := float64(w*60+iter) * 0.15
				src.Position = [3]float32{float32(math.Sin(angle) * 6), 0, float32(-math.Cos(angle) * 6)}
				sr := spatial.Compute(listener, src, env, 48000)

				p := DefaultPlayParams()
				if iter%2 == 0 {
					p.Bus = weapons
					p.Group = "sfx"
				} else {
					p.Bus = sfx
				}
				p.Priority = float32(iter % 10)
				p.Gain = 0.2
				p.PanL = float64(sr.GainL)
				p.PanR = float64(sr.GainR)
				p.Pitch = float64(sr.DopplerPitch)
				p.LowPassCutoffHz = float64(sr.LowPassCutoffHz)
				p.ITDLeftSamples = sr.DelaySamplesL
				p.ITDRightSamples = sr.DelaySamplesR
				p.StartFrame = (iter * 137) % buf.Frames()
				p.Loop = iter%3 == 0

				if vid, playErr := eng.Play(buf, p); playErr == nil {
					ids = append(ids, vid)
					eng.SetVoiceParams(vid, VoiceParams{
						HasGain:    true,
						Gain:       0.15,
						HasPitch:   true,
						Pitch:      0.9 + float64(iter%4)*0.1,
						HasLowPass: true,
						LowPassHz:  4000,
						HasITD:     true,
						ITDLeft:    sr.DelaySamplesL,
						ITDRight:   sr.DelaySamplesR,
					}, 5*time.Millisecond)
					if iter%4 == 0 {
						_ = eng.SetVoiceBus(vid, sfx)
						eng.SetVoicePriority(vid, float32(iter%12))
					}
					if iter%7 == 0 {
						eng.SetVoicePaused(vid, true)
						eng.SetVoicePaused(vid, false)
					}
				}
				if len(ids) > 8 && iter%5 == 0 {
					eng.FadeOutAndStop(ids[0], 5*time.Millisecond)
					ids = ids[1:]
				}
				_ = eng.SetBusGain(sfx, 0.7+float64(iter%3)*0.1, 5*time.Millisecond)
				_ = eng.BusMetrics(MasterBus)
				_ = eng.Update()
				time.Sleep(200 * time.Microsecond)
			}
		}(worker)
	}

	// Let stress workers run concurrently with the audio callback, then Close() while active.
	time.Sleep(15 * time.Millisecond)
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(liveStop)
	liveWG.Wait()
	wg.Wait()

	callbackErr.Lock()
	errCB := firstErr
	callbackErr.Unlock()
	if errCB != nil {
		t.Fatalf("audio callback produced invalid sample under 128-voice stress: %v", errCB)
	}
}

type sampleOutOfBoundsError struct {
	val float32
}

func (e *sampleOutOfBoundsError) Error() string {
	return "sample out of [-1, +1] or non-finite"
}
