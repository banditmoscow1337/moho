# moho

[![Go Reference](https://pkg.go.dev/badge/github.com/banditmoscow1337/moho.svg)](https://pkg.go.dev/github.com/banditmoscow1337/moho)
[![CI](https://github.com/banditmoscow1337/moho/actions/workflows/ci.yml/badge.svg)](https://github.com/banditmoscow1337/moho/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Cross-platform, CGO-free Go audio library powered by [`purego`](https://github.com/ebitengine/purego) for native OS audio I/O (CoreAudio on macOS, PulseAudio/ALSA on Linux, WASAPI on Windows).

## Packages

| Package | Purpose | External Dependencies |
| :--- | :--- | :--- |
| `github.com/banditmoscow1337/moho` | Native float32 PCM I/O (`Backend`, `Device`), lock-free frame-aligned `PCMRing`, reconnect/output stats interfaces | `purego` |
| `github.com/banditmoscow1337/moho/voice` | Full-duplex VoIP `Engine`, `JitterBuffer` (`PopWithStatus`), PCM worker pipeline, timing histograms | `moho`, `moho/voicebuf` |
| `github.com/banditmoscow1337/moho/opus` | Optional `voice.CodecFactory` backed by `pion/opus` | `pion/opus` |
| `github.com/banditmoscow1337/moho/mixer` | Playback-only sound/music `Driver` with voice priority, streaming, 8/16/24/32-bit float PCM and `slog` diagnostics | `moho` |
| `github.com/banditmoscow1337/moho/decode` | WAV (8/16/24-bit PCM, IEEE float32, `WAVE_FORMAT_EXTENSIBLE`) and MP3 file decoders | `moho/mixer`, `go-mp3` |
| `github.com/banditmoscow1337/moho/voicebuf` | Pooled wire buffers for zero-copy P2P ingress/egress | stdlib |
| `github.com/banditmoscow1337/moho/pcm` | Zero-alloc float32 PCM mixing, linear/dB gain, click-free `GainRamp`, stereo pan/balance, per-channel ops, and hard/soft clipping | stdlib |

## Quick Start

### Game Sound Mixer

```go
driver, err := mixer.New(32,
	mixer.WithAppName("my-game"),
	mixer.WithStreamName("Game Audio"),
)
if err != nil {
	log.Fatal(err)
}
defer driver.Close()

// Call driver.Update() once per game tick to reclaim finished voices.
```

### Real-Time VoIP Engine

```go
engine := voice.NewEngine(opus.NewFactory())
defer engine.Cleanup()

if err := engine.AddPeer("peer-1"); err != nil {
	log.Fatal(err)
}
if err := engine.Start(func(packet []byte) {
	// Copy packet before returning and send over your transport.
}); err != nil {
	log.Fatal(err)
}
```

## Build Tags & Testing

- `-tags moho_noaudio`: compiles stub backend and codec factory for headless environments or tests without OS audio libraries.
- Unsupported platforms (e.g. `freebsd`, `linux/arm`, `linux/riscv64`) compile cleanly with a fallback backend returning an unsupported-platform error.

```bash
go test -race ./...
go test -tags moho_noaudio ./...
go test -bench=. -benchmem ./pcm ./voice ./mixer
```
