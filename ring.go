package moho

import "sync/atomic"

// PCMRing has one writer and one reader. Both indices count bytes and only
// advance after their side has finished copying. Capacity and transfers are
// aligned to frameBytes (default 4 bytes = one mono float32 sample) so the
// reader never observes a split sample or swapped stereo channels.
type PCMRing struct {
	buf        []byte
	frameBytes int
	read       atomic.Uint64
	write      atomic.Uint64
}

// NewPCMRing creates a ring sized for the given number of float32 samples (4 bytes each).
func NewPCMRing(samples int) PCMRing {
	return NewFramedPCMRing(samples, 4)
}

// NewFramedPCMRing creates a ring sized for the given number of whole PCM frames,
// each frameBytes bytes wide (typically channels * 4 for float32 PCM).
func NewFramedPCMRing(frames, frameBytes int) PCMRing {
	if frameBytes < 4 {
		frameBytes = 4
	}
	if frames < 0 {
		frames = 0
	}
	return PCMRing{buf: make([]byte, frames*frameBytes), frameBytes: frameBytes}
}

func (r *PCMRing) align(n int) int {
	if n <= 0 {
		return 0
	}
	fb := r.frameBytes
	if fb <= 4 {
		return n &^ 3
	}
	return (n / fb) * fb
}

// Len returns the number of unread bytes currently buffered in the ring.
func (r *PCMRing) Len() int {
	return int(r.write.Load() - r.read.Load())
}

// Cap returns the total capacity of the ring in bytes (a multiple of frameBytes).
func (r *PCMRing) Cap() int {
	return len(r.buf)
}

// Free returns the number of free bytes currently available for writing.
func (r *PCMRing) Free() int {
	return len(r.buf) - r.Len()
}

// FrameBytes returns the frame alignment in bytes used by the ring.
func (r *PCMRing) FrameBytes() int {
	return r.frameBytes
}

// WriteBytes copies up to len(src) bytes (rounded down to whole PCM frames)
// into the ring and returns the number of bytes written. Must only be called
// by the single writer.
func (r *PCMRing) WriteBytes(src []byte) int {
	if len(r.buf) == 0 {
		return 0
	}
	read := r.read.Load()
	write := r.write.Load()
	n := r.align(min(len(src), len(r.buf)-int(write-read)))
	if n == 0 {
		return 0
	}
	offset := int(write % uint64(len(r.buf)))
	first := copy(r.buf[offset:], src[:n])
	copy(r.buf, src[first:n])
	r.write.Store(write + uint64(n))
	return n
}

// WriteSilence appends up to bytes of zeroed silence (rounded down to whole
// PCM frames) into the ring and returns the number of bytes written. Must only
// be called by the single writer.
func (r *PCMRing) WriteSilence(bytes int) int {
	if len(r.buf) == 0 {
		return 0
	}
	read := r.read.Load()
	write := r.write.Load()
	n := r.align(min(bytes, len(r.buf)-int(write-read)))
	if n == 0 {
		return 0
	}
	offset := int(write % uint64(len(r.buf)))
	first := min(n, len(r.buf)-offset)
	clear(r.buf[offset : offset+first])
	clear(r.buf[:n-first])
	r.write.Store(write + uint64(n))
	return n
}

// ReadBytes copies up to len(dst) buffered bytes (rounded down to whole PCM
// frames) into dst and returns the number of bytes read. Must only be called
// by the single reader.
func (r *PCMRing) ReadBytes(dst []byte) int {
	if len(r.buf) == 0 {
		return 0
	}
	read := r.read.Load()
	write := r.write.Load()
	n := r.align(min(len(dst), int(write-read)))
	if n == 0 {
		return 0
	}
	offset := int(read % uint64(len(r.buf)))
	first := copy(dst[:n], r.buf[offset:])
	copy(dst[first:n], r.buf[:n-first])
	r.read.Store(read + uint64(n))
	return n
}

// Discard advances the read index by up to bytes (frame-aligned) without copying.
// Must only be called by the single reader.
func (r *PCMRing) Discard(bytes int) int {
	read := r.read.Load()
	write := r.write.Load()
	n := r.align(min(bytes, int(write-read)))
	if n == 0 {
		return 0
	}
	r.read.Store(read + uint64(n))
	return n
}

// Reset requires the device callback and worker to have both stopped.
func (r *PCMRing) Reset() {
	r.read.Store(0)
	r.write.Store(0)
}
