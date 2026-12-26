package source

import (
	"errors"
	"testing"
	"time"
)

type fakeSource struct {
	err    error
	closed bool
}

func (f *fakeSource) ProvideOpusFrame() ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []byte{0xF8, 0xFF, 0xFE}, nil
}
func (f *fakeSource) Close()             { f.closed = true }
func (f *fakeSource) Position() int64    { return 0 }
func (f *fakeSource) SeekTo(int64) error { return nil }
func (f *fakeSource) Duration() int64    { return 0 }
func (f *fakeSource) CanSeek() bool      { return false }
func (f *fakeSource) URL() string        { return "fake://test" }

func shortenBackoff(t *testing.T) {
	t.Helper()
	original := liveRetryBackoff
	liveRetryBackoff = time.Millisecond
	t.Cleanup(func() { liveRetryBackoff = original })
}

func TestLiveRetrySourceRecovers(t *testing.T) {
	shortenBackoff(t)

	broken := &fakeSource{err: errors.New("stream died")}
	healthy := &fakeSource{}
	recreations := 0

	src := NewLiveRetrySource(broken, func() (Source, error) {
		recreations++
		return healthy, nil
	})

	frame, err := src.ProvideOpusFrame()
	if err != nil {
		t.Fatalf("expected recovery, got %v", err)
	}
	if len(frame) == 0 {
		t.Fatal("expected frame after recovery")
	}
	if recreations != 1 {
		t.Fatalf("recreations = %d, want 1", recreations)
	}
	if !broken.closed {
		t.Fatal("broken source not closed")
	}
	if healthy.closed {
		t.Fatal("healthy source closed")
	}
}

func TestLiveRetrySourceGivesUp(t *testing.T) {
	shortenBackoff(t)

	broken := &fakeSource{err: errors.New("stream died")}
	recreations := 0

	src := NewLiveRetrySource(broken, func() (Source, error) {
		recreations++
		return &fakeSource{err: errors.New("still broken")}, nil
	})

	if _, err := src.ProvideOpusFrame(); err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if recreations != liveRetryMaxRecreations {
		t.Fatalf("recreations = %d, want %d", recreations, liveRetryMaxRecreations)
	}
}

func TestLiveRetrySourceRecreateFailure(t *testing.T) {
	shortenBackoff(t)

	broken := &fakeSource{err: errors.New("stream died")}
	src := NewLiveRetrySource(broken, func() (Source, error) {
		return nil, errors.New("server down")
	})

	if _, err := src.ProvideOpusFrame(); err == nil {
		t.Fatal("expected error when re-creation fails")
	}
}

func TestLiveRetrySourcePassesEOF(t *testing.T) {
	shortenBackoff(t)

	recreations := 0
	src := NewLiveRetrySource(&fakeSource{err: ErrEOF}, func() (Source, error) {
		recreations++
		return &fakeSource{}, nil
	})

	_, err := src.ProvideOpusFrame()
	if !errors.Is(err, ErrEOF) {
		t.Fatalf("err = %v, want EOF", err)
	}
	if recreations != 0 {
		t.Fatalf("recreations = %d, want 0 for EOF", recreations)
	}
}

func TestLiveRetrySourceClose(t *testing.T) {
	shortenBackoff(t)

	inner := &fakeSource{}
	src := NewLiveRetrySource(inner, func() (Source, error) { return inner, nil })
	src.Close()

	if !inner.closed {
		t.Fatal("inner source not closed")
	}
}
