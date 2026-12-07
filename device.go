package moho

// DeviceID is an opaque identifier returned by a backend. The empty ID selects
// the system default. IDs are valid only for the backend that returned them.
type DeviceID string

// DeviceInfo describes an audio capture or playback endpoint discovered by a [Backend].
type DeviceInfo struct {
	ID   DeviceID
	Name string
}

// DeviceConfig describes the PCM format requested from a backend. Buffers in
// DataCallback are interleaved float32 PCM in little-endian byte order.
type DeviceConfig struct {
	InputID      DeviceID
	OutputID     DeviceID
	SampleRate   uint32
	Channels     uint32
	PeriodMillis uint32
	// PlaybackOnly opens an output without requiring a capture device.
	PlaybackOnly bool
	// CaptureOnly opens an input without requiring a playback device.
	// Mutually exclusive with PlaybackOnly.
	CaptureOnly bool
	// AppName identifies the application to OS audio servers (e.g. PulseAudio).
	// Defaults to "moho" when empty.
	AppName string
	// CaptureStreamName and PlaybackStreamName label OS audio streams.
	CaptureStreamName  string
	PlaybackStreamName string
	// OnDisconnect is called when a running device loses its native stream and
	// enters reconnect backoff. Callbacks must not block.
	OnDisconnect func(err error)
}

// DataCallback is invoked by a backend with borrowed interleaved float32 PCM
// buffers that remain valid until the callback returns. frameCount may differ
// from the requested period and must not be assumed to be an Opus frame.
// Callbacks from one device must be serialized, and the backend must stop
// callbacks before [Device.Stop] or [Device.Close] returns.
type DataCallback func(output, input []byte, frameCount uint32)

// Device represents an opened audio stream pair (or playback-only / capture-only stream).
// Implementations must guarantee that all [DataCallback] invocations have
// completed before Stop or Close returns.
type Device interface {
	Start() error
	Stop() error
	Close() error
}

// Backend owns the device inventory and any native audio context. Close must
// be called after all devices it created have been closed.
type Backend interface {
	Init() error
	ListDevices() (capture, playback []DeviceInfo, err error)
	Open(DeviceConfig, DataCallback) (Device, error)
	Close() error
}

// OutputStatsProvider is optionally implemented by native backends that track
// hardware render callbacks and output FIFO underruns.
type OutputStatsProvider interface {
	OutputStats() (callbacks, underruns, missingFrames uint64)
}

// ReconnectStatsProvider is optionally implemented by devices that recover
// from transient hardware disconnects.
type ReconnectStatsProvider interface {
	ReconnectStats() (reconnects, openFailures uint64, lastError string)
}

// NewDefaultBackend returns the platform's native audio backend.
func NewDefaultBackend() Backend {
	return newDefaultBackend()
}
