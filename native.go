//go:build !moho_noaudio

package moho

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// pcmStream owns one direction of a native audio connection. Each direction is
// used by exactly one goroutine until it is closed after that goroutine exits.
type pcmStream interface {
	transfer([]byte) (int, error)
	close() error
}

// streamInterrupter is optionally implemented by capture streams whose
// transfer call may block and can be woken safely before close is called.
type streamInterrupter interface {
	interrupt()
}

type nativeBackend interface {
	Backend
	openStreams(DeviceConfig) (capture, playback pcmStream, err error)
}

// nativeDevice bridges the independent capture and playback clocks. A bounded
// queue keeps the latest microphone data; the output clock drives the callback.
// This also keeps native I/O and encoding on different goroutines.
type reconnectTracker struct {
	reconnects         atomic.Uint64
	openFailures       atomic.Uint64
	lastReconnectError atomic.Value // string
}

func (t *reconnectTracker) recordReconnect(err error) {
	t.reconnects.Add(1)
	if err != nil {
		t.lastReconnectError.Store(err.Error())
	}
}

func (t *reconnectTracker) recordOpenFailure() {
	t.openFailures.Add(1)
}

func (t *reconnectTracker) ReconnectStats() (uint64, uint64, string) {
	var reason string
	if v := t.lastReconnectError.Load(); v != nil {
		reason = v.(string)
	}
	return t.reconnects.Load(), t.openFailures.Load(), reason
}

type nativeDevice struct {
	backend  nativeBackend
	config   DeviceConfig
	callback DataCallback
	mu       sync.Mutex
	stop     chan struct{}
	done     chan struct{}
	closed   bool
	reconnectTracker
}

func validateDeviceConfig(c DeviceConfig, cb DataCallback) error {
	if cb == nil || c.SampleRate == 0 || c.Channels == 0 || c.PeriodMillis == 0 {
		return errors.New("invalid native audio configuration")
	}
	if c.PlaybackOnly && c.CaptureOnly {
		return errors.New("invalid native audio configuration: PlaybackOnly and CaptureOnly are mutually exclusive")
	}
	frames := uint64(c.SampleRate) * uint64(c.PeriodMillis) / 1000
	if frames == 0 || frames*uint64(c.Channels)*4 > math.MaxInt32 {
		return errors.New("invalid native audio configuration")
	}
	return nil
}

func openNativeDevice(b nativeBackend, c DeviceConfig, cb DataCallback) (Device, error) {
	if err := validateDeviceConfig(c, cb); err != nil {
		return nil, err
	}
	return &nativeDevice{backend: b, config: c, callback: cb}, nil
}

func (d *nativeDevice) Start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("audio device closed")
	}
	if d.done != nil {
		return errors.New("audio device already started")
	}
	capture, playback, err := d.backend.openStreams(d.config)
	if err != nil {
		return err
	}
	d.stop, d.done = make(chan struct{}), make(chan struct{})
	go d.run(d.stop, d.done, capture, playback)
	return nil
}

func (d *nativeDevice) Stop() error {
	d.mu.Lock()
	done := d.done
	if done != nil {
		close(d.stop)
		d.done = nil
	}
	d.mu.Unlock()
	if done != nil {
		<-done
	}
	return nil
}

func (d *nativeDevice) Close() error {
	_ = d.Stop()
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

type captureQueue struct {
	mu         sync.Mutex
	data       []byte
	used       int
	frameBytes int
}

func (q *captureQueue) align(n int) int {
	if n <= 0 {
		return 0
	}
	fb := q.frameBytes
	if fb <= 4 {
		return n &^ 3
	}
	return (n / fb) * fb
}

func (q *captureQueue) push(src []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	srcLen := q.align(len(src))
	if srcLen == 0 {
		return
	}
	src = src[:srcLen]
	capacity := q.align(len(q.data))
	if capacity == 0 {
		return
	}
	if len(src) > capacity {
		src = src[len(src)-capacity:]
	}
	if excess := q.used + len(src) - capacity; excess > 0 {
		fb := max(q.frameBytes, 4)
		// Round up to a whole frame so samples and channels stay aligned.
		excess = ((excess + fb - 1) / fb) * fb
		if excess >= q.used {
			q.used = 0
		} else {
			copy(q.data, q.data[excess:q.used])
			q.used -= excess
		}
	}
	q.used += copy(q.data[q.used:capacity], src)
}

func (q *captureQueue) available() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used
}

func (q *captureQueue) pop(dst []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	dstLen := q.align(len(dst))
	// When capture runs ahead, discard the oldest frames to bound latency.
	if q.used > dstLen*2 {
		fb := max(q.frameBytes, 4)
		excess := ((q.used - dstLen*2 + fb - 1) / fb) * fb
		if excess >= q.used {
			q.used = 0
		} else {
			copy(q.data, q.data[excess:q.used])
			q.used -= excess
		}
	}
	n := q.align(min(dstLen, q.used))
	copy(dst[:n], q.data[:n])
	copy(q.data, q.data[n:q.used])
	q.used -= n
	clear(dst[n:])
}

func (d *nativeDevice) run(stop <-chan struct{}, done chan<- struct{}, capture, playback pcmStream) {
	defer close(done)
	for {
		reason := d.pump(stop, capture, playback)
		if playback != nil {
			_ = playback.close()
		}
		if capture != nil {
			_ = capture.close()
		}
		select {
		case <-stop:
			return
		default:
		}
		d.recordReconnect(reason)
		if d.config.OnDisconnect != nil {
			d.config.OnDisconnect(reason)
		}
		// Transient unplug or server failure: reopen the selected endpoints,
		// including system defaults which may now point to different devices.
		backoff := 300 * time.Millisecond
		const maxBackoff = 5 * time.Second
		for {
			timer := time.NewTimer(backoff)
			select {
			case <-stop:
				timer.Stop()
				return
			case <-timer.C:
			}
			var err error
			capture, playback, err = d.backend.openStreams(d.config)
			if err == nil {
				break
			}
			d.recordOpenFailure()
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func sleepOrStop(d time.Duration, stop, abort <-chan struct{}) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stop:
		return false
	case <-abort:
		return false
	case <-timer.C:
		return true
	}
}

func (d *nativeDevice) pump(stop <-chan struct{}, capture, playback pcmStream) error {
	frames := int(uint64(d.config.SampleRate) * uint64(d.config.PeriodMillis) / 1000)
	frameBytes := int(d.config.Channels) * 4
	size := frames * frameBytes
	var q *captureQueue
	var input, output []byte
	if capture != nil {
		q = &captureQueue{data: make([]byte, size*4), frameBytes: frameBytes}
		input = make([]byte, size)
	}
	if playback != nil {
		output = make([]byte, size)
	}
	period := time.Duration(d.config.PeriodMillis) * time.Millisecond
	readDone := make(chan struct{})
	abort := make(chan struct{})
	var readErr atomic.Pointer[error]
	if capture != nil {
		go func() {
			defer close(readDone)
			buf := make([]byte, size)
			next := time.Now()
			for {
				select {
				case <-stop:
					return
				case <-abort:
					return
				default:
				}
				n, err := capture.transfer(buf)
				if err != nil {
					readErr.Store(&err)
					return
				}
				if n > 0 {
					q.push(buf[:n])
					// A null/virtual endpoint may not pace reads at all.
					next = next.Add(time.Duration(n) * period / time.Duration(size))
					if delay := time.Until(next); delay > 0 {
						if !sleepOrStop(delay, stop, abort) {
							return
						}
					} else {
						next = time.Now()
					}
					continue
				}
				if !sleepOrStop(2*time.Millisecond, stop, abort) {
					return
				}
			}
		}()
		defer func() {
			close(abort)
			if ic, ok := capture.(streamInterrupter); ok {
				ic.interrupt()
			}
			<-readDone
		}()
	}
	// Playback-only devices need a few periods queued before regular pacing.
	// Otherwise each write arrives just as the previous period is consumed,
	// and a small scheduling delay empties the native buffer. Keep the clock
	// for virtual devices that accept writes without applying backpressure.
	ahead := time.Duration(0)
	if d.config.PlaybackOnly {
		ahead = 2 * period
	}
	next := time.Now().Add(-ahead)
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		if capture != nil {
			select {
			case <-readDone:
				if ep := readErr.Load(); ep != nil && *ep != nil {
					return fmt.Errorf("capture transfer: %w", *ep)
				}
				return errors.New("capture stopped")
			default:
			}
			q.pop(input)
		} else {
			input = nil
		}
		if playback != nil {
			clear(output)
		}
		d.callback(output, input, uint32(frames))
		if playback != nil {
			for remaining := output; len(remaining) > 0; {
				select {
				case <-stop:
					return nil
				default:
				}
				n, err := playback.transfer(remaining)
				if err != nil {
					return fmt.Errorf("playback transfer: %w", err)
				}
				if n < 0 || n > len(remaining) {
					return errors.New("playback transfer returned invalid byte count")
				}
				remaining = remaining[n:]
				if n == 0 {
					if !sleepOrStop(2*time.Millisecond, stop, nil) {
						return nil
					}
				}
			}
		}
		next = next.Add(period)
		if delay := time.Until(next); delay > 0 {
			var wake <-chan struct{}
			if playback == nil && capture != nil {
				wake = readDone
			}
			if !sleepOrStop(delay, stop, wake) {
				select {
				case <-stop:
					return nil
				default:
					continue
				}
			}
		} else if d.config.PlaybackOnly && time.Since(next) > 3*period {
			// Rebuild the safety margin after a long scheduling pause.
			next = time.Now().Add(-ahead)
		} else {
			if !d.config.PlaybackOnly {
				next = time.Now()
			}
		}
	}
}
