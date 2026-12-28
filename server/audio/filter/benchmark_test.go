package filter

import "testing"

// Baseline for the per-frame DSP cost of the heaviest filter combination
// (tremolo + vibrato, both of which evaluate math.Sin per sample) on one 20 ms
// stereo Opus frame at 48 kHz. Run with:
//
//	go test ./server/audio/filter -run '^$' -bench . -benchmem
func BenchmarkFilterProcessTremoloVibrato(b *testing.B) {
	processor := NewProcessor(&Filters{Enabled: []Type{Tremolo, Vibrato}}, testSampleRate)
	frame := sineSamples(440, 0.8, 960)

	b.ResetTimer()
	for b.Loop() {
		processor.Process(frame)
	}
}

// Baseline for the no-effect fast path (timescale only), the common case for
// unmodified playback.
func BenchmarkFilterProcessIdentity(b *testing.B) {
	processor := NewProcessor(&Filters{}, testSampleRate)
	frame := sineSamples(440, 0.8, 960)

	b.ResetTimer()
	for b.Loop() {
		processor.Process(frame)
	}
}
