//go:build !moho_noaudio && (!(darwin || linux || windows) || !(amd64 || arm64))

package moho

import "errors"

var errUnsupportedPlatform = errors.New("native audio unsupported on this platform")

type unsupportedBackend struct{}

func newDefaultBackend() Backend { return unsupportedBackend{} }

func (unsupportedBackend) Init() error { return errUnsupportedPlatform }
func (unsupportedBackend) ListDevices() ([]DeviceInfo, []DeviceInfo, error) {
	return nil, nil, errUnsupportedPlatform
}
func (unsupportedBackend) Open(DeviceConfig, DataCallback) (Device, error) {
	return nil, errUnsupportedPlatform
}
func (unsupportedBackend) Close() error { return nil }
