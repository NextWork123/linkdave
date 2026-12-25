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
