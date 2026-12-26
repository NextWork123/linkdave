package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A stream that sends probe bytes then stalls must fail via the init
// watchdog instead of hanging forever in minimp3 (the pre-Opus /opus hang).
func TestNewHTTPSourceInitWatchdog(t *testing.T) {
	original := SOURCE_INIT_TIMEOUT
	SOURCE_INIT_TIMEOUT = 250 * time.Millisecond
	t.Cleanup(func() { SOURCE_INIT_TIMEOUT = original })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Non-MP3, non-Ogg body: the probe succeeds, then the stream stalls.
		w.Write(make([]byte, PROBE_SIZE))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		// Hold the connection open until the client (watchdog) goes away.
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	start := time.Now()
	_, err := NewHTTPSource(context.Background(), srv.URL, "127.0.0.1", 0, nil)
	if err == nil {
		t.Fatal("expected error for stalling non-MP3 stream")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("watchdog took %v, expected fail-fast", elapsed)
	}
}
