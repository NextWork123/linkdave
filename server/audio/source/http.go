package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/shi-gg/linkdave/server/audio/filter"
)

// maxRedirects caps manual redirect following; loops and unsafe targets
// stop the walk earlier.
const maxRedirects = 5

// fetchAndProbe issues the source GET, following redirects with per-hop
// re-validation, and reads the first bytes of the body. The response stays
// open; the caller owns it and must close it (directly or through a prefixed
// reader).
func fetchAndProbe(ctx context.Context, urlStr, ip string) (*http.Response, []byte, error) {
	for hops := 0; ; hops++ {
		resp, err := fetch(ctx, urlStr, ip)
		if err != nil {
			return nil, nil, err
		}

		switch {
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
			rawProbe := make([]byte, PROBE_SIZE)
			rn, err := io.ReadFull(resp.Body, rawProbe)
			if err != nil && err != io.ErrUnexpectedEOF {
				resp.Body.Close()
				return nil, nil, fmt.Errorf("read initial data: %w", err)
			}
			return resp, rawProbe[:rn], nil

		case isRedirect(resp.StatusCode):
			location := resp.Header.Get("Location")
			resp.Body.Close()

			if location == "" {
				return nil, nil, fmt.Errorf("redirect without location (status %d)", resp.StatusCode)
			}
			if hops >= maxRedirects {
				return nil, nil, errors.New("too many redirects")
			}

			nextURL, nextIP, err := resolveRedirect(urlStr, location)
			if err != nil {
				return nil, nil, err
			}
			urlStr, ip = nextURL, nextIP

		default:
			resp.Body.Close()
			return nil, nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
		}
	}
}

func fetch(ctx context.Context, urlStr, ip string) (*http.Response, error) {
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", parsedURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", cfg.UserAgent)

	resp, err := clientForIP(ip).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch audio: %w", err)
	}

	return resp, nil
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// resolveRedirect resolves a Location header against the current URL and
// re-validates the target: a redirect must not slip past the scheme and
// private-IP checks the original URL went through.
func resolveRedirect(currentURL, location string) (string, string, error) {
	parsed, err := url.Parse(currentURL)
	if err != nil {
		return "", "", fmt.Errorf("parse URL: %w", err)
	}

	locationURL, err := url.Parse(location)
	if err != nil {
		return "", "", fmt.Errorf("parse redirect location: %w", err)
	}

	nextURL := parsed.ResolveReference(locationURL).String()

	ip, err := ValidateHost(nextURL)
	if err != nil {
		return "", "", fmt.Errorf("redirect target: %w", err)
	}

	return nextURL, ip, nil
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
