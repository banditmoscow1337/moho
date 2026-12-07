// Package cmdring provides a lock-free single-producer, single-consumer (SPSC)
// power-of-two ring buffer and fixed-size command/event types for zero-allocation
// communication between the game thread and the real-time audio callback.
package cmdring

import "sync/atomic"

// DefaultCapacity is the default power-of-two ring capacity when a non-positive
// capacity is supplied.
const DefaultCapacity = 256

// Kind identifies an audio engine control command sent from the game thread to
// the audio callback.
type Kind uint8

const (
	CmdNone Kind = iota
	CmdPlayVoice
	CmdStopVoice
	CmdFadeOutVoice
	CmdSetVoiceParams
	CmdSetBusGain
	CmdSetBusSend
	CmdSetEffectParam
	CmdSetBusPaused
	CmdSetVoiceBus
	CmdSetVoicePriority
	CmdSetVoicePaused
)

// Command is a fixed-size control message (~88 bytes) transferred from the game
// thread (serialized by controlMu) to the audio callback without locks or
// heap allocations.
type Command struct {
	Kind       Kind
	_          uint8
	BusID      uint16
	TargetID   uint16 // Aux target BusID or effect/send slot index.
	Flags      uint16 // Bitflags (loop, paused, preFader, protected, playDuringPause).
	VoiceID    uint64
	RampFrames uint32
	ParamID    uint32
	F0         float32
	F1         float32
	F2         float32
	F3         float32
	F4         float32
	F5         float32
	F6         float32
	F7         float32
	LoopStart  uint64
	LoopEnd    uint64
	Payload    any // Pre-allocated voice/stream payload for CmdPlayVoice.
}

// EventKind identifies an asynchronous status event emitted by the audio
// callback and drained by the game thread in Update().
type EventKind uint8

const (
	EventNone EventKind = iota
	EventVoiceFinished
	EventStreamStarved
	EventBusMetrics
)

// Event is a fixed-size telemetry or lifecycle notification sent from the audio
// callback back to the game thread over a reverse SPSC ring.
type Event struct {
	Kind    EventKind
	_       uint8
	BusID   uint16
	Count   uint32
	VoiceID uint64
	PeakL   float32
	PeakR   float32
	RMS     float32
	_       uint32
}

// Ring is a lock-free single-producer, single-consumer (SPSC) bounded ring
// buffer with power-of-two capacity and cache-line-padded atomic indices.
//
// Push must only be called by the single producer; Pop and Drain must only be
// called by the single consumer. All hot-path operations allocate 0 bytes.
type Ring[T any] struct {
	buf  []T
	mask uint64
	_    [32]byte

	head atomic.Uint64
	_    [56]byte

	tail atomic.Uint64
	_    [56]byte
}

// New creates a new SPSC ring buffer whose capacity is the smallest power of
// two >= minCap (minimum 2; defaults to [DefaultCapacity] if minCap <= 0).
func New[T any](minCap int) *Ring[T] {
	if minCap <= 0 {
		minCap = DefaultCapacity
	}
	capPow2 := 2
	for capPow2 < minCap {
		capPow2 <<= 1
	}
	return &Ring[T]{
		buf:  make([]T, capPow2),
		mask: uint64(capPow2 - 1),
	}
}

// NewCommandRing creates a command ring with power-of-two capacity >= minCap.
func NewCommandRing(minCap int) *Ring[Command] {
	return New[Command](minCap)
}

// NewEventRing creates a reverse event ring with power-of-two capacity >= minCap.
func NewEventRing(minCap int) *Ring[Event] {
	return New[Event](minCap)
}

// Cap returns the fixed power-of-two capacity of the ring.
func (r *Ring[T]) Cap() int {
	return len(r.buf)
}

// Len returns the approximate number of queued elements currently in the ring.
func (r *Ring[T]) Len() int {
	return int(r.tail.Load() - r.head.Load())
}

// Push enqueues item if space is available and reports whether it succeeded.
// Must only be called by the single producer.
func (r *Ring[T]) Push(item T) bool {
	tail := r.tail.Load()
	head := r.head.Load()
	if tail-head >= uint64(len(r.buf)) {
		return false
	}
	r.buf[tail&r.mask] = item
	r.tail.Store(tail + 1)
	return true
}

// Pop dequeues the oldest element and reports whether an element was returned.
// Must only be called by the single consumer.
func (r *Ring[T]) Pop() (T, bool) {
	head := r.head.Load()
	tail := r.tail.Load()
	if head == tail {
		var zero T
		return zero, false
	}
	idx := head & r.mask
	item := r.buf[idx]
	var zero T
	r.buf[idx] = zero
	r.head.Store(head + 1)
	return item, true
}

// Drain dequeues all currently available elements in FIFO order, invoking fn
// for each element, and returns the number of elements drained.
// Must only be called by the single consumer.
func (r *Ring[T]) Drain(fn func(T)) int {
	head := r.head.Load()
	tail := r.tail.Load()
	count := int(tail - head)
	if count <= 0 {
		return 0
	}
	var zero T
	for i := range count {
		idx := (head + uint64(i)) & r.mask
		item := r.buf[idx]
		r.buf[idx] = zero
		fn(item)
	}
	r.head.Store(head + uint64(count))
	return count
}

// Reset clears the ring and resets head and tail to zero.
// Must only be called when both producer and consumer are stopped.
func (r *Ring[T]) Reset() {
	clear(r.buf)
	r.head.Store(0)
	r.tail.Store(0)
}
