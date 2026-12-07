//go:build windows && (amd64 || arm64) && !moho_noaudio

package moho

import "testing"

func TestNativeInventory(t *testing.T) {
	b := &wasapiBackend{}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, _, err := b.ListDevices(); err != nil {
		t.Fatal(err)
	}
}

func TestWASAPICaptureOnlyConfigValidation(t *testing.T) {
	b := &wasapiBackend{}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.Open(DeviceConfig{
		SampleRate: 48000, Channels: 1, PeriodMillis: 20,
		PlaybackOnly: true, CaptureOnly: true,
	}, func(_, _ []byte, _ uint32) {}); err == nil {
		t.Fatal("expected error for mutually exclusive PlaybackOnly and CaptureOnly")
	}
}
