package voice_test

import (
	"encoding/binary"
	"fmt"

	"github.com/banditmoscow1337/moho/engine"
	"github.com/banditmoscow1337/moho/opus"
	"github.com/banditmoscow1337/moho/spatial"
	"github.com/banditmoscow1337/moho/voice"
	"github.com/banditmoscow1337/moho/voicebuf"
)

func ExampleNewJitterBuffer() {
	jb := voice.NewJitterBuffer(voice.JitterBufferTarget)
	defer jb.Cleanup()

	for seq := uint16(0); seq < voice.JitterBufferTarget; seq++ {
		pkt := voicebuf.Get()
		*pkt = (*pkt)[:3]
		binary.BigEndian.PutUint16((*pkt)[:2], seq)
		(*pkt)[2] = 0x42
		jb.Push(seq, pkt)
	}

	pkt, status := jb.PopWithStatus()
	if pkt != nil {
		defer voicebuf.Put(pkt)
		fmt.Printf("status=%d payload=0x%02x\n", status, (*pkt)[2])
	}
	// Output:
	// status=0 payload=0x42
}

func ExampleNewPeerSink() {
	factory := opus.NewFactory()

	eng, err := engine.NewWithBackend(&playbackStubBackend{}, engine.WithSampleRate(voice.SampleRate))
	if err != nil {
		panic(err)
	}
	defer eng.Close()

	voiceBus, err := eng.CreateBus(engine.BusConfig{Name: "VoiceProximity", Parent: engine.MasterBus, Gain: 1.0})
	if err != nil {
		panic(err)
	}

	sink, err := voice.NewPeerSink(voice.PeerSinkConfig{
		Codecs:      factory,
		JitterDepth: 3,
	})
	if err != nil {
		panic(err)
	}
	defer sink.Close()

	capDev, err := voice.NewCapture(voice.CaptureConfig{
		Backend: &captureStubBackend{},
		Codecs:  factory,
		Mode:    voice.TransmitPTT,
		OnPacket: func(seq uint16, packet []byte) {
			sink.PushPacket(seq, packet)
		},
	})
	if err != nil {
		panic(err)
	}
	defer capDev.Close()

	listener := spatial.DefaultListener()
	teammate := spatial.DefaultSource()
	teammate.Position = [3]float32{-3, 0, -5}
	sr := spatial.Compute(listener, teammate, spatial.DefaultEnvironment(), eng.SampleRate())

	params := engine.DefaultPlayParams()
	params.Bus = voiceBus
	params.HasExplicitPan = true
	params.PanL = float64(sr.GainL)
	params.PanR = float64(sr.GainR)
	params.LowPassCutoffHz = float64(sr.LowPassCutoffHz)
	params.ITDLeftSamples = sr.DelaySamplesL
	params.ITDRightSamples = sr.DelaySamplesR

	vid, err := eng.PlayLiveStream(voice.SampleRate, voice.Channels, sink.Ring(), params)
	if err != nil {
		panic(err)
	}

	fmt.Println(vid > 0, sink.Ring().Cap() > 0)
	// Output:
	// true true
}
