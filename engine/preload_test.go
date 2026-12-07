package engine

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/pion/opus"
)

func buildTestWAV(frames, sampleRate int, loopStart, loopEnd uint32) []byte {
	dataLen := uint32(frames * 2)
	var body bytes.Buffer
	body.WriteString("WAVE")
	body.WriteString("fmt ")
	_ = binary.Write(&body, binary.LittleEndian, uint32(16))
	_ = binary.Write(&body, binary.LittleEndian, uint16(1))
	_ = binary.Write(&body, binary.LittleEndian, uint16(1))
	_ = binary.Write(&body, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&body, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&body, binary.LittleEndian, uint16(2))
	_ = binary.Write(&body, binary.LittleEndian, uint16(16))

	body.WriteString("data")
	_ = binary.Write(&body, binary.LittleEndian, dataLen)
	for i := range frames {
		s := int16(14000 * math.Sin(2.0*math.Pi*440.0*float64(i)/float64(sampleRate)))
		_ = binary.Write(&body, binary.LittleEndian, s)
	}

	// Trailing smpl chunk after data.
	body.WriteString("smpl")
	_ = binary.Write(&body, binary.LittleEndian, uint32(60))
	body.Write(make([]byte, 28))
	_ = binary.Write(&body, binary.LittleEndian, uint32(1))
	_ = binary.Write(&body, binary.LittleEndian, uint32(0))
	_ = binary.Write(&body, binary.LittleEndian, uint32(0))
	_ = binary.Write(&body, binary.LittleEndian, uint32(0))
	_ = binary.Write(&body, binary.LittleEndian, loopStart)
	_ = binary.Write(&body, binary.LittleEndian, loopEnd)
	_ = binary.Write(&body, binary.LittleEndian, uint32(0))
	_ = binary.Write(&body, binary.LittleEndian, uint32(0))

	var riff bytes.Buffer
	riff.WriteString("RIFF")
	_ = binary.Write(&riff, binary.LittleEndian, uint32(body.Len()))
	riff.Write(body.Bytes())
	return riff.Bytes()
}

func buildTestOggOpusAsset(t *testing.T, loopStart, loopLen string) []byte {
	t.Helper()
	enc, err := opus.NewEncoder(
		opus.WithSampleRate(48000),
		opus.WithChannels(2),
		opus.WithApplication(opus.ApplicationVoIP),
	)
	if err != nil {
		t.Fatalf("opus.NewEncoder: %v", err)
	}

	makePage := func(flags byte, granule int64, seq uint32, pkts ...[]byte) []byte {
		var segs []byte
		var payload bytes.Buffer
		for _, pkt := range pkts {
			rem := len(pkt)
			for rem >= 255 {
				segs = append(segs, 255)
				rem -= 255
			}
			segs = append(segs, byte(rem))
			payload.Write(pkt)
		}
		var p bytes.Buffer
		p.WriteString("OggS")
		p.WriteByte(0)
		p.WriteByte(flags)
		_ = binary.Write(&p, binary.LittleEndian, granule)
		_ = binary.Write(&p, binary.LittleEndian, uint32(1))
		_ = binary.Write(&p, binary.LittleEndian, seq)
		_ = binary.Write(&p, binary.LittleEndian, uint32(0))
		p.WriteByte(byte(len(segs)))
		p.Write(segs)
		p.Write(payload.Bytes())
		return p.Bytes()
	}

	head := make([]byte, 19)
	copy(head[:8], "OpusHead")
	head[8] = 1
	head[9] = 2
	binary.LittleEndian.PutUint16(head[10:12], 312)
	binary.LittleEndian.PutUint32(head[12:16], 48000)

	var tags bytes.Buffer
	tags.WriteString("OpusTags")
	_ = binary.Write(&tags, binary.LittleEndian, uint32(4))
	tags.WriteString("moho")
	comments := []string{"LOOPSTART=" + loopStart, "LOOPLENGTH=" + loopLen}
	_ = binary.Write(&tags, binary.LittleEndian, uint32(len(comments)))
	for _, c := range comments {
		_ = binary.Write(&tags, binary.LittleEndian, uint32(len(c)))
		tags.WriteString(c)
	}

	const frameSize = 960
	pcmIn := make([]float32, frameSize*2)
	pktBuf := make([]byte, 4000)
	var pkts [][]byte
	for f := range 3 {
		for i := range frameSize {
			s := float32(0.4 * math.Sin(2.0*math.Pi*440.0*float64(f*frameSize+i)/48000.0))
			pcmIn[i*2] = s
			pcmIn[i*2+1] = s
		}
		n, err := enc.EncodeFloat32(pcmIn, pktBuf)
		if err != nil {
			t.Fatalf("EncodeFloat32: %v", err)
		}
		cp := make([]byte, n)
		copy(cp, pktBuf[:n])
		pkts = append(pkts, cp)
	}

	var ogg bytes.Buffer
	ogg.Write(makePage(0x02, 0, 0, head))
	ogg.Write(makePage(0x00, 0, 1, tags.Bytes()))
	ogg.Write(makePage(0x04, 3*frameSize, 2, pkts...))
	return ogg.Bytes()
}

func TestPreloadWAVResampleAndCache(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	// 24 kHz WAV with loop [100, 500) -> should pre-convert to 48 kHz with loop [200, 1000).
	wav := buildTestWAV(600, 24000, 100, 500)
	buf, err := eng.PreloadBytes("sfx_click", wav)
	if err != nil {
		t.Fatalf("PreloadBytes(WAV): %v", err)
	}
	if buf.SampleRate != 48000 {
		t.Fatalf("SampleRate = %d, want 48000", buf.SampleRate)
	}
	if buf.Frames() != 1200 {
		t.Fatalf("resampled Frames = %d, want 1200", buf.Frames())
	}
	if !buf.Loop.Enabled || buf.Loop.Start != 200 || buf.Loop.End != 1000 {
		t.Fatalf("scaled Loop = %+v, want [200, 1000)", buf.Loop)
	}

	// Second PreloadBytes returns the cached instance.
	cached, ok := eng.Cached("sfx_click")
	if !ok || cached != buf {
		t.Fatal("Cached did not return the preloaded SoundBuffer")
	}

	// Play at Pitch=1.0 looping seamlessly.
	p := DefaultPlayParams()
	p.Loop = true
	if _, err := eng.Play(buf, p); err != nil {
		t.Fatalf("Play preloaded: %v", err)
	}
	l, _ := renderFrames(tb, 480)
	var peak float32
	for _, s := range l {
		if a := float32(math.Abs(float64(s))); a > peak {
			peak = a
		}
	}
	if peak < 0.1 {
		t.Fatalf("preloaded WAV playback peak = %v, want >= 0.1", peak)
	}
}

func TestPreloadOggOpusWithLoopPoints(t *testing.T) {
	tb := &stubBackend{}
	eng, err := NewWithBackend(tb, WithMaxVoices(8))
	if err != nil {
		t.Fatalf("NewWithBackend: %v", err)
	}
	defer eng.Close()

	ogg := buildTestOggOpusAsset(t, "400", "1200")
	buf, err := eng.PreloadBytes("ambience_loop", ogg)
	if err != nil {
		t.Fatalf("PreloadBytes(OggOpus): %v", err)
	}
	if buf.SampleRate != 48000 || !buf.IsStereo() {
		t.Fatalf("OggOpus preloaded buffer: rate=%d stereo=%v, want 48000 stereo", buf.SampleRate, buf.IsStereo())
	}
	if !buf.Loop.Enabled || buf.Loop.Start != 400 || buf.Loop.End != 1600 {
		t.Fatalf("OggOpus Loop = %+v, want [400, 1600)", buf.Loop)
	}
}
