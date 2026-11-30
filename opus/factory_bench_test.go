//go:build !moho_noaudio

package opus

import (
	"math"
	"testing"

	"github.com/banditmoscow1337/moho/voice"
)

func BenchmarkOpusEncodeFloat32(b *testing.B) {
	enc, err := NewFactory().NewEncoder(voice.SampleRate, voice.Channels)
	if err != nil {
		b.Fatal(err)
	}
	defer enc.Close()

	pcm := make([]float32, voice.FrameSizeSamples*voice.Channels)
	for i := range pcm {
		pcm[i] = float32(0.4 * math.Sin(2*math.Pi*440*float64(i)/float64(voice.SampleRate)))
	}
	pkt := make([]byte, voice.MaxEncodedSize)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := enc.EncodeFloat32(pcm, pkt); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpusDecodeFloat32(b *testing.B) {
	f := NewFactory()
	enc, err := f.NewEncoder(voice.SampleRate, voice.Channels)
	if err != nil {
		b.Fatal(err)
	}
	defer enc.Close()
	dec, err := f.NewDecoder(voice.SampleRate, voice.Channels)
	if err != nil {
		b.Fatal(err)
	}
	defer dec.Close()

	pcm := make([]float32, voice.FrameSizeSamples*voice.Channels)
	for i := range pcm {
		pcm[i] = float32(0.4 * math.Sin(2*math.Pi*440*float64(i)/float64(voice.SampleRate)))
	}
	pkt := make([]byte, voice.MaxEncodedSize)
	n, err := enc.EncodeFloat32(pcm, pkt)
	if err != nil {
		b.Fatal(err)
	}
	encoded := pkt[:n]
	out := make([]float32, voice.FrameSizeSamples*voice.Channels)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := dec.DecodeFloat32(encoded, out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpusDecodePLC(b *testing.B) {
	f := NewFactory()
	enc, err := f.NewEncoder(voice.SampleRate, voice.Channels)
	if err != nil {
		b.Fatal(err)
	}
	defer enc.Close()
	dec, err := f.NewDecoder(voice.SampleRate, voice.Channels)
	if err != nil {
		b.Fatal(err)
	}
	defer dec.Close()

	pcm := make([]float32, voice.FrameSizeSamples*voice.Channels)
	for i := range pcm {
		pcm[i] = float32(0.4 * math.Sin(2*math.Pi*440*float64(i)/float64(voice.SampleRate)))
	}
	pkt := make([]byte, voice.MaxEncodedSize)
	n, err := enc.EncodeFloat32(pcm, pkt)
	if err != nil {
		b.Fatal(err)
	}
	out := make([]float32, voice.FrameSizeSamples*voice.Channels)
	if _, err := dec.DecodeFloat32(pkt[:n], out); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := dec.DecodeFloat32(nil, out); err != nil {
			b.Fatal(err)
		}
	}
}
