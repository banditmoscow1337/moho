package voice_test

import (
	"encoding/binary"
	"fmt"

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
