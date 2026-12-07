package pcm

import "testing"

func TestFormatFrameBytes(t *testing.T) {
	valid := []struct {
		f    Format
		want int
	}{
		{Format{Channels: 1, BitsPerSample: 8, SampleRate: 8000}, 1},
		{Format{Channels: 2, BitsPerSample: 8, SampleRate: 22050}, 2},
		{Format{Channels: 1, BitsPerSample: 16, SampleRate: 44100}, 2},
		{Format{Channels: 2, BitsPerSample: 16, SampleRate: 48000}, 4},
		{Format{Channels: 1, BitsPerSample: 24, SampleRate: 48000}, 3},
		{Format{Channels: 2, BitsPerSample: 24, SampleRate: 96000}, 6},
		{Format{Channels: 1, BitsPerSample: 32, SampleRate: 48000}, 4},
		{Format{Channels: 2, BitsPerSample: 32, SampleRate: 384000}, 8},
	}
	for _, tc := range valid {
		got, err := tc.f.FrameBytes()
		if err != nil {
			t.Errorf("Format%+v.FrameBytes() unexpected error: %v", tc.f, err)
		}
		if got != tc.want {
			t.Errorf("Format%+v.FrameBytes() = %d, want %d", tc.f, got, tc.want)
		}
	}

	invalid := []Format{
		{Channels: 0, BitsPerSample: 16, SampleRate: 48000},
		{Channels: 3, BitsPerSample: 16, SampleRate: 48000},
		{Channels: 2, BitsPerSample: 12, SampleRate: 48000},
		{Channels: 2, BitsPerSample: 64, SampleRate: 48000},
		{Channels: 2, BitsPerSample: 16, SampleRate: 0},
		{Channels: 2, BitsPerSample: 16, SampleRate: 384001},
	}
	for _, f := range invalid {
		if _, err := f.FrameBytes(); err == nil {
			t.Errorf("Format%+v.FrameBytes() succeeded, want error", f)
		}
	}
}
