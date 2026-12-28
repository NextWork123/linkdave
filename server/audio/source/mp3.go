package source

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/hraban/opus"
	"github.com/shi-gg/linkdave/server/audio/filter"
	"github.com/shi-gg/minimp3"
)

const (
	OPUS_SAMPLE_RATE       = 48000
	OPUS_CHANNELS          = 2
	OPUS_FRAME_SIZE        = 960
	OPUS_FRAME_DURATION_MS = OPUS_FRAME_SIZE * 1000 / OPUS_SAMPLE_RATE
	OPUS_MAX_FRAME_BYTES   = 4000

	DIAL_TIMEOUT       = 30 * time.Second
	KEEPALIVE_INTERVAL = 30 * time.Second

	PROBE_SIZE = 4096

	MPEG1_SAMPLES_PER_FRAME     = 1152
	MPEG2_SAMPLES_PER_FRAME     = 576
	MPEG2_SAMPLE_RATE_THRESHOLD = 32000

	XING_FLAGS_OFFSET     = 4
	XING_DATA_OFFSET      = 8
	XING_FRAME_COUNT_SIZE = 4

	VBRI_FRAME_COUNT_OFFSET = 14
	VBRI_MIN_SIZE           = 18

	BITS_PER_BYTE = 8
)

var baseTransport = &http.Transport{
	ResponseHeaderTimeout: DIAL_TIMEOUT,
	DialContext: (&net.Dialer{
		Timeout:   DIAL_TIMEOUT,
		KeepAlive: KEEPALIVE_INTERVAL,
	}).DialContext,
	// Audio streams are already compressed; transparent gzip would only add a
	// decompression + buffering layer that can stall live playback.
	DisableCompression: true,
	// Cap the pool so a burst of sources cannot exhaust file descriptors, and
	// reclaim idle connections. Streams open one connection per host, so these
	// limits never throttle legitimate use.
	MaxConnsPerHost:     16,
	MaxIdleConns:        128,
	MaxIdleConnsPerHost: 8,
	IdleConnTimeout:     90 * time.Second,
}

const (
	IP_CLIENT_TTL          = 5 * time.Minute
	IP_CLIENT_SWEEP_PERIOD = time.Minute
)

// SOURCE_INIT_TIMEOUT bounds how long source creation may take. It matches
// the client's 30s REST timeout: anything slower would have lost its client
// anyway, so failing fast leaks nothing. A var so tests can shorten it.
var SOURCE_INIT_TIMEOUT = 30 * time.Second

// STREAM_READ_TIMEOUT fails stream reads that make no progress for this long.
// A var so tests can shorten it.
var STREAM_READ_TIMEOUT = 15 * time.Second

// readDeadlineConn fails reads that make no progress for STREAM_READ_TIMEOUT,
// so a server that stalls while keeping the TCP connection alive cannot hang
// the audio pipeline forever (TCP keepalive only rescues truly dead peers).
type readDeadlineConn struct {
	net.Conn
}

func (c *readDeadlineConn) Read(p []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(STREAM_READ_TIMEOUT)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

type ipClientEntry struct {
	client   *http.Client
	lastUsed atomic.Int64 // unix nanos
}

var (
	clientByIP        sync.Map // string -> *ipClientEntry
	ipClientSweepOnce sync.Once
)

func clientForIP(ip string) *http.Client {
	if v, ok := clientByIP.Load(ip); ok {
		entry := v.(*ipClientEntry)
		entry.lastUsed.Store(time.Now().UnixNano())
		return entry.client
	}

	dialer := &net.Dialer{
		Timeout:   DIAL_TIMEOUT,
		KeepAlive: KEEPALIVE_INTERVAL,
	}

	transport := baseTransport.Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("failed to parse address %q: %w", addr, err)
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
		if err != nil {
			return nil, err
		}
		return &readDeadlineConn{Conn: conn}, nil
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	entry := &ipClientEntry{client: client}
	entry.lastUsed.Store(time.Now().UnixNano())
	if existing, loaded := clientByIP.LoadOrStore(ip, entry); loaded {
		return existing.(*ipClientEntry).client
	}

	ipClientSweepOnce.Do(startIPClientSweeper)
	return client
}

// startIPClientSweeper evicts clients idle for IP_CLIENT_TTL so per-IP
// connection pools don't grow without bound when sources come from a large or
// rotating set of hosts.
func startIPClientSweeper() {
	go func() {
		ticker := time.NewTicker(IP_CLIENT_SWEEP_PERIOD)
		defer ticker.Stop()

		for range ticker.C {
			cutoff := time.Now().Add(-IP_CLIENT_TTL).UnixNano()
			clientByIP.Range(func(key, value any) bool {
				entry := value.(*ipClientEntry)
				if entry.lastUsed.Load() < cutoff {
					clientByIP.Delete(key)
					entry.client.CloseIdleConnections()
				}
				return true
			})
		}
	}()
}

type MP3Source struct {
	url       string
	body      io.ReadCloser
	decoder   *minimp3.Decoder
	pcmReader io.Reader
	encoder   *opus.Encoder

	pcmBuffer    []byte
	inputSamples []int16
	pcmSamples   []int16
	opusBuffer   []byte

	srcSampleRate int
	srcChannels   int
	resampleRatio float64
	duration      int64

	filterProc *filter.Processor

	position atomic.Int64
	closed   atomic.Bool
	mutex    sync.Mutex
}

func newMP3Source(ctx context.Context, resp *http.Response, rawProbe []byte, urlStr, ip string, startTimeMs int64, filters *filter.Filters) (*MP3Source, error) {
	xingFrames := parseXingFrames(rawProbe)

	var source *MP3Source
	if startTimeMs > 0 {
		source = newRangeMP3Source(ctx, urlStr, ip, rawProbe, xingFrames, resp.ContentLength, startTimeMs, filters)
	}

	if source == nil {
		reader := &prefixedReadCloser{
			Reader: io.MultiReader(bytes.NewReader(rawProbe), resp.Body),
			closer: resp.Body,
		}

		var err error
		source, err = NewMP3SourceFromReader(reader, urlStr, startTimeMs, filters)
		if err != nil {
			return nil, err
		}
	} else {
		resp.Body.Close()
	}

	source.duration = estimateDuration(xingFrames, resp.ContentLength, source.srcSampleRate, source.decoder.Kbps)

	return source, nil
}

// newRangeMP3Source best-effort resumes a stream near startTimeMs with an HTTP
// Range request, skipping the O(startTime) decode-and-discard the fallback
// needs. It returns nil when the offset can't be estimated or the server
// ignores Range. minimp3 resyncs on the next frame boundary, so starting
// mid-stream is safe; playback position is approximate within one frame.
func newRangeMP3Source(ctx context.Context, urlStr, ip string, rawProbe []byte, xingFrames, contentLength, startTimeMs int64, filters *filter.Filters) *MP3Source {
	offset := estimateStartOffset(rawProbe, xingFrames, contentLength, startTimeMs)
	if offset < 0 {
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, "GET", urlStr, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", cfg.UserAgent)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))

	resp, err := clientForIP(ip).Do(req)
	if err != nil {
		return nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil
	}

	// Same init bound as NewHTTPSource: a range response that never delivers
	// a decodable frame must not hang the fallback path either.
	timer := time.AfterFunc(SOURCE_INIT_TIMEOUT, func() { resp.Body.Close() })
	source, err := NewMP3SourceFromReader(resp.Body, urlStr, 0, filters)
	timer.Stop()
	if err != nil {
		resp.Body.Close()
		return nil
	}

	source.position.Store(startTimeMs)
	return source
}

// estimateStartOffset maps startTimeMs to a byte offset in the stream, clamped
// to the last byte. It returns -1 when the mapping isn't possible (unknown
// length or undecodable probe), leaving the caller to fall back.
func estimateStartOffset(rawProbe []byte, xingFrames, contentLength, startTimeMs int64) int64 {
	if contentLength <= 0 {
		return -1
	}

	probeDec, _, _ := minimp3.DecodeFull(rawProbe)
	if probeDec.SampleRate <= 0 {
		return -1
	}

	if xingFrames > 0 {
		durationMs := xingFrames * samplesPerFrame(probeDec.SampleRate) * 1000 / int64(probeDec.SampleRate)
		if durationMs > 0 {
			return min(contentLength*startTimeMs/durationMs, contentLength-1)
		}
	}

	// CBR fallback: bytes = ms * kbit/s / 8 / 1000.
	if probeDec.Kbps > 0 {
		return min(startTimeMs*int64(probeDec.Kbps)/BITS_PER_BYTE, contentLength-1)
	}

	return -1
}

// estimateDuration computes the track duration from the Xing/Info/VBRI frame
// count when present, else from content length and bitrate (CBR assumption).
func estimateDuration(xingFrames, contentLength int64, sampleRate, kbps int) int64 {
	if xingFrames > 0 && sampleRate > 0 {
		return xingFrames * samplesPerFrame(sampleRate) * 1000 / int64(sampleRate)
	}

	if contentLength > 0 && kbps > 0 {
		return contentLength * BITS_PER_BYTE / int64(kbps)
	}

	return 0
}

func samplesPerFrame(sampleRate int) int64 {
	if sampleRate < MPEG2_SAMPLE_RATE_THRESHOLD {
		return MPEG2_SAMPLES_PER_FRAME
	}
	return MPEG1_SAMPLES_PER_FRAME
}

type prefixedReadCloser struct {
	io.Reader
	closer io.Closer
}

func (r *prefixedReadCloser) Close() error {
	return r.closer.Close()
}

var (
	tagXing = []byte("Xing")
	tagInfo = []byte("Info")
	tagVBRI = []byte("VBRI")
)

func parseXingFrames(data []byte) int64 {
	for _, tag := range [2][]byte{tagXing, tagInfo} {
		idx := bytes.Index(data, tag)
		if idx < 0 || idx+XING_DATA_OFFSET > len(data) {
			continue
		}

		flags := binary.BigEndian.Uint32(data[idx+XING_FLAGS_OFFSET:])
		offset := idx + XING_DATA_OFFSET

		if flags&1 != 0 {
			if offset+XING_FRAME_COUNT_SIZE > len(data) {
				continue
			}

			return int64(binary.BigEndian.Uint32(data[offset:]))
		}
	}

	if idx := bytes.Index(data, tagVBRI); idx >= 0 && idx+VBRI_MIN_SIZE <= len(data) {
		return int64(binary.BigEndian.Uint32(data[idx+VBRI_FRAME_COUNT_OFFSET:]))
	}

	return 0
}

func NewMP3SourceFromReader(reader io.ReadCloser, url string, startTimeMs int64, filters *filter.Filters) (*MP3Source, error) {
	decoder, err := minimp3.NewDecoder(reader)
	if err != nil {
		reader.Close()
		return nil, fmt.Errorf("create mp3 decoder: %w", err)
	}

	probe := make([]byte, PROBE_SIZE)
	n, err := decoder.Read(probe)
	if err != nil && err != io.EOF {
		decoder.Close()
		reader.Close()
		return nil, fmt.Errorf("probe mp3 stream: %w", err)
	}
	if n == 0 {
		decoder.Close()
		reader.Close()
		return nil, fmt.Errorf("empty mp3 stream")
	}

	srcSampleRate := decoder.SampleRate
	srcChannels := decoder.Channels
	if srcChannels < 1 || srcChannels > 2 {
		decoder.Close()
		reader.Close()
		return nil, fmt.Errorf("unsupported channel count: %d", srcChannels)
	}

	pcmReader := io.MultiReader(bytes.NewReader(probe[:n]), decoder)

	// Migration and start_time playback must resume at startTimeMs, not
	// restart the track: drop decoded audio up to that point. This is the
	// fallback for servers that ignore Range (see newRangeMP3Source).
	if startTimeMs > 0 {
		if err := discardSamples(pcmReader, startTimeMs, srcSampleRate, srcChannels); err != nil {
			decoder.Close()
			reader.Close()
			return nil, fmt.Errorf("seek to start position: %w", err)
		}
	}

	baseResampleRatio := float64(OPUS_SAMPLE_RATE) / float64(srcSampleRate)
	filterProc, effectiveResampleRatio, inputSamplesPerChannel := newFramePipeline(filters, baseResampleRatio)

	inputFrameBytes := inputSamplesPerChannel * srcChannels * 2
	sampleAlign := srcChannels * 2
	inputFrameBytes = ((inputFrameBytes + sampleAlign - 1) / sampleAlign) * sampleAlign

	encoder, err := opus.NewEncoder(OPUS_SAMPLE_RATE, OPUS_CHANNELS, opus.AppAudio)
	if err != nil {
		decoder.Close()
		reader.Close()
		return nil, fmt.Errorf("create opus encoder: %w", err)
	}

	source := &MP3Source{
		url:           url,
		body:          reader,
		decoder:       decoder,
		pcmReader:     pcmReader,
		encoder:       encoder,
		pcmBuffer:     make([]byte, inputFrameBytes),
		inputSamples:  make([]int16, inputSamplesPerChannel*OPUS_CHANNELS),
		pcmSamples:    make([]int16, OPUS_FRAME_SIZE*OPUS_CHANNELS),
		opusBuffer:    make([]byte, OPUS_MAX_FRAME_BYTES),
		srcSampleRate: srcSampleRate,
		srcChannels:   srcChannels,
		resampleRatio: effectiveResampleRatio,
		filterProc:    filterProc,
	}

	source.position.Store(startTimeMs)

	return source, nil
}

func (s *MP3Source) ProvideOpusFrame() ([]byte, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Load() || len(s.pcmBuffer) == 0 {
		return nil, io.EOF
	}

	_, err := io.ReadFull(s.pcmReader, s.pcmBuffer)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("read pcm: %w", err)
	}

	numSamplesPerChannel := len(s.pcmBuffer) / (s.srcChannels * 2)
	rawSamples := unsafe.Slice((*int16)(unsafe.Pointer(&s.pcmBuffer[0])), len(s.pcmBuffer)/2)

	if s.srcChannels == 1 {
		for i := range numSamplesPerChannel {
			sample := rawSamples[i]
			s.inputSamples[i*2] = sample
			s.inputSamples[i*2+1] = sample
		}
	} else {
		copy(s.inputSamples, rawSamples)
	}

	if s.resampleRatio != 1.0 {
		resampleLinear(s.inputSamples, s.pcmSamples)
	} else {
		copy(s.pcmSamples, s.inputSamples)
	}

	if s.filterProc != nil {
		s.filterProc.Process(s.pcmSamples)
	}

	numBytes, err := s.encoder.Encode(s.pcmSamples, s.opusBuffer)
	if err != nil {
		return nil, fmt.Errorf("encode opus: %w", err)
	}

	s.position.Add(OPUS_FRAME_DURATION_MS)

	return s.opusBuffer[:numBytes], nil
}

// newFramePipeline builds the filter processor and computes how many input
// samples per channel feed one output frame, compensating for the pitch and
// time scaling the filters apply.
func newFramePipeline(filters *filter.Filters, baseResampleRatio float64) (filterProc *filter.Processor, effectiveResampleRatio float64, inputSamplesPerChannel int) {
	effectiveResampleRatio = baseResampleRatio
	if filters != nil && !filters.IsEmpty() {
		filterProc = filter.NewProcessor(filters, float64(OPUS_SAMPLE_RATE))
		effectiveResampleRatio = baseResampleRatio / (filterProc.PitchRatio() * filterProc.TimescaleRatio())
	}

	inputSamplesPerChannel = int(float64(OPUS_FRAME_SIZE) / effectiveResampleRatio)
	return filterProc, effectiveResampleRatio, max(1, min(inputSamplesPerChannel, OPUS_FRAME_SIZE*4))
}

// resampleLinear resamples input to output length with linear interpolation.
func resampleLinear(input, output []int16) {
	inputLen := len(input) / OPUS_CHANNELS
	outputLen := len(output) / OPUS_CHANNELS

	step := (inputLen << 16) / outputLen

	if inputLen < 2 {
		for ch := range OPUS_CHANNELS {
			val := int16(0)
			if len(input) > ch {
				val = input[ch]
			}
			for i := range outputLen {
				output[i*OPUS_CHANNELS+ch] = val
			}
		}
		return
	}

	for i := range outputLen {
		fp := i * step
		srcIdx := fp >> 16
		frac := int32(fp & 0xffff)

		if srcIdx >= inputLen-1 {
			srcIdx = inputLen - 2
			frac = 0xffff
		}

		base0 := srcIdx * OPUS_CHANNELS
		base1 := base0 + OPUS_CHANNELS

		s0_0 := int32(input[base0])
		s1_0 := int32(input[base1])
		output[i*OPUS_CHANNELS] = int16(s0_0 + ((s1_0 - s0_0) * frac >> 16))

		s0_1 := int32(input[base0+1])
		s1_1 := int32(input[base1+1])
		output[i*OPUS_CHANNELS+1] = int16(s0_1 + ((s1_1 - s0_1) * frac >> 16))
	}
}

func (s *MP3Source) Close() {
	if s.closed.Swap(true) {
		return
	}

	s.body.Close()

	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.decoder.Close()
	s.decoder = nil
	s.pcmReader = nil
	s.body = nil
}

func (s *MP3Source) Position() int64 {
	return s.position.Load()
}

func (s *MP3Source) SeekTo(positionMs int64) error {
	return errors.New("seek not supported for HTTP streams")
}

func (s *MP3Source) Duration() int64 {
	return s.duration
}

func (s *MP3Source) CanSeek() bool {
	return false
}

func (s *MP3Source) URL() string {
	return s.url
}

// discardSamples consumes decoded PCM up to startTimeMs. If the stream ends
// first, the source simply EOFs on its first frame (track already over).
func discardSamples(r io.Reader, startTimeMs int64, sampleRate, channels int) error {
	target := startTimeMs * int64(sampleRate) / 1000 * int64(channels) * 2
	buf := make([]byte, 32*1024)
	var discarded int64

	for discarded < target {
		n, err := io.ReadFull(r, buf[:min(int64(len(buf)), target-discarded)])
		discarded += int64(n)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
	}

	return nil
}
