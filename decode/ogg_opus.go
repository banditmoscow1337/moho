package decode

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/banditmoscow1337/moho/pcm"
	"github.com/pion/opus"
)

const (
	opusSampleRate      = 48000
	maxOpusFrameSamples = 5760    // 120 ms @ 48 kHz (maximum Opus packet duration)
	maxOggPacketBytes   = 1 << 20 // 1 MiB safety cap against malformed Ogg streams
)

// LoopPointProvider is optionally implemented by audio readers returned from
// [OpenAudio] when the container carries loop metadata (such as WAV smpl
// chunks or Ogg Opus OpusTags LOOPSTART/LOOPLENGTH).
type LoopPointProvider interface {
	LoopPoints() pcm.LoopPoints
}

// OggOpusReader streams an Ogg Opus bitstream as interleaved little-endian
// IEEE 754 float32 PCM at 48000 Hz using pure-Go github.com/pion/opus.
type OggOpusReader struct {
	r          io.Reader
	dec        opus.Decoder
	channels   int
	preSkip    int
	skipLeft   int
	outputGain float32
	gainDB     float64
	loop       pcm.LoopPoints

	// Ogg page/packet assembly state.
	pageBuf      []byte
	segTable     [255]byte
	segCount     int
	segIdx       int
	pageOffset   int
	pageGranule  int64
	pageEOS      bool
	streamEOS    bool
	packetBuf    []byte
	totalDecoded int64 // total 48 kHz frames decoded (before PreSkip subtraction)

	// Decoded float32 PCM output queue.
	pcmFloat []float32
	pcmBytes []byte
	pcmOff   int
}

var _ LoopPointProvider = (*OggOpusReader)(nil)

// NewOggOpusReader parses the Ogg Opus header pages (OpusHead and OpusTags)
// from r and returns a streaming 48 kHz float32 PCM reader.
func NewOggOpusReader(r io.Reader) (*OggOpusReader, error) {
	or := &OggOpusReader{
		r:        r,
		pcmFloat: make([]float32, maxOpusFrameSamples*2),
	}

	// Packet 1: OpusHead (mandatory).
	headPkt, err := or.nextPacket()
	if err != nil {
		return nil, fmt.Errorf("ogg opus: read OpusHead: %w", err)
	}
	if err := or.parseOpusHead(headPkt); err != nil {
		return nil, err
	}

	// Packet 2: OpusTags (mandatory per RFC 7845).
	tagsPkt, err := or.nextPacket()
	if err != nil {
		return nil, fmt.Errorf("ogg opus: read OpusTags: %w", err)
	}
	if err := or.parseOpusTags(tagsPkt); err != nil {
		return nil, err
	}

	dec, err := opus.NewDecoderWithOutput(opusSampleRate, or.channels)
	if err != nil {
		return nil, fmt.Errorf("ogg opus: init decoder: %w", err)
	}
	or.dec = dec
	or.skipLeft = or.preSkip
	return or, nil
}

// Format returns the decoded 48 kHz 32-bit float PCM format.
func (o *OggOpusReader) Format() pcm.Format {
	return pcm.Format{
		Channels:      o.channels,
		BitsPerSample: 32,
		SampleRate:    opusSampleRate,
	}
}

// LoopPoints returns loop points parsed from OpusTags (LOOPSTART / LOOPLENGTH / LOOPEND).
func (o *OggOpusReader) LoopPoints() pcm.LoopPoints { return o.loop }

// PreSkip returns the OpusHead pre-skip sample count at 48 kHz.
func (o *OggOpusReader) PreSkip() int { return o.preSkip }

// OutputGainDB returns the OpusHead output gain in decibels.
func (o *OggOpusReader) OutputGainDB() float64 { return o.gainDB }

func (o *OggOpusReader) parseOpusHead(pkt []byte) error {
	if len(pkt) < 19 || string(pkt[:8]) != "OpusHead" {
		return errors.New("ogg opus: invalid OpusHead magic or length")
	}
	version := pkt[8]
	if version>>4 != 0 {
		return fmt.Errorf("ogg opus: unsupported OpusHead version %d", version)
	}
	ch := int(pkt[9])
	if ch != 1 && ch != 2 {
		return fmt.Errorf("ogg opus: unsupported channel count %d (expected 1 or 2)", ch)
	}
	preSkip := int(binary.LittleEndian.Uint16(pkt[10:12]))
	gainQ78 := int16(binary.LittleEndian.Uint16(pkt[16:18]))
	mappingFamily := pkt[18]
	if mappingFamily != 0 {
		return fmt.Errorf("ogg opus: unsupported channel mapping family %d", mappingFamily)
	}

	o.channels = ch
	o.preSkip = preSkip
	o.gainDB = float64(gainQ78) / 256.0
	if gainQ78 == 0 {
		o.outputGain = 1.0
	} else {
		o.outputGain = float32(math.Pow(10.0, o.gainDB/20.0))
	}
	return nil
}

func (o *OggOpusReader) parseOpusTags(pkt []byte) error {
	if len(pkt) < 16 || string(pkt[:8]) != "OpusTags" {
		return errors.New("ogg opus: invalid OpusTags header")
	}
	pos := 8
	vendorLen := int(binary.LittleEndian.Uint32(pkt[pos : pos+4]))
	pos += 4
	if vendorLen < 0 || pos+vendorLen+4 > len(pkt) {
		return errors.New("ogg opus: truncated OpusTags vendor string")
	}
	pos += vendorLen

	commentCount := int(binary.LittleEndian.Uint32(pkt[pos : pos+4]))
	pos += 4

	var (
		hasStart  bool
		hasLength bool
		hasEnd    bool
		loopStart int
		loopLen   int
		loopEnd   int
	)

	for range commentCount {
		if pos+4 > len(pkt) {
			break
		}
		cLen := int(binary.LittleEndian.Uint32(pkt[pos : pos+4]))
		pos += 4
		if cLen < 0 || pos+cLen > len(pkt) {
			break
		}
		entry := string(pkt[pos : pos+cLen])
		pos += cLen

		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(entry[:eq]))
		val := strings.TrimSpace(entry[eq+1:])
		switch key {
		case "LOOPSTART":
			if v, err := strconv.Atoi(val); err == nil && v >= 0 {
				loopStart = v
				hasStart = true
			}
		case "LOOPLENGTH":
			if v, err := strconv.Atoi(val); err == nil && v > 0 {
				loopLen = v
				hasLength = true
			}
		case "LOOPEND":
			if v, err := strconv.Atoi(val); err == nil && v > 0 {
				loopEnd = v
				hasEnd = true
			}
		}
	}

	if hasStart {
		end := 0
		if hasLength {
			end = loopStart + loopLen
		} else if hasEnd {
			end = loopEnd
		}
		if end > loopStart {
			o.loop = pcm.LoopPoints{
				Start:   loopStart,
				End:     end,
				Enabled: true,
			}
		}
	}
	return nil
}

func (o *OggOpusReader) readPage() error {
	var hdr [27]byte
	if _, err := io.ReadFull(o.r, hdr[:]); err != nil {
		return err
	}
	if string(hdr[:4]) != "OggS" {
		return fmt.Errorf("ogg opus: invalid page capture pattern %x", hdr[:4])
	}
	if hdr[4] != 0 {
		return fmt.Errorf("ogg opus: unsupported Ogg version %d", hdr[4])
	}

	o.pageEOS = (hdr[5] & 0x04) != 0
	o.pageGranule = int64(binary.LittleEndian.Uint64(hdr[6:14]))
	nSegs := int(hdr[26])
	if nSegs > 0 {
		if _, err := io.ReadFull(o.r, o.segTable[:nSegs]); err != nil {
			return err
		}
	}

	bodyLen := 0
	for i := range nSegs {
		bodyLen += int(o.segTable[i])
	}
	if cap(o.pageBuf) < bodyLen {
		o.pageBuf = make([]byte, bodyLen)
	} else {
		o.pageBuf = o.pageBuf[:bodyLen]
	}
	if bodyLen > 0 {
		if _, err := io.ReadFull(o.r, o.pageBuf); err != nil {
			return err
		}
	}

	o.segCount = nSegs
	o.segIdx = 0
	o.pageOffset = 0
	return nil
}

func (o *OggOpusReader) nextPacket() ([]byte, error) {
	o.packetBuf = o.packetBuf[:0]

	for {
		for o.segIdx >= o.segCount {
			if o.pageEOS {
				o.streamEOS = true
				if len(o.packetBuf) > 0 {
					return o.packetBuf, nil
				}
				return nil, io.EOF
			}
			if err := o.readPage(); err != nil {
				if errors.Is(err, io.EOF) && len(o.packetBuf) > 0 {
					o.streamEOS = true
					return o.packetBuf, nil
				}
				return nil, err
			}
		}

		segLen := int(o.segTable[o.segIdx])
		o.segIdx++
		if segLen > 0 {
			if len(o.packetBuf)+segLen > maxOggPacketBytes {
				return nil, fmt.Errorf("ogg opus: packet exceeds maximum size (%d bytes)", maxOggPacketBytes)
			}
			o.packetBuf = append(o.packetBuf, o.pageBuf[o.pageOffset:o.pageOffset+segLen]...)
			o.pageOffset += segLen
		}
		if segLen < 255 {
			return o.packetBuf, nil
		}
	}
}

// Read decodes Ogg Opus packets on demand into interleaved little-endian
// float32 PCM bytes at 48000 Hz.
func (o *OggOpusReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	for o.pcmOff >= len(o.pcmBytes) {
		if o.streamEOS {
			return 0, io.EOF
		}
		pkt, err := o.nextPacket()
		if err != nil {
			return 0, err
		}
		if len(pkt) == 0 {
			continue
		}

		pcmSlice := o.pcmFloat[:maxOpusFrameSamples*o.channels]
		frames, decErr := o.dec.DecodeToFloat32(pkt, pcmSlice)
		if decErr != nil {
			return 0, fmt.Errorf("ogg opus: decode packet: %w", decErr)
		}
		if frames <= 0 {
			continue
		}

		o.totalDecoded += int64(frames)

		// Trim end-of-stream padding using the EOS page granule position.
		if o.pageEOS && o.segIdx >= o.segCount && o.pageGranule > 0 && o.totalDecoded > o.pageGranule {
			excess := int(o.totalDecoded - o.pageGranule)
			if excess >= frames {
				frames = 0
			} else {
				frames -= excess
			}
			o.streamEOS = true
		}

		// Discard OpusHead PreSkip samples at the start of the stream.
		startFrame := 0
		if o.skipLeft > 0 {
			if o.skipLeft >= frames {
				o.skipLeft -= frames
				continue
			}
			startFrame = o.skipLeft
			o.skipLeft = 0
		}

		validFrames := frames - startFrame
		if validFrames <= 0 {
			continue
		}

		sampleStart := startFrame * o.channels
		sampleCount := validFrames * o.channels
		byteLen := sampleCount * 4
		if cap(o.pcmBytes) < byteLen {
			o.pcmBytes = make([]byte, byteLen)
		} else {
			o.pcmBytes = o.pcmBytes[:byteLen]
		}

		gain := o.outputGain
		for i := range sampleCount {
			s := pcmSlice[sampleStart+i] * gain
			binary.LittleEndian.PutUint32(o.pcmBytes[i*4:], math.Float32bits(s))
		}
		o.pcmOff = 0
	}

	n := copy(p, o.pcmBytes[o.pcmOff:])
	o.pcmOff += n
	return n, nil
}
