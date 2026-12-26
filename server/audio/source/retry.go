package source

import (
	"errors"
	"sync"
	"time"
)

const (
	// liveRetryMaxRecreations bounds how many times a live source is
	// re-created per frame request before the error is reported, so a dead
	// server eventually ends the track cleanly instead of looping forever.
	liveRetryMaxRecreations = 3
)

// liveRetryBackoff pauses between re-creation attempts so a dying server
// isn't hammered. A var so tests can shorten it.
var liveRetryBackoff = 500 * time.Millisecond

// liveRetrySource keeps a live (duration-less) source playing through
// transient stream drops: on a non-EOF error it re-creates the source from
// the live edge instead of ending the track. EOF (the stream ending on its
// own) passes through untouched.
type liveRetrySource struct {
	recreate func() (Source, error)

	mutex  sync.Mutex
	inner  Source
	closed bool
}

func NewLiveRetrySource(inner Source, recreate func() (Source, error)) Source {
	return &liveRetrySource{inner: inner, recreate: recreate}
}

func (r *liveRetrySource) ProvideOpusFrame() ([]byte, error) {
	for attempt := 0; ; attempt++ {
		r.mutex.Lock()
		inner := r.inner
		r.mutex.Unlock()

		frame, err := inner.ProvideOpusFrame()
		if err == nil || errors.Is(err, ErrEOF) || attempt >= liveRetryMaxRecreations {
			return frame, err
		}

		time.Sleep(liveRetryBackoff)

		next, rerr := r.recreate()
		if rerr != nil {
			return frame, err
		}

		r.mutex.Lock()
		if r.closed {
			r.mutex.Unlock()
			next.Close()
			return frame, err
		}
		r.inner = next
		r.mutex.Unlock()

		inner.Close()
	}
}

func (r *liveRetrySource) Close() {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	r.closed = true
	r.inner.Close()
}

func (r *liveRetrySource) Position() int64 {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.inner.Position()
}

func (r *liveRetrySource) SeekTo(positionMs int64) error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.inner.SeekTo(positionMs)
}

func (r *liveRetrySource) Duration() int64 {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.inner.Duration()
}

func (r *liveRetrySource) CanSeek() bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.inner.CanSeek()
}

func (r *liveRetrySource) URL() string {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.inner.URL()
}
