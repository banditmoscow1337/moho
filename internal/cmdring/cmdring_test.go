package cmdring

import (
	"sync"
	"testing"
	"unsafe"
)

func TestCommandAndEventSizes(t *testing.T) {
	if sz := unsafe.Sizeof(Command{}); sz < 64 || sz > 96 {
		t.Fatalf("sizeof(Command) = %d bytes, want in [64, 96]", sz)
	}
	if sz := unsafe.Sizeof(Event{}); sz > 64 {
		t.Fatalf("sizeof(Event) = %d bytes, want <= 64", sz)
	}
}

func TestRingBasicFIFOAndWrap(t *testing.T) {
	r := NewCommandRing(4)
	if r.Cap() != 4 {
		t.Fatalf("Cap() = %d, want 4", r.Cap())
	}
	if _, ok := r.Pop(); ok {
		t.Fatal("Pop on empty ring succeeded")
	}

	for round := range 5 {
		for i := range 4 {
			cmd := Command{Kind: CmdSetVoiceParams, VoiceID: uint64(round*10 + i)}
			if !r.Push(cmd) {
				t.Fatalf("round %d Push(%d) failed", round, i)
			}
		}
		if r.Push(Command{Kind: CmdStopVoice}) {
			t.Fatalf("round %d Push on full ring succeeded", round)
		}
		if r.Len() != 4 {
			t.Fatalf("round %d Len() = %d, want 4", round, r.Len())
		}
		for i := range 4 {
			got, ok := r.Pop()
			if !ok {
				t.Fatalf("round %d Pop(%d) failed", round, i)
			}
			wantID := uint64(round*10 + i)
			if got.VoiceID != wantID {
				t.Fatalf("round %d Pop(%d) VoiceID = %d, want %d", round, i, got.VoiceID, wantID)
			}
		}
		if r.Len() != 0 {
			t.Fatalf("round %d Len() after drain = %d, want 0", round, r.Len())
		}
	}
}

func TestRingDrain(t *testing.T) {
	r := NewEventRing(8)
	for i := range 5 {
		if !r.Push(Event{Kind: EventVoiceFinished, VoiceID: uint64(i + 1)}) {
			t.Fatalf("Push(%d) failed", i)
		}
	}
	var seen []uint64
	n := r.Drain(func(ev Event) {
		seen = append(seen, ev.VoiceID)
	})
	if n != 5 || len(seen) != 5 {
		t.Fatalf("Drain returned %d (seen=%d), want 5", n, len(seen))
	}
	for i, id := range seen {
		if id != uint64(i+1) {
			t.Fatalf("seen[%d] = %d, want %d", i, id, i+1)
		}
	}
	if r.Len() != 0 {
		t.Fatalf("Len after Drain = %d, want 0", r.Len())
	}
}

func TestRingConcurrentSPSC(t *testing.T) {
	const total = 100_000
	r := NewCommandRing(256)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= total; i++ {
			cmd := Command{
				Kind:    CmdSetVoiceParams,
				VoiceID: i,
				F0:      float32(i & 255),
			}
			for !r.Push(cmd) {
				// Spin until consumer frees a slot.
			}
		}
	}()

	var received uint64
	for received < total {
		cmd, ok := r.Pop()
		if !ok {
			continue
		}
		received++
		if cmd.VoiceID != received {
			t.Fatalf("out-of-order VoiceID: got %d, want %d", cmd.VoiceID, received)
		}
	}
	wg.Wait()
}

func TestRingZeroAllocs(t *testing.T) {
	r := NewCommandRing(64)
	cmd := Command{Kind: CmdSetBusGain, BusID: 1, F0: 0.75}
	allocs := testing.AllocsPerRun(1000, func() {
		if !r.Push(cmd) {
			t.Fatal("Push failed")
		}
		if _, ok := r.Pop(); !ok {
			t.Fatal("Pop failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("CommandRing Push/Pop allocs = %v, want 0", allocs)
	}
}

func BenchmarkCommandRingPushPop(b *testing.B) {
	r := NewCommandRing(256)
	cmd := Command{Kind: CmdSetVoiceParams, VoiceID: 42, F0: 0.8, F1: 1.0}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r.Push(cmd)
		r.Pop()
	}
}

func BenchmarkEventRingPushPop(b *testing.B) {
	r := NewEventRing(256)
	ev := Event{Kind: EventVoiceFinished, VoiceID: 42}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r.Push(ev)
		r.Pop()
	}
}
