package decode_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/banditmoscow1337/moho/decode"
)

func ExampleOpenAudio() {
	// Build a minimal 16-bit mono 48 kHz WAV header + 2 PCM frames in memory.
	pcm := []byte{0, 64, 0, 32}
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(36+len(pcm)))
	wav.WriteString("WAVEfmt ")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wav, binary.LittleEndian, uint16(1))     // PCM
	_ = binary.Write(&wav, binary.LittleEndian, uint16(1))     // mono
	_ = binary.Write(&wav, binary.LittleEndian, uint32(48000)) // sample rate
	_ = binary.Write(&wav, binary.LittleEndian, uint32(96000)) // byte rate
	_ = binary.Write(&wav, binary.LittleEndian, uint16(2))     // block align
	_ = binary.Write(&wav, binary.LittleEndian, uint16(16))    // bits per sample
	wav.WriteString("data")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(len(pcm)))
	wav.Write(pcm)

	r, format, _, codec, err := decode.OpenAudio(bytes.NewReader(wav.Bytes()))
	if err != nil {
		panic(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		panic(err)
	}
	fmt.Printf("codec=%d rate=%d ch=%d bits=%d bytes=%d\n",
		codec, format.SampleRate, format.Channels, format.BitsPerSample, len(data))
	// Output:
	// codec=0 rate=48000 ch=1 bits=16 bytes=4
}
