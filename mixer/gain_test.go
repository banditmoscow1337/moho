package mixer

import (
	"math"
	"testing"
	"time"

	"github.com/banditmoscow1337/moho/pcm"
)

func TestDriverVoiceCategoryGainAndRamp(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(4, b)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if d.MasterGain() != 1.0 {
		t.Fatalf("default MasterGain = %v, want 1.0", d.MasterGain())
	}
	if d.CategoryGain("sfx") != 1.0 {
		t.Fatalf("default CategoryGain = %v, want 1.0", d.CategoryGain("sfx"))
	}

	s := testSound("tone", []byte{0, 64}) // 0.5
	s.Category = "sfx"
	id, err := d.Play(s, 1, true)
	if err != nil || id == 0 {
		t.Fatalf("Play failed: id=%d err=%v", id, err)
	}

	if err := d.SetVoiceGain(id, 0.5); err != nil {
		t.Fatal(err)
	}
	if g, ok := d.VoiceGain(id); !ok || g != 0.5 {
		t.Fatalf("VoiceGain = (%v, %v), want (0.5, true)", g, ok)
	}
	if err := d.SetCategoryGain("sfx", 0.5); err != nil {
		t.Fatal(err)
	}
	if g := d.CategoryGain("sfx"); g != 0.5 {
		t.Fatalf("CategoryGain = %v, want 0.5", g)
	}

	// 0.5 (PCM) * 0.5 (voice) * 0.5 (category) * 1.0 (master) = 0.125.
	if got := renderSound(b, 1)[0]; math.Abs(float64(got-0.125)) > 1e-6 {
		t.Fatalf("voice+category gain sample = %v, want 0.125", got)
	}

	// Invalid gains and unknown voices must be rejected.
	if err := d.SetVoiceGain(id, -0.1); err == nil {
		t.Fatal("negative voice gain accepted")
	}
	if err := d.SetVoiceGain(9999, 0.5); err == nil {
		t.Fatal("unknown voice accepted")
	}
	if err := d.SetCategoryGain("sfx", math.Inf(1)); err == nil {
		t.Fatal("Inf category gain accepted")
	}

	// Smooth master ramp from 1.0 to 0.0 over 4 frames at 48 kHz.
	dur := time.Duration(math.Round(4 * float64(time.Second) / soundOutputRate))
	if err := d.RampMasterGain(0.0, dur); err != nil {
		t.Fatal(err)
	}
	got := renderSound(b, 4)
	if !(got[0] > got[2] && got[2] > got[4] && got[4] > got[6]) {
		t.Fatalf("master ramp not strictly decreasing: L=[%v %v %v %v]", got[0], got[2], got[4], got[6])
	}
	if got[6] != 0 {
		t.Fatalf("final master ramp sample = %v, want 0", got[6])
	}
}

func TestDriverSoftClipOption(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(2, b, WithSoftClip(true))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	s1 := testSound("a", []byte{0, 64}) // 0.5
	s2 := testSound("b", []byte{0, 64}) // 0.5; sum = 1.0 -> soft-clips to ~0.988
	if _, err := d.Play(s1, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Play(s2, 1, true); err != nil {
		t.Fatal(err)
	}
	got := renderSound(b, 1)[0]
	if got <= pcm.DefaultSoftClipKnee || got >= 1.0 {
		t.Fatalf("soft-clipped sum = %v, want strictly in (0.95, 1.0)", got)
	}
}


func TestDriverVoicePanAndRamp(t *testing.T) {
	b := &testBackend{}
	d, err := NewWithBackend(2, b)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	s := testSound("mono", []byte{0, 64}) // 0.5
	id, err := d.Play(s, 1, true)
	if err != nil || id == 0 {
		t.Fatalf("Play failed: id=%d err=%v", id, err)
	}
	if p, ok := d.VoicePan(id); !ok || p != 0 {
		t.Fatalf("default VoicePan = (%v, %v), want (0, true)", p, ok)
	}
	if err := d.SetVoicePan(id, -1.5); err == nil {
		t.Fatal("out-of-range pan accepted")
	}
	if err := d.SetVoicePan(id, math.NaN()); err == nil {
		t.Fatal("NaN pan accepted")
	}

	// Full left: L = 0.5, R = 0.
	if err := d.SetVoicePan(id, -1.0); err != nil {
		t.Fatal(err)
	}
	got := renderSound(b, 1)
	if math.Abs(float64(got[0]-0.5)) > 1e-6 || got[1] != 0 {
		t.Fatalf("full left pan = %v, want [0.5 0]", got)
	}

	// Smooth ramp from full left (-1) to full right (+1) over 4 frames at 48 kHz.
	dur := time.Duration(math.Round(4 * float64(time.Second) / soundOutputRate))
	if err := d.RampVoicePan(id, 1.0, dur); err != nil {
		t.Fatal(err)
	}
	if p, ok := d.VoicePan(id); !ok || p != 1.0 {
		t.Fatalf("VoicePan after ramp = (%v, %v), want (1, true)", p, ok)
	}
	ramped := renderSound(b, 4)
	if !(ramped[0] > ramped[2] && ramped[2] > ramped[4] && ramped[4] > ramped[6]) {
		t.Fatalf("left channel did not decrease during pan ramp: %v", ramped)
	}
	if !(ramped[1] < ramped[3] && ramped[3] < ramped[5] && ramped[5] < ramped[7]) {
		t.Fatalf("right channel did not increase during pan ramp: %v", ramped)
	}
	if ramped[6] != 0 || math.Abs(float64(ramped[7]-0.5)) > 1e-6 {
		t.Fatalf("final pan frame = (%v, %v), want (0, 0.5)", ramped[6], ramped[7])
	}
}
