package mixer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"
)

// TestSoundDriverStreamErrorReclaimsSlotImmediately verifies that when a
// streaming voice fails, the first Update() both returns the stream error AND
// releases the failed voice slot immediately (Phase 1.4 regression test).
func TestSoundDriverStreamErrorReclaimsSlotImmediately(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(1, b)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	streamErr := errors.New("disk read error")
	bad := &Sound{
		Name:       "broken-stream",
		Format:     PCMFormat{Channels: 1, BitsPerSample: 16, SampleRate: soundOutputRate},
		Streaming:  true,
		BaseVolume: 1,
		Protected:  true, // cannot be evicted unless reclaimed
		PCMOpener:  func() (io.ReadCloser, error) { return nil, streamErr },
	}
	if _, err := d.Play(bad, 10, false); err != nil {
		t.Fatal(err)
	}
	if err := waitForDriverError(t, d); !errors.Is(err, streamErr) {
		t.Fatalf("Update err = %v, want %v", err, streamErr)
	}
	// Slot must already be free after the first Update() that reported the error.
	d.mu.Lock()
	slotID := d.voices[0].id
	d.mu.Unlock()
	if slotID != 0 {
		t.Fatalf("failed voice slot was not reclaimed during Update() (id=%d)", slotID)
	}
	if id, err := d.Play(testSound("next", []byte{0, 64}), 1, false); err != nil || id == 0 {
		t.Fatalf("Play after stream error failed: id=%d err=%v", id, err)
	}
}

func TestSoundDriverProtectedVoiceNeverEvicted(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(1, b)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	prot := testSound("ui-alert", []byte{0, 64})
	prot.Protected = true
	protID, err := d.Play(prot, 1, true)
	if err != nil || protID == 0 {
		t.Fatalf("play protected: id=%d err=%v", protID, err)
	}
	if id, err := d.Play(testSound("loud-sfx", []byte{0, 32}), 100, false); err != nil || id != 0 {
		t.Fatalf("protected voice was evicted: id=%d err=%v", id, err)
	}
}

func TestSoundDriver24BitAndClippingAndResampling(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(4, b)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 24-bit signed PCM: +0.5 (0x400000) and -0.5 (0xC00000).
	s24 := &Sound{
		Name:       "pcm24",
		Format:     PCMFormat{Channels: 1, BitsPerSample: 24, SampleRate: soundOutputRate},
		PCM:        []byte{0x00, 0x00, 0x40, 0x00, 0x00, 0xC0},
		BaseVolume: 1,
	}
	if _, err := d.Play(s24, 1, false); err != nil {
		t.Fatal(err)
	}
	got := renderSound(b, 2)
	if math.Abs(float64(got[0]-0.5)) > 1e-5 || math.Abs(float64(got[2]+0.5)) > 1e-5 {
		t.Fatalf("24-bit PCM decode mismatch: %v", got)
	}
	d.StopAll()

	// Multi-voice sum > 1.0 must clamp cleanly to 1.0 (and +Inf/-Inf must clamp).
	f32 := make([]byte, 8)
	binary.LittleEndian.PutUint32(f32[0:4], math.Float32bits(float32(math.Inf(1))))
	binary.LittleEndian.PutUint32(f32[4:8], math.Float32bits(float32(math.Inf(-1))))
	sInf := &Sound{
		Name:       "inf32",
		Format:     PCMFormat{Channels: 1, BitsPerSample: 32, SampleRate: soundOutputRate},
		PCM:        f32,
		BaseVolume: 1,
	}
	if _, err := d.Play(sInf, 1, false); err != nil {
		t.Fatal(err)
	}
	clipped := renderSound(b, 2)
	if clipped[0] != 1.0 || clipped[2] != -1.0 {
		t.Fatalf("Inf clamping mismatch: %v", clipped)
	}
	d.StopAll()

	// Downsampling 96 kHz -> 48 kHz (step = 2.0 frames/sample).
	s96 := &Sound{
		Name:       "rate96k",
		Format:     PCMFormat{Channels: 1, BitsPerSample: 16, SampleRate: 96000},
		PCM:        []byte{0, 64, 0, 0, 0, 32, 0, 0}, // frames: 0.5, 0.0, 0.25, 0.0
		BaseVolume: 1,
	}
	if _, err := d.Play(s96, 1, false); err != nil {
		t.Fatal(err)
	}
	down := renderSound(b, 2)
	if down[0] != 0.5 || down[2] != 0.25 {
		t.Fatalf("96kHz downsampling mismatch: %v", down)
	}
}

func TestSoundDriverNilClosedAndDiagnosticsLogger(t *testing.T) {
	var nilDriver *Driver
	if err := nilDriver.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if diag := nilDriver.Diagnostics(); diag != (PlaybackDiagnostics{}) {
		t.Fatalf("nil Diagnostics: %+v", diag)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	b := &testBackend{}
	d, err := NewWithBackend(2, b,
		WithAppName("test-app"),
		WithStreamName("test-stream"),
		WithDiagnosticsLogger(logger, time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}
	if b.config.AppName != "test-app" || b.config.PlaybackStreamName != "test-stream" {
		t.Fatalf("options not applied: %+v", b.config)
	}
	renderSound(b, 4)
	time.Sleep(5 * time.Millisecond)
	if err := d.Update(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logBuf.Bytes(), []byte("moho audio diagnostics")) {
		t.Fatalf("diagnostics logger did not emit report: %q", logBuf.String())
	}

	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := d.Play(testSound("after-close", []byte{0, 64}), 1, false); err == nil {
		t.Fatal("Play after Close succeeded")
	}
	if err := d.Preload(testSound("after-close", []byte{0, 64})); err == nil {
		t.Fatal("Preload after Close succeeded")
	}
}

func TestSoundDriverConcurrentControlAndCallback(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(8, b)
	if err != nil {
		t.Fatal(err)
	}
	cb := b.callback
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		out := make([]byte, 256*8)
		for {
			select {
			case <-stop:
				return
			default:
				cb(out, nil, 256)
			}
		}
	}()

	sfx := testSound("hit", bytes.Repeat([]byte{0, 32}, 128))
	for i := range 100 {
		id, err := d.Play(sfx, float64(i%5), i%3 == 0)
		if err != nil {
			t.Fatal(err)
		}
		if i%7 == 0 {
			d.PauseAll()
			d.ResumeAll()
		}
		if i%5 == 0 {
			_ = d.SetMasterGain(0.75)
		}
		if i%4 == 0 {
			d.StopVoice(id)
		}
		if i%11 == 0 {
			d.Unload("hit")
			_ = d.Preload(sfx)
		}
		_ = d.Diagnostics()
		if err := d.Update(); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkDriverCallbackMatrix(b *testing.B) {
	for _, tc := range []struct {
		voices int
		bits   int
		rate   int
	}{
		{1, 16, 48000},
		{8, 16, 48000},
		{32, 16, 48000},
		{8, 24, 48000},
		{8, 32, 48000},
		{8, 16, 44100},
	} {
		name := fmt.Sprintf("%dv_%dbit_%dHz", tc.voices, tc.bits, tc.rate)
		b.Run(name, func(b *testing.B) {
			tb := &testBackend{}
			d, err := NewWithBackend(tc.voices, tb)
			if err != nil {
				b.Fatal(err)
			}
			defer d.Close()

			frameBytes := tc.bits / 8
			pcm := make([]byte, 960*frameBytes)
			for i := range tc.voices {
				snd := &Sound{
					Name:       fmt.Sprintf("v-%d", i),
					Format:     PCMFormat{Channels: 1, BitsPerSample: tc.bits, SampleRate: tc.rate},
					PCM:        pcm,
					BaseVolume: 0.2,
				}
				if _, err := d.Play(snd, 1, true); err != nil {
					b.Fatal(err)
				}
			}

			out := make([]byte, 960*8)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				tb.callback(out, nil, 960)
			}
		})
	}
}

func TestWithPeriodMillis(t *testing.T) {
	cases := []struct {
		name string
		opts []Option
		want uint32
	}{
		{"default", nil, 10},
		{"5ms", []Option{WithPeriodMillis(5)}, 5},
		{"15ms", []Option{WithPeriodMillis(15)}, 15},
		{"20ms", []Option{WithPeriodMillis(20)}, 20},
		{"clampLow", []Option{WithPeriodMillis(1)}, 5},
		{"clampZero", []Option{WithPeriodMillis(0)}, 5},
		{"clampHigh", []Option{WithPeriodMillis(50)}, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &testBackend{}
			d, err := NewWithBackend(4, b, tc.opts...)
			if err != nil {
				t.Fatalf("NewWithBackend: %v", err)
			}
			defer d.Close()
			if b.config.PeriodMillis != tc.want {
				t.Fatalf("PeriodMillis = %d, want %d", b.config.PeriodMillis, tc.want)
			}
		})
	}
}
