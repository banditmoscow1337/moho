//go:build !moho_noaudio

package moho

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestCaptureQueueBoundsDrift(t *testing.T) {
	q := captureQueue{data: make([]byte, 16)}
	for n := byte(1); n <= 6; n++ {
		q.push([]byte{n, n, n, n})
	}
	buf := make([]byte, 4)
	q.pop(buf)
	if buf[0] != 5 {
		t.Fatalf("oldest retained byte = %d, want 5", buf[0])
	}
	q.pop(buf)
	if buf[0] != 6 {
		t.Fatalf("next retained byte = %d, want 6", buf[0])
	}
}

func TestCaptureQueuePreservesStereoFrameAlignment(t *testing.T) {
	q := captureQueue{data: make([]byte, 16), frameBytes: 8}
	// Push 12 bytes (1.5 stereo frames): only the first complete 8-byte frame should be kept.
	q.push([]byte{1, 1, 1, 1, 2, 2, 2, 2, 9, 9, 9, 9})
	q.push([]byte{3, 3, 3, 3, 4, 4, 4, 4})
	out := make([]byte, 16)
	q.pop(out)
	if out[0] != 1 || out[4] != 2 || out[8] != 3 || out[12] != 4 {
		t.Fatalf("stereo frame alignment corrupted: %v", out)
	}
}

func TestFramedPCMRingAlignment(t *testing.T) {
	r := NewFramedPCMRing(4, 8)
	if n := r.WriteBytes([]byte{1, 1, 1, 1, 2, 2, 2, 2, 9, 9, 9, 9}); n != 8 {
		t.Fatalf("WriteBytes aligned = %d, want 8", n)
	}
	out := make([]byte, 12)
	if n := r.ReadBytes(out); n != 8 {
		t.Fatalf("ReadBytes aligned = %d, want 8", n)
	}
	if out[0] != 1 || out[4] != 2 {
		t.Fatalf("unexpected stereo frame bytes: %v", out[:8])
	}
}

type mockNativeBackend struct {
	opens          atomic.Int32
	writes         chan struct{}
	capturePattern byte
	failFirstCap   bool
}

func (b *mockNativeBackend) Init() error                                      { return nil }
func (b *mockNativeBackend) ListDevices() ([]DeviceInfo, []DeviceInfo, error) { return nil, nil, nil }
func (b *mockNativeBackend) Open(c DeviceConfig, cb DataCallback) (Device, error) {
	return openNativeDevice(b, c, cb)
}
func (b *mockNativeBackend) Close() error { return nil }
func (b *mockNativeBackend) openStreams(c DeviceConfig) (pcmStream, pcmStream, error) {
	if c.PlaybackOnly {
		b.opens.Add(1)
		return nil, &mockNativeStream{playback: true, writes: b.writes}, nil
	}
	if c.CaptureOnly {
		first := b.opens.Add(1) == 1
		return &mockNativeStream{pattern: b.capturePattern, fail: b.failFirstCap && first}, nil, nil
	}
	first := b.opens.Add(1) == 1
	return &mockNativeStream{}, &mockNativeStream{playback: true, fail: first}, nil
}

type mockNativeStream struct {
	playback, fail bool
	pattern        byte
	writes         chan struct{}
}

func (s *mockNativeStream) transfer(buf []byte) (int, error) {
	if s.fail {
		s.fail = false
		return 0, errors.New("device disconnected")
	}
	if !s.playback {
		if s.pattern != 0 {
			for i := range buf {
				buf[i] = s.pattern
			}
		} else {
			clear(buf)
		}
	} else if s.writes != nil {
		select {
		case s.writes <- struct{}{}:
		default:
		}
	}
	return len(buf), nil
}
func (*mockNativeStream) close() error { return nil }

func TestNativeDeviceReconnectAndQuiesce(t *testing.T) {
	b := &mockNativeBackend{}
	var calls atomic.Int32
	d, err := b.Open(DeviceConfig{SampleRate: 48000, Channels: 1, PeriodMillis: 20}, func(_, _ []byte, _ uint32) { calls.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for b.opens.Load() < 2 || calls.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("reopen=%d callback=%d", b.opens.Load(), calls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	reconnects, openFailures, reason := d.(*nativeDevice).ReconnectStats()
	if reconnects != 1 || openFailures != 0 || reason != "playback transfer: device disconnected" {
		t.Fatalf("reconnects=%d open failures=%d reason=%q", reconnects, openFailures, reason)
	}
	stopped := calls.Load()
	time.Sleep(30 * time.Millisecond)
	if calls.Load() != stopped {
		t.Fatal("callback continued after Stop")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNativePlaybackOnly(t *testing.T) {
	b := &mockNativeBackend{}
	called := make(chan struct{}, 1)
	d, err := b.Open(DeviceConfig{
		SampleRate: 48000, Channels: 2, PeriodMillis: 20, PlaybackOnly: true,
	}, func(out, in []byte, frames uint32) {
		if in != nil || len(out) != int(frames)*8 {
			t.Errorf("playback-only buffers: %d input bytes, %d output bytes", len(in), len(out))
		}
		select {
		case called <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("playback-only callback was not called")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNativePlaybackPrimesBuffer(t *testing.T) {
	// A virtual stream accepts every write immediately. The first three
	// periods must be submitted before a full period of wall time elapses;
	// otherwise CoreAudio's FIFO starts with only one period of headroom.
	b := &mockNativeBackend{writes: make(chan struct{}, 4)}
	d, err := b.Open(DeviceConfig{
		SampleRate: 48000, Channels: 2, PeriodMillis: 500, PlaybackOnly: true,
	}, func(_, _ []byte, _ uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i := 0; i < 3; i++ {
		select {
		case <-b.writes:
		case <-time.After(250 * time.Millisecond):
			t.Fatalf("only %d periods submitted before playback pacing", i)
		}
	}
}

func TestNativeCaptureOnly(t *testing.T) {
	b := &mockNativeBackend{capturePattern: 0x2a}
	if _, err := b.Open(DeviceConfig{
		SampleRate: 48000, Channels: 1, PeriodMillis: 20,
		PlaybackOnly: true, CaptureOnly: true,
	}, func(_, _ []byte, _ uint32) {}); err == nil {
		t.Fatal("expected error when both PlaybackOnly and CaptureOnly are set")
	}

	gotData := make(chan struct{}, 1)
	var calls atomic.Int32
	d, err := b.Open(DeviceConfig{
		SampleRate: 48000, Channels: 1, PeriodMillis: 20, CaptureOnly: true,
	}, func(out, in []byte, frames uint32) {
		if out != nil || len(in) != int(frames)*4 {
			t.Errorf("capture-only buffers: %d output bytes, %d input bytes", len(out), len(in))
		}
		calls.Add(1)
		if len(in) > 0 && in[0] == 0x2a {
			select {
			case gotData <- struct{}{}:
			default:
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gotData:
	case <-time.After(time.Second):
		t.Fatal("capture-only callback did not receive captured PCM data")
	}
	if err := d.Stop(); err != nil {
		t.Fatal(err)
	}
	stopped := calls.Load()
	time.Sleep(40 * time.Millisecond)
	if calls.Load() != stopped {
		t.Fatal("capture-only callback continued after Stop")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify capture-only reconnect + OnDisconnect without a playback stream.
	rb := &mockNativeBackend{capturePattern: 0x11, failFirstCap: true}
	disconnected := make(chan error, 4)
	var reconnCalls atomic.Int32
	rd, err := rb.Open(DeviceConfig{
		SampleRate:   48000,
		Channels:     1,
		PeriodMillis: 20,
		CaptureOnly:  true,
		OnDisconnect: func(err error) { disconnected <- err },
	}, func(out, in []byte, frames uint32) {
		if out != nil || len(in) != int(frames)*4 {
			t.Errorf("capture-only reconnect buffers: %d output, %d input", len(out), len(in))
		}
		reconnCalls.Add(1)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rd.Start(); err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	select {
	case derr := <-disconnected:
		if derr == nil {
			t.Fatal("OnDisconnect received nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("capture-only OnDisconnect was not called")
	}
	deadline := time.Now().Add(2 * time.Second)
	for rb.opens.Load() < 2 || reconnCalls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("capture-only reconnect failed: opens=%d calls=%d", rb.opens.Load(), reconnCalls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := rd.Stop(); err != nil {
		t.Fatal(err)
	}
}
