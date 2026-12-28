package source

import (
	"bytes"
	"testing"
)

// Baseline for the linear-interpolation resampler at a 1.2x speed change
// (nightcore-like), the per-frame cost inside the transcode path. 960 input
// frames resampled to 1152 output frames, stereo. Run with:
//
//	go test ./server/audio/source -run '^$' -bench . -benchmem
func BenchmarkResampleLinear(b *testing.B) {
	input := make([]int16, 960*OPUS_CHANNELS)
	output := make([]int16, 1152*OPUS_CHANNELS)
	for i := range input {
		input[i] = int16(i % 2000)
	}

	b.ResetTimer()
	for b.Loop() {
		resampleLinear(input, output)
	}
}

// Baseline for the Ogg demuxer's per-packet cost (page ingest + CRC check +
// payload allocation) on 481-byte Opus packets, one page per packet — the
// passthrough hot path. Each iteration builds a fresh 64-page stream so the
// measured work is readPacket, not stream construction.
func BenchmarkOGGReadPacket(b *testing.B) {
	var pages []byte
	for seq := range 64 {
		packet := append([]byte{0xfc}, make([]byte, 480)...)
		pages = append(pages, buildOGGPage([][]byte{packet}, uint32(seq), 0)...)
	}

	b.ResetTimer()
	for b.Loop() {
		demuxer := newOGGDemuxer(bytes.NewReader(pages))
		for range 64 {
			if _, err := demuxer.readPacket(); err != nil {
				b.Fatal(err)
			}
		}
	}
}
