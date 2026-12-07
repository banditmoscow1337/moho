package engine

import (
	"bytes"
	"errors"
	"io"
	"math"
	"sync/atomic"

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

type decodedReadCloser struct {
	io.Reader
	closer io.Closer
}

func (d *decodedReadCloser) Close() error {
	var err1, err2 error
	if rc, ok := d.Reader.(io.Closer); ok {
		err1 = rc.Close()
	}
	if d.closer != nil {
		err2 = d.closer.Close()
	}
	return errors.Join(err1, err2)
}

// PlayStreamAudio opens an encoded audio stream (WAV, MP3, or Ogg Opus) via
// opener, detects its [pcm.Format] with [decode.OpenAudio], wraps the decoded
// PCM reader so closing it closes the underlying [io.ReadCloser], and starts
// asynchronous streaming playback via [Engine.PlayStream].
func (e *Engine) PlayStreamAudio(opener func() (io.ReadCloser, error), params PlayParams) (VoiceID, error) {
	if opener == nil {
		return 0, errors.New("engine: nil stream opener")
	}
	src, err := opener()
	if err != nil {
		return 0, err
	}
	if src == nil {
		return 0, errors.New("engine: stream opener returned nil reader")
	}
	pcmReader, format, _, _, err := decode.OpenAudio(src)
	if err != nil {
		_ = src.Close()
		return 0, err
	}

	first := &decodedReadCloser{Reader: pcmReader, closer: src}
	var firstUsed atomic.Bool

	pcmOpener := func() (io.ReadCloser, error) {
		if firstUsed.CompareAndSwap(false, true) {
			return first, nil
		}
		nextSrc, err := opener()
		if err != nil {
			return nil, err
		}
		if nextSrc == nil {
			return nil, errors.New("engine: stream opener returned nil reader")
		}
		nextPCM, _, _, _, err := decode.OpenAudio(nextSrc)
		if err != nil {
			_ = nextSrc.Close()
			return nil, err
		}
		return &decodedReadCloser{Reader: nextPCM, closer: nextSrc}, nil
	}

	id, err := e.PlayStream(format, pcmOpener, params)
	if err != nil {
		if firstUsed.CompareAndSwap(false, true) {
			_ = first.Close()
		}
		return 0, err
	}
	return id, nil
}
