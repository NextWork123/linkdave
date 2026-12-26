package source

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// enableLocalSources lets the in-package tests fetch from httptest servers,
// which live on loopback; the real config keeps both disabled.
func enableLocalSources(t *testing.T) {
	t.Helper()
	original := cfg
	cfg.HTTPEnabled = true
	cfg.PrivateIPAddressEnabled = true
	t.Cleanup(func() { cfg = original })
}

func TestFetchAndProbeFollowsRedirects(t *testing.T) {
	enableLocalSources(t)

	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits++
		w.Write(cbrProbe())
	}))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/stream", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	src, err := NewHTTPSource(context.Background(), redirector.URL+"/start", "127.0.0.1", 0, nil)
	if err != nil {
		t.Fatalf("redirected source: %v", err)
	}
	defer src.Close()

	if _, isMP3 := src.(*MP3Source); !isMP3 {
		t.Fatalf("source = %T, want *MP3Source", src)
	}
	if targetHits != 1 {
		t.Fatalf("target hits = %d, want 1", targetHits)
	}
}

func TestFetchAndProbeRejectsUnsafeRedirect(t *testing.T) {
	enableLocalSources(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// .invalid is a reserved TLD that can never resolve.
		http.Redirect(w, r, "http://nonexistent.invalid/stream", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	_, err := NewHTTPSource(context.Background(), srv.URL, "127.0.0.1", 0, nil)
	if err == nil || !strings.Contains(err.Error(), "redirect target") {
		t.Fatalf("err = %v, want redirect target rejection", err)
	}
}

func TestFetchAndProbeRedirectLoop(t *testing.T) {
	enableLocalSources(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.String(), http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	_, err := NewHTTPSource(context.Background(), srv.URL, "127.0.0.1", 0, nil)
	if err == nil || err.Error() != "too many redirects" {
		t.Fatalf("err = %v, want too many redirects", err)
	}
}

func TestReadDeadlineConnFailsStalledReads(t *testing.T) {
	original := STREAM_READ_TIMEOUT
	STREAM_READ_TIMEOUT = 100 * time.Millisecond
	t.Cleanup(func() { STREAM_READ_TIMEOUT = original })

	a, b := net.Pipe()
	defer b.Close()

	// Nothing is ever written to the other end: the read must fail at the
	// deadline instead of blocking forever.
	if _, err := (&readDeadlineConn{Conn: a}).Read(make([]byte, 16)); err == nil {
		t.Fatal("expected read deadline error on stalled connection")
	}
}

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
