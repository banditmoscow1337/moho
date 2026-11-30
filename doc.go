// Package moho provides cross-platform, CGO-free native audio I/O powered by
// purego (CoreAudio on macOS, PulseAudio/ALSA on Linux, and WASAPI on Windows).
//
// Audio callbacks exchange interleaved little-endian float32 PCM buffers via
// [DataCallback]. The package also provides [PCMRing], a lock-free
// single-producer single-consumer frame-aligned ring buffer, and optional
// telemetry interfaces ([OutputStatsProvider], [ReconnectStatsProvider]).
//
// Building with -tags moho_noaudio compiles a stub backend that returns an
// error on device operations without loading OS audio libraries. Unsupported
// OS/architecture targets compile cleanly with a fallback backend.
package moho
