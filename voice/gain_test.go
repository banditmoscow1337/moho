package voice

import (
	"encoding/binary"
	"math"
	"testing"
	"time"

	"github.com/banditmoscow1337/moho/pcm"
)

type captureEncoder struct {
	lastPCM []float32
	encoded chan []float32
}

func (e *captureEncoder) EncodeFloat32(samples []float32, packet []byte) (int, error) {
	cp := append([]float32(nil), samples...)
	e.lastPCM = cp
	if e.encoded != nil {
		e.encoded <- cp
	}
	packet[0] = 0x42
	return 1, nil
}
func (e *captureEncoder) Close() error { return nil }

type constDecoder struct {
	val float32
}

func (d *constDecoder) DecodeFloat32(_ []byte, samples []float32) (int, error) {
	for i := range samples[:FrameSizeSamples] {
		samples[i] = d.val
	}
	return FrameSizeSamples, nil
}
func (d *constDecoder) Close() error { return nil }

type gainTestCodecs struct {
	enc    *captureEncoder
	decVal float32
}

func (f *gainTestCodecs) NewEncoder(rate, channels int) (Encoder, error) {
	if f.enc == nil {
		f.enc = &captureEncoder{encoded: make(chan []float32, 8)}
	}
	return f.enc, nil
}
func (f *gainTestCodecs) NewDecoder(rate, channels int) (Decoder, error) {
	return &constDecoder{val: f.decVal}, nil
}

func TestEngineInputOutputAndPeerGain(t *testing.T) {
	backend := &testBackend{}
	codecs := &gainTestCodecs{decVal: 0.25}
	e := NewEngineWithComponents(backend, codecs)
	defer e.Cleanup()

	if e.InputGain() != 1.0 || e.OutputGain() != 1.0 {
		t.Fatalf("default gains = (%v, %v), want (1, 1)", e.InputGain(), e.OutputGain())
	}
	if err := e.SetInputGain(-1); err == nil {
		t.Fatal("negative input gain accepted")
	}
	if err := e.SetOutputGain(math.NaN()); err == nil {
		t.Fatal("NaN output gain accepted")
	}
	if err := e.SetPeerGain("missing", 0.5); err == nil {
		t.Fatal("missing peer gain accepted")
	}
	if _, ok := e.PeerGain("missing"); ok {
		t.Fatal("PeerGain returned ok for missing peer")
	}

	if err := e.AddPeer("peer-a"); err != nil {
		t.Fatal(err)
	}
	if err := e.AddPeer("peer-b"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetInputGain(0.5); err != nil {
		t.Fatal(err)
	}
	if err := e.SetPeerGain("peer-a", 2.0); err != nil { // 0.25 * 2.0 = 0.50
		t.Fatal(err)
	}
	if err := e.SetPeerGain("peer-b", 0.4); err != nil { // 0.25 * 0.4 = 0.10
		t.Fatal(err)
	}
	if err := e.SetOutputGain(0.5); err != nil { // (0.50 + 0.10) * 0.5 = 0.30
		t.Fatal(err)
	}
	if g, ok := e.PeerGain("peer-a"); !ok || g != 2.0 {
		t.Fatalf("PeerGain(peer-a) = (%v, %v), want (2, true)", g, ok)
	}

	if err := e.Start(nil); err != nil {
		t.Fatal(err)
	}
	for seq := range uint16(JitterBufferTarget) {
		e.PushPacket("peer-a", seq, []byte{0x01})
		e.PushPacket("peer-b", seq, []byte{0x02})
	}

	input := make([]byte, frameBytes)
	for i := range FrameSizeSamples {
		binary.LittleEndian.PutUint32(input[i*4:], math.Float32bits(0.4))
	}
	output := make([]byte, frameBytes)
	backend.callback(output, input, FrameSizeSamples)

	select {
	case captured := <-codecs.enc.encoded:
		if math.Abs(float64(captured[0]-0.2)) > 1e-6 {
			t.Fatalf("input gain sample = %v, want 0.2", captured[0])
		}
	case <-time.After(time.Second):
		t.Fatal("encoder did not run")
	}

	waitPlayback(t, e, frameBytes)
	backend.callback(output, nil, FrameSizeSamples)
	got := math.Float32frombits(binary.LittleEndian.Uint32(output[:4]))
	if math.Abs(float64(got-0.3)) > 1e-5 {
		t.Fatalf("mixed peer + output gain sample = %v, want 0.3", got)
	}
}

func TestEngineGainRamping(t *testing.T) {
	backend := &testBackend{}
	codecs := &gainTestCodecs{decVal: 1.0}
	e := NewEngineWithComponents(backend, codecs)
	defer e.Cleanup()

	if err := e.AddPeer("peer-1"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetOutputGain(0.0); err != nil {
		t.Fatal(err)
	}
	// Ramp 0 -> 1 over one 20ms frame (960 samples at 48kHz).
	if err := e.RampOutputGain(pcm.DBToGain(0), FrameSizeMs*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(nil); err != nil {
		t.Fatal(err)
	}
	for seq := range uint16(JitterBufferTarget) {
		e.PushPacket("peer-1", seq, []byte{0x01})
	}
	backend.callback(make([]byte, frameBytes), make([]byte, frameBytes), FrameSizeSamples)
	waitPlayback(t, e, frameBytes)

	out := make([]byte, frameBytes)
	backend.callback(out, nil, FrameSizeSamples)
	first := math.Float32frombits(binary.LittleEndian.Uint32(out[:4]))
	mid := math.Float32frombits(binary.LittleEndian.Uint32(out[(FrameSizeSamples/2)*4:]))
	last := math.Float32frombits(binary.LittleEndian.Uint32(out[(FrameSizeSamples-1)*4:]))
	if first >= mid || mid >= last {
		t.Fatalf("output gain ramp not monotonic: first=%v mid=%v last=%v", first, mid, last)
	}
	if math.Abs(float64(last-1.0)) > 0.05 {
		t.Fatalf("end of ramp = %v, want ~1.0 (soft-clipped)", last)
	}
}
