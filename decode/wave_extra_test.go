package decode

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestOpenAudioWAVFormatsAndOddChunks(t *testing.T) {
	// 8-bit stereo WAV preceded by an odd-length JUNK chunk (requires 1-byte RIFF pad).
	var out bytes.Buffer
	junk := []byte{1, 2, 3} // 3 bytes + 1 pad byte
	pcm := []byte{128, 255, 0, 128}
	var fmtChunk bytes.Buffer
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint16(1))     // PCM
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint16(2))     // stereo
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint32(44100)) // rate
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint32(88200)) // byte rate
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint16(2))     // align
	_ = binary.Write(&fmtChunk, binary.LittleEndian, uint16(8))     // bits

	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+8+len(junk)+1+8+fmtChunk.Len()+8+len(pcm)))
	out.WriteString("WAVE")
	out.WriteString("JUNK")
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(junk)))
	out.Write(junk)
	out.WriteByte(0) // RIFF word-alignment pad
	out.WriteString("fmt ")
	_ = binary.Write(&out, binary.LittleEndian, uint32(fmtChunk.Len()))
	out.Write(fmtChunk.Bytes())
	out.WriteString("data")
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(pcm)))
	out.Write(pcm)

	r, format, length, codec, err := OpenAudio(memFile{bytes.NewReader(out.Bytes())})
	if err != nil {
		t.Fatal(err)
	}
	if codec != CodecWAV || format.Channels != 2 || format.BitsPerSample != 8 || format.SampleRate != 44100 || length != 4 {
		t.Fatalf("unexpected 8-bit WAV result: codec=%v format=%+v len=%d", codec, format, length)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, pcm) {
		t.Fatalf("PCM mismatch: %x, err=%v", got, err)
	}
}

func TestOpenAudioMalformedInputs(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"too_short", []byte("RI")},
		{"unknown_magic", []byte("OggS\x00\x02\x00\x00")},
		{"riff_not_wave", []byte("RIFF\x04\x00\x00\x00AVI ")},
		{"data_before_fmt", []byte("RIFF\x10\x00\x00\x00WAVEdata\x04\x00\x00\x00\x00\x00\x00\x00")},
		{"empty_data", buildWAV(1, 1, 16, 48000, nil, false)},
		{"misaligned_data", buildWAV(1, 1, 16, 48000, []byte{1, 2, 3}, false)},
		{"unsupported_codec_adpcm", buildWAV(2, 1, 16, 48000, []byte{0, 0}, false)},
		{"unsupported_channels", buildWAV(1, 6, 16, 48000, make([]byte, 12), false)},
		{"rate_too_low", buildWAV(1, 1, 16, 4000, []byte{0, 0}, false)},
		{"rate_too_high", buildWAV(1, 1, 16, 384000, []byte{0, 0}, false)},
		{"float_16bit_invalid", buildWAV(3, 1, 16, 48000, []byte{0, 0}, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, _, err := OpenAudio(memFile{bytes.NewReader(tc.raw)}); err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		})
	}
}

func FuzzOpenAudio(f *testing.F) {
	f.Add(buildWAV(1, 1, 16, 48000, []byte{0, 0, 1, 2}, false))
	f.Add(buildWAV(3, 2, 32, 48000, make([]byte, 8), true))
	f.Add([]byte("RIFF\x00\x00\x00\x00WAVE"))
	f.Add([]byte("ID3\x03\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, _, _, _, err := OpenAudio(memFile{bytes.NewReader(data)})
		if err != nil {
			return
		}
		_, _ = io.CopyN(io.Discard, r, 4096)
	})
}

func BenchmarkOpenAudioWAV(b *testing.B) {
	raw := buildWAV(1, 2, 16, 48000, make([]byte, 960*4), false)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r, _, _, _, err := OpenAudio(memFile{bytes.NewReader(raw)})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			b.Fatal(err)
		}
	}
}
