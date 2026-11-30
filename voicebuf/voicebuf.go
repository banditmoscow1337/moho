// Package voicebuf manages pooled wire buffers for network audio packet
// ingress, jitter buffering, and egress without per-packet heap allocations.
package voicebuf

import "sync"

const (
	// MaxEncodedSize is the maximum encoded audio payload size in bytes.
	MaxEncodedSize = 1200
	// PacketSize includes the two-byte sequence header. Retaining only these
	// small buffers keeps a malformed or oversized packet out of the pool.
	PacketSize = MaxEncodedSize + 2
)

var pool = sync.Pool{New: func() any {
	b := make([]byte, 0, PacketSize)
	return &b
}}

// Get returns a zero-length pooled buffer with capacity [PacketSize].
// Callers should return the buffer via [Put] when done.
func Get() *[]byte { return pool.Get().(*[]byte) }

// Put accepts the original base slice, including its sequence header. A
// payload subslice has smaller capacity and is intentionally never retained.
func Put(b *[]byte) {
	if b != nil && cap(*b) == PacketSize && len(*b) <= PacketSize {
		*b = (*b)[:0]
		pool.Put(b)
	}
}
