package engine_test

import (
	"fmt"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/engine"
	"github.com/banditmoscow1337/moho/spatial"
)

type stubBackend struct{}

func (*stubBackend) Init() error                                              { return nil }
func (*stubBackend) ListDevices() ([]moho.DeviceInfo, []moho.DeviceInfo, error) { return nil, nil, nil }
func (*stubBackend) Open(moho.DeviceConfig, moho.DataCallback) (moho.Device, error) {
	return &stubDevice{}, nil
}
func (*stubBackend) Close() error { return nil }

type stubDevice struct{}

func (*stubDevice) Start() error { return nil }
func (*stubDevice) Stop() error  { return nil }
func (*stubDevice) Close() error { return nil }

func ExampleNewWithBackend() {
	eng, err := engine.NewWithBackend(&stubBackend{},
		engine.WithAppName("my-game"),
		engine.WithStreamName("Game Audio"),
	)
	if err != nil {
		panic(err)
	}
	defer eng.Close()

	sfxBus, err := eng.CreateBus(engine.BusConfig{Name: "SFX", Parent: engine.MasterBus, Gain: 1.0})
	if err != nil {
		panic(err)
	}
	reverbCfg := dsp.PresetHall
	reverbCfg.WetOnly = true
	revBus, err := eng.CreateBus(engine.BusConfig{Name: "Reverb", Parent: engine.MasterBus, Gain: 0.4})
	if err != nil {
		panic(err)
	}
	if err := eng.AddEffect(revBus, dsp.NewReverb(eng.SampleRate(), reverbCfg)); err != nil {
		panic(err)
	}
	if err := eng.SetBusSend(sfxBus, 0, revBus, 0.25, false, 0); err != nil {
		panic(err)
	}
	if err := eng.SetEffectParam(revBus, 0, dsp.ParamReverbDecayTime, 2.0); err != nil {
		panic(err)
	}

	buf := &engine.SoundBuffer{
		Name:       "beep",
		SampleRate: eng.SampleRate(),
		Left:       []float32{0.5, 0.25, 0.0, -0.25},
	}
	params := engine.DefaultPlayParams()
	params.Bus = sfxBus
	vid, err := eng.Play(buf, params)
	if err != nil {
		panic(err)
	}
	eng.FadeOutAndStop(vid, 10*time.Millisecond)
	fmt.Println(vid > 0, len(eng.Update()) == 0)
	// Output:
	// true true
}

func ExampleEngine_PlayLiveStream() {
	eng, err := engine.NewWithBackend(&stubBackend{}, engine.WithSampleRate(48000))
	if err != nil {
		panic(err)
	}
	defer eng.Close()

	proxBus, err := eng.CreateBus(engine.BusConfig{Name: "VoiceProximity", Parent: engine.MasterBus, Gain: 1.0})
	if err != nil {
		panic(err)
	}
	radioBus, err := eng.CreateBus(engine.BusConfig{Name: "VoiceRadio", Parent: engine.MasterBus, Gain: 0.9})
	if err != nil {
		panic(err)
	}
	if err := eng.AddEffect(radioBus, dsp.NewSVF(eng.SampleRate(), dsp.BandPass, 1400, 1.4, 0)); err != nil {
		panic(err)
	}
	if err := eng.AddEffect(radioBus, dsp.NewDistortion(eng.SampleRate(), dsp.DistortionConfig{
		Drive:            5.0,
		Curve:            dsp.DistAsymmetric,
		DownsampleFactor: 4,
		BitDepth:         8,
		Wet:              0.7,
	})); err != nil {
		panic(err)
	}

	// Compute 3D spatial parameters for a teammate 4 m to the right.
	listener := spatial.DefaultListener()
	source := spatial.DefaultSource()
	source.Position = [3]float32{4, 0, -2}
	sr := spatial.Compute(listener, source, spatial.DefaultEnvironment(), eng.SampleRate())

	ring := moho.NewFramedPCMRing(4096, 4)
	params := engine.DefaultPlayParams()
	params.Bus = proxBus
	params.HasExplicitPan = true
	params.PanL = float64(sr.GainL)
	params.PanR = float64(sr.GainR)
	params.LowPassCutoffHz = float64(sr.LowPassCutoffHz)
	params.ITDLeftSamples = sr.DelaySamplesL
	params.ITDRightSamples = sr.DelaySamplesR

	vid, err := eng.PlayLiveStream(48000, 1, &ring, params)
	if err != nil {
		panic(err)
	}

	// Dynamically reroute teammate voice from 3D proximity to walkie-talkie radio.
	err = eng.SetVoiceBus(vid, radioBus)
	fmt.Println(vid > 0, err == nil)
	// Output:
	// true true
}
