package decode

import (
	"bytes"
	"encoding/binary"
	"io"
	"io/fs"
	"math"
	"testing"
	"time"
)

type memFile struct {
	*bytes.Reader
}

func (m memFile) Stat() (fs.FileInfo, error) { return memFileInfo(m.Size()), nil }
func (m memFile) Close() error               { return nil }

type memFileInfo int64

func (fi memFileInfo) Name() string       { return "test.wav" }
func (fi memFileInfo) Size() int64        { return int64(fi) }
func (fi memFileInfo) Mode() fs.FileMode  { return 0444 }
func (fi memFileInfo) ModTime() time.Time { return time.Time{} }
func (fi memFileInfo) IsDir() bool        { return false }
func (fi memFileInfo) Sys() any           { return nil }

func buildWAV(code uint16, channels, bits uint16, rate uint32, data []byte, extensible bool) []byte {
	var fmtBuf bytes.Buffer
	if extensible {
		_ = binary.Write(&fmtBuf, binary.LittleEndian, uint16(0xFFFE))
	} else {
		_ = binary.Write(&fmtBuf, binary.LittleEndian, code)
	}
	align := channels * bits / 8
	_ = binary.Write(&fmtBuf, binary.LittleEndian, channels)
	_ = binary.Write(&fmtBuf, binary.LittleEndian, rate)
	_ = binary.Write(&fmtBuf, binary.LittleEndian, rate*uint32(align))
	_ = binary.Write(&fmtBuf, binary.LittleEndian, align)
	_ = binary.Write(&fmtBuf, binary.LittleEndian, bits)
	if extensible {
		_ = binary.Write(&fmtBuf, binary.LittleEndian, uint16(22)) // cbSize
		_ = binary.Write(&fmtBuf, binary.LittleEndian, bits)       // wValidBitsPerSample
		_ = binary.Write(&fmtBuf, binary.LittleEndian, uint32(0))  // dwChannelMask
		_ = binary.Write(&fmtBuf, binary.LittleEndian, code)       // SubFormat tag
		fmtBuf.Write(make([]byte, 14))                             // rest of GUID
	}

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+8+fmtBuf.Len()+8+len(data)))
	out.WriteString("WAVE")
	out.WriteString("fmt ")
	_ = binary.Write(&out, binary.LittleEndian, uint32(fmtBuf.Len()))
	out.Write(fmtBuf.Bytes())
	out.WriteString("data")
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(data)))
	out.Write(data)
	return out.Bytes()
}

func TestOpenAudioFloat32And24BitAndExtensible(t *testing.T) {
	f32 := make([]byte, 4)
	binary.LittleEndian.PutUint32(f32, math.Float32bits(0.25))
	raw := buildWAV(3, 1, 32, 48000, f32, true)
	r, format, length, codec, err := OpenAudio(memFile{bytes.NewReader(raw)})
	if err != nil {
		t.Fatal(err)
	}
	if codec != CodecWAVFloat || format.BitsPerSample != 32 || length != 4 {
		t.Fatalf("float32 extensible: codec=%v format=%+v length=%d", codec, format, length)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, f32) {
		t.Fatalf("float32 data mismatch: %x, err=%v", got, err)
	}

	pcm24 := []byte{0x00, 0x00, 0x40} // +0.5
	raw24 := buildWAV(1, 1, 24, 48000, pcm24, false)
	_, fmt24, len24, codec24, err := OpenAudio(memFile{bytes.NewReader(raw24)})
	if err != nil {
		t.Fatal(err)
	}
	if codec24 != CodecWAV || fmt24.BitsPerSample != 24 || len24 != 3 {
		t.Fatalf("24-bit WAV: codec=%v format=%+v length=%d", codec24, fmt24, len24)
	}
}
