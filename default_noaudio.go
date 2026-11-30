//go:build moho_noaudio

package moho

import "errors"

var errAudioDisabled = errors.New("audio disabled by moho_noaudio")

type disabledBackend struct{}

func newDefaultBackend() Backend { return disabledBackend{} }

func (disabledBackend) Init() error { return errAudioDisabled }
func (disabledBackend) ListDevices() ([]DeviceInfo, []DeviceInfo, error) {
	return nil, nil, errAudioDisabled
}
func (disabledBackend) Open(DeviceConfig, DataCallback) (Device, error) {
	return nil, errAudioDisabled
}
func (disabledBackend) Close() error { return nil }
