package voice

// Encoder and Decoder belong to one stream each. They are never called
// concurrently. Close releases any resources owned by the implementation.
type Encoder interface {
	EncodeFloat32(pcm []float32, packet []byte) (int, error)
	Close() error
}

// Decoder decodes compressed audio packets into float32 PCM samples. Passing
// an empty packet requests Packet Loss Concealment (PLC). Close releases any
// resources owned by the implementation.
type Decoder interface {
	DecodeFloat32(packet []byte, pcm []float32) (int, error)
	Close() error
}

// CodecFactory constructs independent [Encoder] and [Decoder] instances for a
// given sample rate (Hz) and channel count.
type CodecFactory interface {
	NewEncoder(sampleRate, channels int) (Encoder, error)
	NewDecoder(sampleRate, channels int) (Decoder, error)
}
