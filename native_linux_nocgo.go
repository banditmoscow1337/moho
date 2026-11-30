//go:build linux && (amd64 || arm64) && !moho_noaudio && !cgo

package moho

const pulseCallbackSupported = true
