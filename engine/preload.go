package engine

import (
	"bytes"
	"errors"
	"io"
	"math"

	"github.com/banditmoscow1337/moho/decode"
	"github.com/banditmoscow1337/moho/pcm"
)

// Preload decodes a static sound asset (WAV, MP3, or Ogg Opus) from r once,
// resamples it offline to the engine's native sample rate (48 kHz) as planar
// float32 PCM, preserves any loop points from WAV smpl chunks or OpusTags, and
// caches the resulting [SoundBuffer] under name.
//
// When played at Pitch == 1.0, preloaded buffers take the direct planar copy
// fast path in the audio callback with zero per-sample decoding or resampling.
func (e *Engine) Preload(name string, r io.Reader) (*SoundBuffer, error) {
	if r == nil {
		return nil, errors.New("engine: nil audio reader")
	}

	e.controlMu.Lock()
	if e.closed.Load() {
		e.controlMu.Unlock()
		return nil, errors.New("engine: closed")
	}
	if name != "" {
		if cached, ok := e.cache[name]; ok {
			e.controlMu.Unlock()
			return cached, nil
		}
	}
	targetRate := e.sampleRate
	e.controlMu.Unlock()

	pcmReader, format, _, _, err := decode.OpenAudio(r)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(pcmReader)
	if err != nil {
		return nil, err
	}

	var loop pcm.LoopPoints
	if lp, ok := pcmReader.(decode.LoopPointProvider); ok {
		loop = lp.LoopPoints()
	}

	buf, err := NewSoundBufferFromPCM(name, format, raw)
	if err != nil {
		return nil, err
	}

	// Offline-resample to engine sampleRate (48 kHz) and scale loop points.
	if buf.SampleRate != targetRate && buf.SampleRate > 0 {
		srcRate := buf.SampleRate
		if buf.IsStereo() {
			buf.Left, buf.Right = pcm.ResampleBufferStereo(buf.Left, buf.Right, srcRate, targetRate)
		} else {
			buf.Left = pcm.ResampleBufferMono(buf.Left, srcRate, targetRate)
		}
		buf.SampleRate = targetRate
		if loop.Enabled {
			scale := float64(targetRate) / float64(srcRate)
			loop.Start = int(math.Round(float64(loop.Start) * scale))
			loop.End = int(math.Round(float64(loop.End) * scale))
		}
	}

	if loop.Enabled {
		frames := buf.Frames()
		if loop.Start < 0 {
			loop.Start = 0
		}
		if loop.End > frames {
			loop.End = frames
		}
		if loop.End > loop.Start {
			buf.Loop = loop
		}
	}

	if name != "" {
		e.controlMu.Lock()
		if !e.closed.Load() {
			if existing, ok := e.cache[name]; ok {
				e.controlMu.Unlock()
				return existing, nil
			}
			e.cache[name] = buf
		}
		e.controlMu.Unlock()
	}
	return buf, nil
}

// PreloadBytes decodes, pre-converts to 48 kHz planar float32, and caches a
// static audio file supplied as a byte slice.
func (e *Engine) PreloadBytes(name string, data []byte) (*SoundBuffer, error) {
	return e.Preload(name, bytes.NewReader(data))
}

// Cached returns a previously preloaded [SoundBuffer] by name.
func (e *Engine) Cached(name string) (*SoundBuffer, bool) {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	buf, ok := e.cache[name]
	return buf, ok
}

// Unload removes a cached [SoundBuffer] from the preload cache.
func (e *Engine) Unload(name string) {
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	delete(e.cache, name)
}
