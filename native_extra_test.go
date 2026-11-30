//go:build !moho_noaudio

package moho

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPCMRingWrapAroundDiscardAndSilence(t *testing.T) {
	// 4 stereo frames = 32 bytes.
	r := NewFramedPCMRing(4, 8)
	if r.Cap() != 32 || r.Len() != 0 {
		t.Fatalf("initial cap=%d len=%d, want 32, 0", r.Cap(), r.Len())
	}

	// Write 3 frames (24 bytes), read 2 frames (16 bytes) -> read=16, write=24.
	in := make([]byte, 24)
	for i := range in {
		in[i] = byte(i + 1)
	}
	if n := r.WriteBytes(in); n != 24 {
		t.Fatalf("WriteBytes = %d, want 24", n)
	}
	out := make([]byte, 16)
	if n := r.ReadBytes(out); n != 16 || !bytes.Equal(out, in[:16]) {
		t.Fatalf("ReadBytes = %d, mismatch", n)
	}

	// Write 2 frames of silence (16 bytes) -> wraps around the 32-byte boundary.
	if n := r.WriteSilence(16); n != 16 {
		t.Fatalf("WriteSilence = %d, want 16", n)
	}
	if r.Len() != 24 {
		t.Fatalf("Len after wrap = %d, want 24", r.Len())
	}

	// Discard 1 frame (8 bytes) -> removes remaining non-zero frame, leaving 16 bytes of silence.
	if n := r.Discard(12); n != 8 { // 12 aligns down to 8
		t.Fatalf("Discard = %d, want 8", n)
	}
	got := make([]byte, 16)
	for i := range got {
		got[i] = 0xff
	}
	if n := r.ReadBytes(got); n != 16 {
		t.Fatalf("ReadBytes wrapped silence = %d, want 16", n)
	}
	for i, b := range got {
		if b != 0 {
			t.Fatalf("wrapped silence byte %d = %d, want 0", i, b)
		}
	}

	// Reset clears queued data cleanly.
	r.WriteBytes(in[:8])
	r.Reset()
	if r.Len() != 0 {
		t.Fatalf("Len after Reset = %d, want 0", r.Len())
	}
}

func TestPCMRingZeroAndNegativeCapacity(t *testing.T) {
	rings := []PCMRing{NewPCMRing(0), NewFramedPCMRing(-5, 2)}
	for i := range rings {
		r := &rings[i]
		if r.Cap() != 0 || r.Len() != 0 {
			t.Fatalf("zero ring cap=%d len=%d", r.Cap(), r.Len())
		}
		if n := r.WriteBytes(make([]byte, 16)); n != 0 {
			t.Fatalf("WriteBytes on zero ring = %d, want 0", n)
		}
		if n := r.WriteSilence(16); n != 0 {
			t.Fatalf("WriteSilence on zero ring = %d, want 0", n)
		}
		if n := r.ReadBytes(make([]byte, 16)); n != 0 {
			t.Fatalf("ReadBytes on zero ring = %d, want 0", n)
		}
		if n := r.Discard(16); n != 0 {
			t.Fatalf("Discard on zero ring = %d, want 0", n)
		}
	}
}

func TestNativeDeviceConfigValidationAndLifecycle(t *testing.T) {
	b := &mockNativeBackend{}
	cb := func(_, _ []byte, _ uint32) {}
	invalid := []struct {
		name string
		cfg  DeviceConfig
		cb   DataCallback
	}{
		{"nil callback", DeviceConfig{SampleRate: 48000, Channels: 1, PeriodMillis: 20}, nil},
		{"zero sample rate", DeviceConfig{SampleRate: 0, Channels: 1, PeriodMillis: 20}, cb},
		{"zero channels", DeviceConfig{SampleRate: 48000, Channels: 0, PeriodMillis: 20}, cb},
		{"zero period", DeviceConfig{SampleRate: 48000, Channels: 1, PeriodMillis: 0}, cb},
		{"sub-frame period", DeviceConfig{SampleRate: 500, Channels: 1, PeriodMillis: 1}, cb},
	}
	for _, tc := range invalid {
		if _, err := b.Open(tc.cfg, tc.cb); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}

	d, err := b.Open(DeviceConfig{SampleRate: 48000, Channels: 1, PeriodMillis: 20, PlaybackOnly: true}, cb)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err == nil {
		t.Fatal("second Start on running device succeeded")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err == nil {
		t.Fatal("Start after Close succeeded")
	}
}

type blockingCaptureBackend struct {
	opens           atomic.Int32
	failOpenOnce    atomic.Bool
	captureErrOnce  atomic.Bool
	blockCapture    bool
	lastCapture     *blockingCaptureStream
	mu              sync.Mutex
}

func (b *blockingCaptureBackend) Init() error                                      { return nil }
func (b *blockingCaptureBackend) ListDevices() ([]DeviceInfo, []DeviceInfo, error) { return nil, nil, nil }
func (b *blockingCaptureBackend) Close() error                                     { return nil }
func (b *blockingCaptureBackend) Open(c DeviceConfig, cb DataCallback) (Device, error) {
	return openNativeDevice(b, c, cb)
}

func (b *blockingCaptureBackend) openStreams(c DeviceConfig) (pcmStream, pcmStream, error) {
	n := b.opens.Add(1)
	if n == 2 && b.failOpenOnce.Swap(false) {
		return nil, nil, errors.New("endpoint busy")
	}
	if b.blockCapture {
		cs := &blockingCaptureStream{closed: make(chan struct{})}
		b.mu.Lock()
		b.lastCapture = cs
		b.mu.Unlock()
		return cs, &mockNativeStream{playback: true}, nil
	}
	var capErr error
	if n == 1 && b.captureErrOnce.Swap(false) {
		capErr = errors.New("mic unplugged")
	}
	return &failingCaptureStream{err: capErr}, &mockNativeStream{playback: true}, nil
}

type failingCaptureStream struct {
	err error
}

func (s *failingCaptureStream) transfer(buf []byte) (int, error) {
	if s.err != nil {
		err := s.err
		s.err = nil
		return 0, err
	}
	clear(buf)
	return len(buf), nil
}
func (*failingCaptureStream) close() error { return nil }

type blockingCaptureStream struct {
	once   sync.Once
	closed chan struct{}
}

func (s *blockingCaptureStream) transfer(buf []byte) (int, error) {
	<-s.closed
	return 0, errors.New("stream closed")
}

func (s *blockingCaptureStream) interrupt() {
	s.once.Do(func() { close(s.closed) })
}

func (s *blockingCaptureStream) close() error {
	s.interrupt()
	return nil
}

// TestNativeDeviceCaptureErrorPreserved verifies that capture errors propagate
// into OnDisconnect and ReconnectStats instead of being replaced by a generic
// "capture stopped" message (Phase 2.1 regression test).
func TestNativeDeviceCaptureErrorPreserved(t *testing.T) {
	b := &blockingCaptureBackend{}
	b.captureErrOnce.Store(true)
	b.failOpenOnce.Store(true)

	disconnectCh := make(chan error, 4)
	d, err := b.Open(DeviceConfig{
		SampleRate:   48000,
		Channels:     1,
		PeriodMillis: 20,
		OnDisconnect: func(err error) { disconnectCh <- err },
	}, func(_, _ []byte, _ uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var disconnectErr error
	select {
	case disconnectErr = <-disconnectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("OnDisconnect was not called after capture failure")
	}
	if disconnectErr == nil || !strings.Contains(disconnectErr.Error(), "mic unplugged") {
		t.Fatalf("OnDisconnect err = %v, want to contain %q", disconnectErr, "mic unplugged")
	}

	deadline := time.Now().Add(3 * time.Second)
	for b.opens.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("did not recover after transient open failure: opens=%d", b.opens.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	reconnects, openFailures, lastErr := d.(*nativeDevice).ReconnectStats()
	if reconnects < 1 || openFailures < 1 || !strings.Contains(lastErr, "mic unplugged") {
		t.Fatalf("ReconnectStats = (%d, %d, %q), want reconnects>=1 openFailures>=1 err containing mic unplugged",
			reconnects, openFailures, lastErr)
	}
}

// TestNativeDeviceStopUnblocksStalledCapture reproduces the PulseAudio blocking
// capture hang where Stop() waits for readDone before capture.close() is called
// (Phase 1.1 regression test).
func TestNativeDeviceStopUnblocksStalledCapture(t *testing.T) {
	b := &blockingCaptureBackend{blockCapture: true}
	d, err := b.Open(DeviceConfig{
		SampleRate:   48000,
		Channels:     1,
		PeriodMillis: 20,
	}, func(_, _ []byte, _ uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)

	stopped := make(chan error, 1)
	go func() { stopped <- d.Stop() }()

	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		// Unblock the leaked goroutine before failing so go test can exit cleanly.
		b.mu.Lock()
		cs := b.lastCapture
		b.mu.Unlock()
		if cs != nil {
			cs.interrupt()
		}
		<-stopped
		t.Fatal("Device.Stop() hung waiting on a blocking capture stream")
	}
}

func BenchmarkPCMRingReadWrite(b *testing.B) {
	for _, tc := range []struct {
		name       string
		frameBytes int
		chunk      int
	}{
		{"Mono48k_20ms", 4, 960 * 4},
		{"Stereo48k_20ms", 8, 960 * 8},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := NewFramedPCMRing(960*4, tc.frameBytes)
			src := make([]byte, tc.chunk)
			dst := make([]byte, tc.chunk)
			b.SetBytes(int64(tc.chunk))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				r.WriteBytes(src)
				r.ReadBytes(dst)
			}
		})
	}
}

func BenchmarkCaptureQueuePushPop(b *testing.B) {
	const chunk = 960 * 8
	q := captureQueue{data: make([]byte, chunk*4), frameBytes: 8}
	src := make([]byte, chunk)
	dst := make([]byte, chunk)
	b.SetBytes(chunk)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		q.push(src)
		q.pop(dst)
	}
}
