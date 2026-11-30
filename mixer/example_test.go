package mixer_test

import (
	"fmt"

	"github.com/banditmoscow1337/moho"
	"github.com/banditmoscow1337/moho/mixer"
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
	driver, err := mixer.NewWithBackend(8, &stubBackend{},
		mixer.WithAppName("my-game"),
		mixer.WithStreamName("Game Audio"),
	)
	if err != nil {
		panic(err)
	}
	defer driver.Close()

	snd := &mixer.Sound{
		Name:       "click",
		Format:     mixer.PCMFormat{Channels: 1, BitsPerSample: 16, SampleRate: 48000},
		PCM:        []byte{0, 64},
		BaseVolume: 1,
	}
	id, err := driver.Play(snd, 1, false)
	if err != nil {
		panic(err)
	}
	fmt.Println(id > 0, driver.Update() == nil)
	// Output:
	// true true
}
