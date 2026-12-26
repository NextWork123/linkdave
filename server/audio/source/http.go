package source

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/shi-gg/linkdave/server/audio/filter"
)

// fetchAndProbe issues the source GET and reads the first bytes of the body.
// The response stays open; the caller owns it and must close it (directly or
// through a prefixed reader).
func fetchAndProbe(ctx context.Context, urlStr, ip string) (*http.Response, []byte, error) {
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return nil, nil, fmt.Errorf("parse URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", parsedURL.String(), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", cfg.UserAgent)

	resp, err := clientForIP(ip).Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch audio: %w", err)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	rawProbe := make([]byte, PROBE_SIZE)
	rn, err := io.ReadFull(resp.Body, rawProbe)
	if err != nil && err != io.ErrUnexpectedEOF {
		resp.Body.Close()
		return nil, nil, fmt.Errorf("read initial data: %w", err)
	}

	return resp, rawProbe[:rn], nil
}

// NewHTTPSource sniffs the stream and picks a decoder: the Ogg magic means an
// Opus stream (typical for radio mounts), everything else is treated as MP3.
// One fetch serves both paths.
func NewHTTPSource(ctx context.Context, urlStr, ip string, startTimeMs int64, filters *filter.Filters) (Source, error) {
	resp, rawProbe, err := fetchAndProbe(ctx, urlStr, ip)
	if err != nil {
		return nil, err
	}

	// Source init must finish promptly: minimp3 ignores the context and
	// blocks forever waiting for a frame that never arrives on non-MP3 data,
	// which would hang the play request and leak the connection. Closing the
	// body at the bound makes the blocked read fail.
	timer := time.AfterFunc(SOURCE_INIT_TIMEOUT, func() { resp.Body.Close() })
	defer timer.Stop()

	if bytes.HasPrefix(rawProbe, oggPageMagic) {
		return NewOpusSource(resp, rawProbe, urlStr, filters)
	}

	return newMP3Source(ctx, resp, rawProbe, urlStr, ip, startTimeMs, filters)
}
