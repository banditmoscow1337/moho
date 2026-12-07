package pcm

import "fmt"

// Format describes interleaved, little-endian PCM.
// Supported BitsPerSample: 8 (unsigned), 16 (signed int16), 24 (signed int24), 32 (IEEE float32).
type Format struct {
	Channels      int
	BitsPerSample int
	SampleRate    int
}

// FrameBytes validates f and returns the number of bytes per interleaved PCM frame.
func (f Format) FrameBytes() (int, error) {
	if (f.Channels != 1 && f.Channels != 2) ||
		(f.BitsPerSample != 8 && f.BitsPerSample != 16 && f.BitsPerSample != 24 && f.BitsPerSample != 32) ||
		f.SampleRate < 1 || f.SampleRate > 384000 {
		return 0, fmt.Errorf("unsupported PCM format %+v", f)
	}
	return f.Channels * f.BitsPerSample / 8, nil
}
