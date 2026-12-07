package decode

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"testing"

	"github.com/pion/opus"
)

func buildOggPage(flags byte, granule int64, serial, seq uint32, packets ...[]byte) []byte {
	var segs []byte
	var body bytes.Buffer
	for _, pkt := range packets {
		rem := len(pkt)
		for rem >= 255 {
			segs = append(segs, 255)
			rem -= 255
		}
		segs = append(segs, byte(rem))
		body.Write(pkt)
	}

	var page bytes.Buffer
	page.WriteString("OggS")
	page.WriteByte(0) // version
	page.WriteByte(flags)
	_ = binary.Write(&page, binary.LittleEndian, granule)
	_ = binary.Write(&page, binary.LittleEndian, serial)
	_ = binary.Write(&page, binary.LittleEndian, seq)
	_ = binary.Write(&page, binary.LittleEndian, uint32(0)) // CRC (not validated on read)
	page.WriteByte(byte(len(segs)))
	page.Write(segs)
	page.Write(body.Bytes())
	return page.Bytes()
}

func buildOpusHead(channels byte, preSkip uint16, gainQ78 int16) []byte {
	buf := make([]byte, 19)
	copy(buf[:8], "OpusHead")
	buf[8] = 1 // version
	buf[9] = channels
	binary.LittleEndian.PutUint16(buf[10:12], preSkip)
	binary.LittleEndian.PutUint32(buf[12:16], 48000)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(gainQ78))
	buf[18] = 0 // channel mapping family 0
	return buf
}

func buildOpusTags(vendor string, comments ...string) []byte {
	var b bytes.Buffer
	b.WriteString("OpusTags")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(vendor)))
	b.WriteString(vendor)
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(comments)))
	for _, c := range comments {
		_ = binary.Write(&b, binary.LittleEndian, uint32(len(c)))
		b.WriteString(c)
	}
	return b.Bytes()
}

func buildTestOggOpus(t *testing.T, channels int, preSkip uint16, numFrames int, comments ...string) []byte {
	t.Helper()
	enc, err := opus.NewEncoder(
		opus.WithSampleRate(48000),
		opus.WithChannels(channels),
		opus.WithApplication(opus.ApplicationVoIP),
	)
	if err != nil {
		t.Fatalf("opus.NewEncoder: %v", err)
	}

	const frameSize = 960 // 20 ms @ 48 kHz
	pcmIn := make([]float32, frameSize*channels)
	pktBuf := make([]byte, 4000)

	var packets [][]byte
	for f := range numFrames {
		for i := range frameSize {
			s := float32(0.5 * math.Sin(2.0*math.Pi*440.0*float64(f*frameSize+i)/48000.0))
			for ch := range channels {
				pcmIn[i*channels+ch] = s
			}
		}
		n, err := enc.EncodeFloat32(pcmIn, pktBuf)
		if err != nil {
			t.Fatalf("EncodeFloat32 frame %d: %v", f, err)
		}
		pkt := make([]byte, n)
		copy(pkt, pktBuf[:n])
		packets = append(packets, pkt)
	}

	var ogg bytes.Buffer
	ogg.Write(buildOggPage(0x02, 0, 1, 0, buildOpusHead(byte(channels), preSkip, 0)))
	ogg.Write(buildOggPage(0x00, 0, 1, 1, buildOpusTags("moho-test", comments...)))
	totalSamples := int64(numFrames * frameSize)
	ogg.Write(buildOggPage(0x04, totalSamples, 1, 2, packets...))
	return ogg.Bytes()
}

func TestOpenAudioOggOpusStreamingAndLoopPoints(t *testing.T) {
	const preSkip = 312
	const opusFrames = 4 // 4 * 960 = 3840 samples @ 48 kHz
	oggBytes := buildTestOggOpus(t, 2, preSkip, opusFrames, "LOOPSTART=480", "LOOPLENGTH=960")

	r, format, length, codec, err := OpenAudio(bytes.NewReader(oggBytes))
	if err != nil {
		t.Fatalf("OpenAudio(OggOpus): %v", err)
	}
	if codec != CodecOggOpus {
		t.Fatalf("codec = %v, want CodecOggOpus", codec)
	}
	if length != -1 {
		t.Fatalf("length = %d, want -1 for streaming Ogg Opus", length)
	}
	if format.Channels != 2 || format.BitsPerSample != 32 || format.SampleRate != 48000 {
		t.Fatalf("format = %+v, want 2ch 32-bit 48000Hz", format)
	}

	lpProvider, ok := r.(LoopPointProvider)
	if !ok {
		t.Fatal("OggOpus reader does not implement LoopPointProvider")
	}
	lp := lpProvider.LoopPoints()
	if !lp.Enabled || lp.Start != 480 || lp.End != 1440 {
		t.Fatalf("LoopPoints = %+v, want Enabled=true Start=480 End=1440", lp)
	}

	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	wantFrames := opusFrames*960 - int(preSkip)
	gotFrames := len(raw) / 8 // 2ch * 4 bytes float32
	if gotFrames != wantFrames {
		t.Fatalf("decoded frames = %d, want %d (after PreSkip=%d)", gotFrames, wantFrames, preSkip)
	}

	// Verify decoded audio is non-silent and finite.
	var maxAbs float32
	for i := 0; i < len(raw); i += 4 {
		s := math.Float32frombits(binary.LittleEndian.Uint32(raw[i:]))
		if math.IsNaN(float64(s)) || math.IsInf(float64(s), 0) {
			t.Fatalf("non-finite decoded Opus sample at byte %d: %v", i, s)
		}
		if a := float32(math.Abs(float64(s))); a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs < 0.1 {
		t.Fatalf("decoded Ogg Opus audio too quiet: maxAbs = %v", maxAbs)
	}
}

func buildWAVWithSmpl(frames, sampleRate int, smplAfterData bool, loopStart, loopEnd uint32) []byte {
	dataLen := uint32(frames * 2) // mono 16-bit
	var smpl bytes.Buffer
	smpl.WriteString("smpl")
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(60))
	smpl.Write(make([]byte, 28))
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(1)) // numSampleLoops
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(0)) // samplerData
	// SampleLoop (24 bytes): cueID, type, start, end, fraction, playCount.
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(0))
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(0))
	_ = binary.Write(&smpl, binary.LittleEndian, loopStart)
	_ = binary.Write(&smpl, binary.LittleEndian, loopEnd)
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(0))
	_ = binary.Write(&smpl, binary.LittleEndian, uint32(0))

	var body bytes.Buffer
	body.WriteString("WAVE")
	body.WriteString("fmt ")
	_ = binary.Write(&body, binary.LittleEndian, uint32(16))
	_ = binary.Write(&body, binary.LittleEndian, uint16(1))            // PCM
	_ = binary.Write(&body, binary.LittleEndian, uint16(1))            // mono
	_ = binary.Write(&body, binary.LittleEndian, uint32(sampleRate))   // rate
	_ = binary.Write(&body, binary.LittleEndian, uint32(sampleRate*2)) // byte rate
	_ = binary.Write(&body, binary.LittleEndian, uint16(2))            // block align
	_ = binary.Write(&body, binary.LittleEndian, uint16(16))           // bits

	if !smplAfterData {
		body.Write(smpl.Bytes())
	}

	body.WriteString("data")
	_ = binary.Write(&body, binary.LittleEndian, dataLen)
	for i := range frames {
		s := int16(12000 * math.Sin(2.0*math.Pi*440.0*float64(i)/float64(sampleRate)))
		_ = binary.Write(&body, binary.LittleEndian, s)
	}

	if smplAfterData {
		body.Write(smpl.Bytes())
	}

	var riff bytes.Buffer
	riff.WriteString("RIFF")
	_ = binary.Write(&riff, binary.LittleEndian, uint32(body.Len()))
	riff.Write(body.Bytes())
	return riff.Bytes()
}

func TestOpenAudioWAVSmplLoopPoints(t *testing.T) {
	for _, after := range []bool{false, true} {
		wav := buildWAVWithSmpl(1000, 22050, after, 100, 800)
		r, _, _, codec, err := OpenAudio(bytes.NewReader(wav))
		if err != nil {
			t.Fatalf("OpenAudio(after=%v): %v", after, err)
		}
		if codec != CodecWAV {
			t.Fatalf("codec = %v, want CodecWAV", codec)
		}
		if _, err := io.ReadAll(r); err != nil {
			t.Fatalf("ReadAll(after=%v): %v", after, err)
		}
		lpProvider, ok := r.(LoopPointProvider)
		if !ok {
			t.Fatal("WAV reader does not implement LoopPointProvider")
		}
		lp := lpProvider.LoopPoints()
		if !lp.Enabled || lp.Start != 100 || lp.End != 800 {
			t.Fatalf("WAV smpl (after=%v) LoopPoints = %+v, want [100, 800)", after, lp)
		}
	}
}

func TestOggOpusPacketSizeLimit(t *testing.T) {
	// Build synthetic Ogg pages consisting solely of 255-byte segments so the
	// packet never terminates; NewOggOpusReader must fail with a size-cap error
	// instead of growing packetBuf unboundedly.
	var raw bytes.Buffer
	const segsPerPage = 255
	pageBody := bytes.Repeat([]byte{0xAA}, segsPerPage*255)
	segTable := bytes.Repeat([]byte{255}, segsPerPage)
	// ~17 pages * 65025 B > 1 MiB (maxOggPacketBytes).
	for seq := uint32(0); seq < 20; seq++ {
		raw.WriteString("OggS")
		raw.WriteByte(0)    // version
		raw.WriteByte(0x01) // continued packet
		_ = binary.Write(&raw, binary.LittleEndian, uint64(0))
		_ = binary.Write(&raw, binary.LittleEndian, uint32(1))
		_ = binary.Write(&raw, binary.LittleEndian, seq)
		_ = binary.Write(&raw, binary.LittleEndian, uint32(0))
		raw.WriteByte(byte(segsPerPage))
		raw.Write(segTable)
		raw.Write(pageBody)
	}

	if _, err := NewOggOpusReader(bytes.NewReader(raw.Bytes())); err == nil {
		t.Fatal("expected error for oversized unterminated Ogg packet, got nil")
	}
}
