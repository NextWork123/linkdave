package source

import (
	"bytes"
	"io"
	"testing"
)

type countingReader struct {
	reader io.Reader
	bytes  int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.bytes += int64(n)
	return n, err
}

// cbrProbe is a single MPEG1 Layer III frame header (128 kbps, 44.1 kHz,
// 417 bytes) that minimp3 can decode far enough to expose stream info.
func cbrProbe() []byte {
	probe := make([]byte, 417)
	probe[0], probe[1], probe[2], probe[3] = 0xFF, 0xFB, 0x90, 0x00
	return probe
}

func TestEstimateStartOffset(t *testing.T) {
	probe := cbrProbe()

	t.Run("xing frame count maps time to bytes", func(t *testing.T) {
		// 1000 frames × 1152 samples / 44100 Hz ≈ 26122 ms over 417000 bytes.
		const contentLength = 417000
		offset := estimateStartOffset(probe, 1000, contentLength, 13061)
		if offset < 208400 || offset > 208600 {
			t.Fatalf("offset %d, want ~208500", offset)
		}
	})

	t.Run("cbr fallback uses first frame bitrate", func(t *testing.T) {
		// 128 kbps = 16000 bytes per second.
		if offset := estimateStartOffset(probe, 0, 10_000_000, 1000); offset != 16000 {
			t.Fatalf("offset %d, want 16000", offset)
		}
	})

	t.Run("offset clamps to last byte", func(t *testing.T) {
		if offset := estimateStartOffset(probe, 0, 20000, 2000); offset != 19999 {
			t.Fatalf("offset %d, want 19999", offset)
		}
	})

	t.Run("unknown length falls back", func(t *testing.T) {
		if offset := estimateStartOffset(probe, 0, -1, 1000); offset != -1 {
			t.Fatalf("offset %d, want -1", offset)
		}
	})
}

func TestEstimateDuration(t *testing.T) {
	if d := estimateDuration(1000, 417000, 44100, 128); d != 1000*1152*1000/44100 {
		t.Fatalf("duration %d, want xing-based", d)
	}
	// 128000 bytes × 8 bits / 128 kbps = 8000 ms.
	if d := estimateDuration(0, 128000, 44100, 128); d != 8000 {
		t.Fatalf("duration %d, want 8000", d)
	}
	if d := estimateDuration(0, -1, 44100, 0); d != 0 {
		t.Fatalf("duration %d, want 0", d)
	}
}

func TestDiscardSamples(t *testing.T) {
	// 48 kHz stereo 16-bit: one second = 48000 samples × 2 channels × 2 bytes.
	const secondBytes = 48000 * 2 * 2

	t.Run("discards exactly the requested duration", func(t *testing.T) {
		cr := &countingReader{reader: bytes.NewReader(make([]byte, secondBytes))}
		if err := discardSamples(cr, 250, 48000, 2); err != nil {
			t.Fatalf("discardSamples: %v", err)
		}
		if cr.bytes != secondBytes/4 {
			t.Fatalf("discarded %d bytes, want %d", cr.bytes, secondBytes/4)
		}
	})

	t.Run("stream shorter than start position ends cleanly", func(t *testing.T) {
		cr := &countingReader{reader: bytes.NewReader(make([]byte, secondBytes/2))}
		if err := discardSamples(cr, 5000, 48000, 2); err != nil {
			t.Fatalf("discardSamples: %v", err)
		}
		if cr.bytes != secondBytes/2 {
			t.Fatalf("discarded %d bytes, want %d", cr.bytes, secondBytes/2)
		}
	})
}
