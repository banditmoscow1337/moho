# moho

[![Go Reference](https://pkg.go.dev/badge/github.com/banditmoscow1337/moho.svg)](https://pkg.go.dev/github.com/banditmoscow1337/moho)
[![CI](https://github.com/banditmoscow1337/moho/actions/workflows/ci.yml/badge.svg)](https://github.com/banditmoscow1337/moho/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Cross-platform, CGO-free Go audio library powered by [`purego`](https://github.com/ebitengine/purego) for native OS audio I/O (CoreAudio on macOS, PulseAudio/ALSA on Linux, WASAPI on Windows).

## Packages

| Package | Purpose | External Dependencies |
| :--- | :--- | :--- |
| `github.com/banditmoscow1337/moho` | Native float32 PCM I/O (`Backend`, `Device`), lock-free frame-aligned `PCMRing`, reconnect/output stats interfaces | `purego` |
| `github.com/banditmoscow1337/moho/engine` | Real-time graph-based bus mixer (`Engine`, buses, aux sends, sidechain, per-voice SVF/ITD, lock-free command rings, preload cache) | `moho`, `moho/dsp`, `moho/pcm`, `moho/decode` |
| `github.com/banditmoscow1337/moho/dsp` | Zero-alloc planar stereo DSP processors (`SVF`, `Biquad`, `Compressor`, lookahead `Limiter`, `StereoDelay`, 8x8 FDN `Reverb`) | stdlib |
| `github.com/banditmoscow1337/moho/spatial` | Engine-independent 3D spatialization math (rolloff, cones, Doppler, ILD, Woodworth-Schlosberg ITD, head-shadow, air absorption, occlusion) | `moho/pcm` |
| `github.com/banditmoscow1337/moho/mixer` | Lightweight playback-only sound/music `Driver` (simpler alternative to `engine` when bus graphs and DSP chains are not needed) | `moho`, `moho/pcm` |
| `github.com/banditmoscow1337/moho/decode` | Streaming WAV (8/16/24-bit PCM, IEEE float32, `WAVE_FORMAT_EXTENSIBLE`, `smpl` loop points), MP3, and Ogg Opus decoders | `moho/pcm`, `go-mp3`, `pion/opus` |
| `github.com/banditmoscow1337/moho/voice` | Full-duplex VoIP `Engine`, `JitterBuffer` (`PopWithStatus`), PCM worker pipeline, timing histograms | `moho`, `moho/pcm`, `moho/voicebuf` |
| `github.com/banditmoscow1337/moho/opus` | Optional `voice.CodecFactory` backed by `pion/opus` with PLC support | `moho/voice`, `pion/opus` |
| `github.com/banditmoscow1337/moho/voicebuf` | Pooled wire buffers for zero-copy P2P ingress/egress | stdlib |
| `github.com/banditmoscow1337/moho/pcm` | Zero-alloc float32 PCM mixing, `Format`, linear/dB gain, click-free `GainRamp`, stereo pan/balance, per-channel ops, 4-point Hermite resampling, and clipping | stdlib |

## Quick Start

Use `moho/engine` when you need a bus graph, DSP effects, aux sends, sidechain ducking, or 3D spatialization. Use `moho/mixer` for lightweight playback-only sound effects and music without a DSP graph.

### Real-Time Audio Engine (Buses, DSP & 3D Spatialization)

```go
eng, err := engine.New(
	engine.WithAppName("my-game"),
	engine.WithStreamName("Game Audio"),
)
if err != nil {
	log.Fatal(err)
}
defer eng.Close()

sfxBus, _ := eng.CreateBus(engine.BusConfig{Name: "SFX", Parent: engine.MasterBus, Gain: 1.0})
reverbCfg := dsp.PresetHall
reverbCfg.WetOnly = true
revBus, _ := eng.CreateBus(engine.BusConfig{Name: "Reverb", Parent: engine.MasterBus, Gain: 0.4})
_ = eng.AddEffect(revBus, dsp.NewReverb(eng.SampleRate(), reverbCfg))
_ = eng.SetBusSend(sfxBus, 0, revBus, 0.25, false, 0)

// Preload decodes WAV, MP3, or Ogg Opus once and resamples to 48 kHz planar float32.
buf, err := eng.PreloadBytes("footstep", wavOrOpusBytes)
if err != nil {
	log.Fatal(err)
}

// Compute 3D spatial parameters (pan/ILD, ITD micro-delay, LPF, Doppler, reverb send).
sr := spatial.Compute(spatial.DefaultListener(), spatial.DefaultSource(), spatial.DefaultEnvironment(), eng.SampleRate())
params := engine.DefaultPlayParams()
params.Bus = sfxBus
params.HasExplicitPan = true
params.PanL, params.PanR = float64(sr.GainL), float64(sr.GainR)
params.LowPassCutoffHz = float64(sr.LowPassCutoffHz)
params.ITDLeftSamples, params.ITDRightSamples = sr.DelaySamplesL, sr.DelaySamplesR
params.Pitch = float64(sr.DopplerPitch)

vid, err := eng.Play(buf, params)
if err != nil {
	log.Fatal(err)
}

// Lock-free real-time DSP parameter update on the audio thread:
_ = eng.SetEffectParam(revBus, 0, dsp.ParamReverbDecayTime, 3.0)

// Call eng.Update() once per game tick to drain finished voice IDs.
_ = vid
_ = eng.Update()
```

### Lightweight Game Sound Mixer (`moho/mixer`)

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
go test -bench=. -benchmem ./pcm ./dsp ./engine ./voice ./mixer
```
