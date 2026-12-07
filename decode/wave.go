// Package decode provides streaming WAV, MP3, and Ogg Opus audio decoders that
// produce raw interleaved PCM streams compatible with [pcm.Format].
package decode

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/banditmoscow1337/moho/pcm"
	mp3 "github.com/hajimehoshi/go-mp3"
)

// AudioCodec identifies the container/encoding detected by [OpenAudio].
type AudioCodec uint8

const (
	// CodecWAV indicates integer PCM WAV (8-, 16-, or 24-bit).
	CodecWAV AudioCodec = iota
	// CodecMP3 indicates an MPEG Layer III stream decoded to 16-bit stereo PCM.
	CodecMP3
	// CodecWAVFloat indicates 32-bit IEEE float PCM WAV.
	CodecWAVFloat
	// CodecOggOpus indicates an Ogg Opus bitstream decoded to 48 kHz 32-bit float PCM.
	CodecOggOpus
)

// waveReader streams WAV data bytes and exposes loop points from any WAV smpl
// chunk found either before or after the data chunk.
type waveReader struct {
	r           io.Reader
	remaining   int64
	padByte     bool
	loop        pcm.LoopPoints
	scannedTail bool
}

var _ LoopPointProvider = (*waveReader)(nil)

func (w *waveReader) Read(p []byte) (int, error) {
	if w.remaining <= 0 {
		w.scanTrailingChunks()
		return 0, io.EOF
	}
	if int64(len(p)) > w.remaining {
		p = p[:w.remaining]
	}
	n, err := w.r.Read(p)
	w.remaining -= int64(n)
	if w.remaining <= 0 {
		w.scanTrailingChunks()
	}
	return n, err
}

func (w *waveReader) LoopPoints() pcm.LoopPoints { return w.loop }

func (w *waveReader) scanTrailingChunks() {
	if w.scannedTail {
		return
	}
	w.scannedTail = true
	if w.loop.Enabled {
		return
	}
	if w.padByte {
		_, _ = io.CopyN(io.Discard, w.r, 1)
	}
	for range 64 {
		var chunk [8]byte
		if _, err := io.ReadFull(w.r, chunk[:]); err != nil {
			return
		}
		length := int64(binary.LittleEndian.Uint32(chunk[4:]))
		if string(chunk[:4]) == "smpl" {
			if lp, ok := parseSmplChunk(w.r, length); ok {
				w.loop = lp
			}
			return
		}
		if _, err := io.CopyN(io.Discard, w.r, length+length%2); err != nil {
			return
		}
	}
}

// OpenAudio inspects r and returns a PCM [io.Reader], its [pcm.Format],
// the decoded byte length (or -1 when unknown, such as for MP3 or Ogg Opus
// streams), and the detected [AudioCodec]. Supported inputs are RIFF/WAVE
// (8/16/24-bit PCM, 32-bit IEEE float, including WAVE_FORMAT_EXTENSIBLE and
// smpl loop points), MP3, and Ogg Opus.
//
// The caller remains responsible for closing the underlying source if needed.
func OpenAudio(r io.Reader) (io.Reader, pcm.Format, int64, AudioCodec, error) {
	reader := bufio.NewReader(r)
	header, err := reader.Peek(4)
	if err != nil {
		return nil, pcm.Format{}, 0, 0, err
	}
	if string(header) == "RIFF" {
		format, length, code, loop, err := readWaveHeader(reader)
		if err != nil {
			return nil, pcm.Format{}, 0, 0, err
		}
		wr := &waveReader{
			r:         reader,
			remaining: length,
			padByte:   length%2 == 1,
			loop:      loop,
		}
		if code == 3 {
			return wr, format, length, CodecWAVFloat, nil
		}
		return wr, format, length, CodecWAV, nil
	}
	if string(header) == "OggS" {
		opusReader, err := NewOggOpusReader(reader)
		if err != nil {
			return nil, pcm.Format{}, 0, 0, err
		}
		return opusReader, opusReader.Format(), -1, CodecOggOpus, nil
	}
	if string(header[:3]) == "ID3" || header[0] == 0xff && header[1]&0xe0 == 0xe0 {
		decoder, err := mp3.NewDecoder(reader)
		if err != nil {
			return nil, pcm.Format{}, 0, 0, fmt.Errorf("MP3 decoder: %w", err)
		}
		format := pcm.Format{Channels: 2, SampleRate: decoder.SampleRate(), BitsPerSample: 16}
		if format.SampleRate < 8000 || format.SampleRate > 192000 {
			return nil, pcm.Format{}, 0, 0, fmt.Errorf("unsupported MP3 sample rate %d", format.SampleRate)
		}
		return decoder, format, -1, CodecMP3, nil
	}
	return nil, pcm.Format{}, 0, 0, fmt.Errorf("unsupported audio header %x (expected PCM WAV, MP3, or Ogg Opus)", header)
}

func readWaveHeader(r io.Reader) (pcm.Format, int64, uint16, pcm.LoopPoints, error) {
	var header [12]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return pcm.Format{}, 0, 0, pcm.LoopPoints{}, err
	}
	if string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" {
		return pcm.Format{}, 0, 0, pcm.LoopPoints{}, fmt.Errorf("expected RIFF/WAVE")
	}
	var format pcm.Format
	var code uint16
	var loop pcm.LoopPoints
	for i := 0; i < 128; i++ {
		var chunk [8]byte
		if _, err := io.ReadFull(r, chunk[:]); err != nil {
			return pcm.Format{}, 0, 0, pcm.LoopPoints{}, err
		}
		length := int64(binary.LittleEndian.Uint32(chunk[4:]))
		switch string(chunk[:4]) {
		case "fmt ":
			if length < 16 || length > 65536 {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, fmt.Errorf("unsupported WAV fmt length %d", length)
			}
			var data [16]byte
			if _, err := io.ReadFull(r, data[:]); err != nil {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, err
			}
			code = binary.LittleEndian.Uint16(data[:2])
			format.Channels = int(binary.LittleEndian.Uint16(data[2:4]))
			format.SampleRate = int(binary.LittleEndian.Uint32(data[4:8]))
			format.BitsPerSample = int(binary.LittleEndian.Uint16(data[14:16]))
			align := int(binary.LittleEndian.Uint16(data[12:14]))
			consumed := int64(16)
			if code == 0xFFFE && length >= 40 {
				var ext [24]byte
				if _, err := io.ReadFull(r, ext[:]); err != nil {
					return pcm.Format{}, 0, 0, pcm.LoopPoints{}, err
				}
				consumed = 40
				// SubFormat GUID starts with the 16-bit format tag (1=PCM, 3=IEEE Float).
				code = binary.LittleEndian.Uint16(ext[8:10])
			}
			if !((code == 1 && (format.BitsPerSample == 8 || format.BitsPerSample == 16 || format.BitsPerSample == 24)) ||
				(code == 3 && format.BitsPerSample == 32)) ||
				(format.Channels != 1 && format.Channels != 2) ||
				format.SampleRate < 8000 || format.SampleRate > 192000 ||
				align != format.Channels*format.BitsPerSample/8 {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, fmt.Errorf("unsupported WAV format (code=%d channels=%d bits=%d rate=%d)",
					code, format.Channels, format.BitsPerSample, format.SampleRate)
			}
			if _, err := io.CopyN(io.Discard, r, length-consumed+length%2); err != nil {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, err
			}
		case "smpl":
			if lp, ok := parseSmplChunk(r, length); ok {
				loop = lp
			}
		case "data":
			if format.Channels == 0 {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, fmt.Errorf("WAV data precedes fmt")
			}
			if length == 0 || length%int64(format.Channels*format.BitsPerSample/8) != 0 {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, fmt.Errorf("WAV data is empty or incomplete")
			}
			return format, length, code, loop, nil
		default:
			if _, err := io.CopyN(io.Discard, r, length+length%2); err != nil {
				return pcm.Format{}, 0, 0, pcm.LoopPoints{}, err
			}
		}
	}
	return pcm.Format{}, 0, 0, pcm.LoopPoints{}, fmt.Errorf("WAV has too many chunks")
}

// parseSmplChunk reads a RIFF/WAVE smpl chunk (including optional trailing pad
// byte) and extracts the first sample loop region if present.
func parseSmplChunk(r io.Reader, length int64) (pcm.LoopPoints, bool) {
	paddedLen := length + length%2
	if length < 60 || length > 65536 {
		_, _ = io.CopyN(io.Discard, r, paddedLen)
		return pcm.LoopPoints{}, false
	}
	var hdr [36]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return pcm.LoopPoints{}, false
	}
	numLoops := binary.LittleEndian.Uint32(hdr[28:32])
	consumed := int64(36)

	var loop pcm.LoopPoints
	found := false
	if numLoops > 0 && length >= 60 {
		var entry [24]byte
		if _, err := io.ReadFull(r, entry[:]); err != nil {
			return pcm.LoopPoints{}, false
		}
		consumed += 24
		start := int(binary.LittleEndian.Uint32(entry[8:12]))
		end := int(binary.LittleEndian.Uint32(entry[12:16]))
		if end > start && start >= 0 {
			loop = pcm.LoopPoints{Start: start, End: end, Enabled: true}
			found = true
		}
	}
	if rem := paddedLen - consumed; rem > 0 {
		_, _ = io.CopyN(io.Discard, r, rem)
	}
	return loop, found
}
