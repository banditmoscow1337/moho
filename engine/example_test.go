package engine_test

import (
	"fmt"
	"time"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/dsp"
	"github.com/banditmoscow1337/moho/engine"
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
