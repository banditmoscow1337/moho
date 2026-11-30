//go:build moho_noaudio

package opus

import (
	"errors"

	"github.com/banditmoscow1337/moho/voice"
)

var errAudioDisabled = errors.New("audio disabled by moho_noaudio")

type disabledCodecFactory struct{}

// NewFactory returns a disabled CodecFactory when built with -tags moho_noaudio.
func NewFactory() voice.CodecFactory { return disabledCodecFactory{} }

func (disabledCodecFactory) NewEncoder(int, int) (voice.Encoder, error) {
	return nil, errAudioDisabled
}

func (disabledCodecFactory) NewDecoder(int, int) (voice.Decoder, error) {
	return nil, errAudioDisabled
}
