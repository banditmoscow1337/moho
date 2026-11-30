package voice

import (
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

)

type syncCodecs struct {
	mu       sync.Mutex
	decoders []*syncDecoder
	encErr   error
	decErr   error
}

type syncDecoder struct {
	closed atomic.Bool
}

func (d *syncDecoder) DecodeFloat32(_ []byte, pcm []float32) (int, error) {
	for i := range pcm[:FrameSizeSamples] {
		pcm[i] = 0.25
	}
	return FrameSizeSamples, nil
}
func (d *syncDecoder) Close() error { d.closed.Store(true); return nil }

func (f *syncCodecs) NewEncoder(_, _ int) (Encoder, error) {
	if f.encErr != nil {
		return nil, f.encErr
	}
	return &testEncoder{}, nil
}

func (f *syncCodecs) NewDecoder(_, _ int) (Decoder, error) {
	if f.decErr != nil {
		return nil, f.decErr
	}
	d := &syncDecoder{}
	f.mu.Lock()
	f.decoders = append(f.decoders, d)
	f.mu.Unlock()
	return d, nil
}

// TestEngineAfterCleanupReturnsError verifies that all Engine entry points
// reject calls after Cleanup() instead of touching a closed backend or leaking
// decoders (Phase 1.2 regression test).
func TestEngineAfterCleanupReturnsError(t *testing.T) {
	e := NewEngineWithComponents(&testBackend{}, &syncCodecs{})
	e.Cleanup()

	if err := e.EnsureContext(); err == nil {
		t.Error("EnsureContext succeeded after Cleanup")
	}
	if _, _, err := e.ListDevices(); err == nil {
		t.Error("ListDevices succeeded after Cleanup")
	}
	if err := e.Init(); err == nil {
		t.Error("Init succeeded after Cleanup")
	}
	if err := e.Start(nil); err == nil {
		t.Error("Start succeeded after Cleanup")
	}
	if err := e.SelectDevices("mic", "speaker"); err == nil {
		t.Error("SelectDevices succeeded after Cleanup")
	}
	if err := e.AddPeer("late-peer"); err == nil {
		t.Error("AddPeer succeeded after Cleanup")
	}
}

// TestEngineCleanupConcurrentWithAddPeer stresses concurrent AddPeer and
// Cleanup under -race to ensure no decoder leaks after Cleanup returns
// (Phase 1.2 regression test).
func TestEngineCleanupConcurrentWithAddPeer(t *testing.T) {
	for range 20 {
		codecs := &syncCodecs{}
		e := NewEngineWithComponents(&testBackend{}, codecs)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := range 25 {
					_ = e.AddPeer(string(rune('a'+id)) + string(rune('0'+i%10)))
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			e.Cleanup()
		}()
		close(start)
		wg.Wait()

		codecs.mu.Lock()
		for i, dec := range codecs.decoders {
			if !dec.closed.Load() {
				codecs.mu.Unlock()
				t.Fatalf("decoder %d leaked after concurrent Cleanup", i)
			}
		}
		codecs.mu.Unlock()
	}
}

// TestEngineNilComponentsDoNotPanic verifies that nil backend or nil codec
// factory return errors instead of panicking (Phase 1.3 regression test).
func TestEngineNilComponentsDoNotPanic(t *testing.T) {
	t.Run("nil_backend", func(t *testing.T) {
		e := NewEngineWithComponents(nil, &syncCodecs{})
		defer e.Cleanup()
		if err := e.EnsureContext(); err == nil {
			t.Error("EnsureContext with nil backend succeeded")
		}
		if _, _, err := e.ListDevices(); err == nil {
			t.Error("ListDevices with nil backend succeeded")
		}
		if err := e.Init(); err == nil {
			t.Error("Init with nil backend succeeded")
		}
		if err := e.Start(nil); err == nil {
			t.Error("Start with nil backend succeeded")
		}
	})

	t.Run("nil_codecs", func(t *testing.T) {
		e := NewEngineWithComponents(&testBackend{}, nil)
		defer e.Cleanup()
		if err := e.Init(); err == nil {
			t.Error("Init with nil codecs succeeded")
		}
		if err := e.Start(nil); err == nil {
			t.Error("Start with nil codecs succeeded")
		}
		if err := e.AddPeer("peer-1"); err == nil {
			t.Error("AddPeer with nil codecs succeeded")
		}
	})
}

type failingCodecFactory struct {
	encodeErr  error
	decodeErr  error
	seenNonZero atomic.Bool
}

type recordingEncoder struct {
	err         error
	seenNonZero *atomic.Bool
}

func (e *recordingEncoder) EncodeFloat32(pcm []float32, packet []byte) (int, error) {
	for _, s := range pcm {
		if s != 0 {
			e.seenNonZero.Store(true)
			break
		}
	}
	if e.err != nil {
		return 0, e.err
	}
	packet[0] = 0x55
	return 1, nil
}
func (*recordingEncoder) Close() error { return nil }

type failingDecoder struct{ err error }

func (d *failingDecoder) DecodeFloat32([]byte, []float32) (int, error) {
	return 0, d.err
}
func (*failingDecoder) Close() error { return nil }

func (f *failingCodecFactory) NewEncoder(_, _ int) (Encoder, error) {
	return &recordingEncoder{err: f.encodeErr, seenNonZero: &f.seenNonZero}, nil
}
func (f *failingCodecFactory) NewDecoder(_, _ int) (Decoder, error) {
	return &failingDecoder{err: f.decodeErr}, nil
}

func TestEngineMuteZeroesInputAndTracksCodecErrors(t *testing.T) {
	backend := &testBackend{}
	codecs := &failingCodecFactory{
		encodeErr: errors.New("encode boom"),
		decodeErr: errors.New("decode boom"),
	}
	e := NewEngineWithComponents(backend, codecs)
	defer e.Cleanup()

	e.SetMute(true)
	if !e.IsMuted() {
		t.Fatal("IsMuted = false after SetMute(true)")
	}
	if err := e.AddPeer("peer"); err != nil {
		t.Fatal(err)
	}
	for seq := uint16(0); seq < JitterBufferTarget; seq++ {
		e.PushPacket("peer", seq, []byte{0x01, 0x02})
	}
	if err := e.Start(nil); err != nil {
		t.Fatal(err)
	}

	input := make([]byte, frameBytes)
	for i := 0; i < len(input); i += 4 {
		binary.LittleEndian.PutUint32(input[i:], math.Float32bits(0.75))
	}
	backend.callback(make([]byte, frameBytes), input, FrameSizeSamples)

	deadline := time.Now().Add(time.Second)
	for {
		st := e.Stats()
		if st.EncodeErrors >= 1 && st.DecodeErrors >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("codec errors not counted: %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if codecs.seenNonZero.Load() {
		t.Fatal("muted engine passed non-zero PCM to encoder")
	}
}

func TestPushPacketEdgeCasesAndSanitizeInf(t *testing.T) {
	e := NewEngineWithComponents(&testBackend{}, &syncCodecs{})
	defer e.Cleanup()

	// Unknown peer, empty payload, and oversized payload must all be ignored safely.
	e.PushPacket("unknown", 1, []byte{1, 2, 3})
	if err := e.AddPeer("peer"); err != nil {
		t.Fatal(err)
	}
	e.PushPacket("peer", 1, nil)
	e.PushPacket("peer", 2, make([]byte, MaxEncodedSize+1))

	jb := e.inputs.Load().(map[string]*JitterBuffer)["peer"]
	if jb.Level() != 0 {
		t.Fatalf("invalid PushPacket calls queued %d packets, want 0", jb.Level())
	}

	if got := sanitizeAndLimit(float32(math.Inf(1))); math.IsNaN(float64(got)) || math.IsInf(float64(got), 0) || got > 1.0 {
		t.Fatalf("sanitizeAndLimit(+Inf) = %v, want finite <= 1.0", got)
	}
	if got := sanitizeAndLimit(float32(math.Inf(-1))); math.IsNaN(float64(got)) || math.IsInf(float64(got), 0) || got < -1.0 {
		t.Fatalf("sanitizeAndLimit(-Inf) = %v, want finite >= -1.0", got)
	}
}

func BenchmarkProcessFrameMultiPeer(b *testing.B) {
	for _, peers := range []int{1, 4, 8} {
		b.Run(string(rune('0'+peers))+"_peers", func(b *testing.B) {
			e := NewEngineWithComponents(&testBackend{}, &syncCodecs{})
			defer e.Cleanup()
			if err := e.Init(); err != nil {
				b.Fatal(err)
			}
			peerIDs := make([]string, peers)
			for i := range peers {
				id := "peer-" + string(rune('a'+i))
				peerIDs[i] = id
				if err := e.AddPeer(id); err != nil {
					b.Fatal(err)
				}
				for seq := uint16(0); seq < JitterBufferTarget; seq++ {
					e.PushPacket(id, seq, []byte{0x42})
				}
			}

			w := e.pipeline.worker
			send := func([]byte) {}
			seq := uint16(JitterBufferTarget)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				for _, id := range peerIDs {
					e.PushPacket(id, seq, []byte{0x42})
				}
				seq++
				e.pipeline.playback.Reset()
				e.pipeline.processFrame(w, send)
			}
		})
	}
}

func BenchmarkPushPacket(b *testing.B) {
	e := NewEngineWithComponents(&testBackend{}, &syncCodecs{})
	defer e.Cleanup()
	if err := e.AddPeer("peer-1"); err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 80)
	var seq uint16
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		e.PushPacket("peer-1", seq, payload)
		seq++
	}
}
