package source

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/hraban/opus"
	"github.com/shi-gg/linkdave/server/audio/filter"
)

const (
	oggPageHeaderSize    = 27
	oggMaxPacketSize     = 64 * 1024 // generous cap; real Opus packets are < 1.5KB
	oggMaxHeaderPackets  = 8         // OpusHead + OpusTags with slack
	maxOpusPacketSamples = 5760      // 120 ms at 48 kHz, the longest Opus frame
)

var (
	oggPageMagic  = []byte("OggS")
	opusHeadMagic = []byte("OpusHead")
	opusTagsMagic = []byte("OpusTags")
)

var errBadOggStream = errors.New("malformed Ogg Opus stream")

// oggCRCTable is the CRC-32 table Ogg uses: polynomial 0x04c11db7, no
// reflection, zero init and final XOR. Go's crc32 package is reflected, so
// the table is built here.
var oggCRCTable = func() [256]uint32 {
	var table [256]uint32
	for i := range table {
		crc := uint32(i) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
		table[i] = crc
	}
	return table
}()

func oggChecksum(crc uint32, data []byte) uint32 {
	for _, b := range data {
		crc = (crc << 8) ^ oggCRCTable[byte(crc>>24)^b]
	}
	return crc
}

func oggPageValid(header, segments, payload []byte) bool {
	stored := binary.LittleEndian.Uint32(header[22:26])

	var zeroCRCField [4]byte
	crc := oggChecksum(0, header[:22])
	crc = oggChecksum(crc, zeroCRCField[:])
	crc = oggChecksum(crc, header[26:])
	crc = oggChecksum(crc, segments)
	crc = oggChecksum(crc, payload)

	return crc == stored
}

// oggDemuxer assembles logical packets from Ogg pages. A lacing value of 255
// means the packet continues into the next segment or page; any other value
// ends it.
type oggDemuxer struct {
	reader  *bufio.Reader
	queue   [][]byte
	pending []byte
}

func newOGGDemuxer(r io.Reader) *oggDemuxer {
	return &oggDemuxer{reader: bufio.NewReader(r)}
}

// readPacket returns the next complete packet, reading pages as needed.
func (d *oggDemuxer) readPacket() ([]byte, error) {
	for len(d.queue) == 0 {
		segments, payload, err := d.readPage()
		if err != nil {
			return nil, err
		}
		if err := d.ingest(segments, payload); err != nil {
			return nil, err
		}
	}

	packet := d.queue[0]
	d.queue = d.queue[1:]
	return packet, nil
}

func (d *oggDemuxer) ingest(segments, payload []byte) error {
	offset := 0
	for _, seg := range segments {
		take := min(int(seg), len(payload)-offset)
		if take < 0 {
			take = 0
		}
		d.pending = append(d.pending, payload[offset:offset+take]...)
		offset += take

		if len(d.pending) > oggMaxPacketSize {
			return fmt.Errorf("ogg packet exceeds %d bytes", oggMaxPacketSize)
		}
		if seg < 255 {
			d.queue = append(d.queue, d.pending)
			d.pending = nil
		}
	}
	return nil
}

func (d *oggDemuxer) readPage() (segments, payload []byte, err error) {
	for {
		var header [oggPageHeaderSize]byte
		if _, err := io.ReadFull(d.reader, header[:]); err != nil {
			return nil, nil, err
		}
		if !bytes.HasPrefix(header[:], oggPageMagic) || header[4] != 0 {
			return nil, nil, errBadOggStream
		}

		segments = make([]byte, header[26])
		if _, err := io.ReadFull(d.reader, segments); err != nil {
			return nil, nil, err
		}

		payloadLen := 0
		for _, seg := range segments {
			payloadLen += int(seg)
		}
		payload = make([]byte, payloadLen)
		if _, err := io.ReadFull(d.reader, payload); err != nil {
			return nil, nil, err
		}

		// A page with a bad checksum is skipped: the segment table gives the
		// exact page size, so parsing stays in sync and only that page's
		// packets are lost.
		if !oggPageValid(header[:], segments, payload) {
			continue
		}

		return segments, payload, nil
	}
}

// parseOpusHead extracts the channel count from an OpusHead identification
// packet: magic(8) + version(1) + channels(1) + ...
func parseOpusHead(packet []byte) (int, error) {
	if len(packet) < 10 || !bytes.HasPrefix(packet, opusHeadMagic) {
		return 0, errBadOggStream
	}

	channels := int(packet[9])
	if channels < 1 || channels > 2 {
		return 0, fmt.Errorf("unsupported opus channel count: %d", channels)
	}
	return channels, nil
}

// readOpusHeaders skips the identification packets (OpusHead, OpusTags) and
// returns the channel count plus the first audio packet.
func readOpusHeaders(demux *oggDemuxer) (channels int, firstPacket []byte, err error) {
	for range oggMaxHeaderPackets {
		var packet []byte
		packet, err = demux.readPacket()
		if err != nil {
			return 0, nil, err
		}

		switch {
		case bytes.HasPrefix(packet, opusHeadMagic):
			if channels, err = parseOpusHead(packet); err != nil {
				return 0, nil, err
			}
		case bytes.HasPrefix(packet, opusTagsMagic):
			// Stream metadata, nothing to keep.
		default:
			if channels == 0 {
				return 0, nil, errBadOggStream
			}
			return channels, packet, nil
		}
	}

	return 0, nil, errBadOggStream
}

// opusPacketDurationMs decodes a packet with a throwaway decoder to learn its
// exact duration; Opus packets are self-describing, so no TOC table is needed.
func opusPacketDurationMs(packet []byte, channels int) (int, error) {
	decoder, err := opus.NewDecoder(OPUS_SAMPLE_RATE, channels)
	if err != nil {
		return 0, err
	}

	pcm := make([]int16, maxOpusPacketSamples*channels)
	samples, err := decoder.Decode(packet, pcm)
	if err != nil {
		return 0, err
	}

	return samples * 1000 / OPUS_SAMPLE_RATE, nil
}

func isSingleFrameStereo(packet []byte) bool {
	if len(packet) == 0 {
		return false
	}
	toc := packet[0]
	return toc>>2&1 == 1 && toc&3 == 0
}

// OpusSource plays an Ogg Opus stream (typical radio mounts). When packets
// already match what the voice pipeline emits — single-frame stereo 20ms — it
// forwards them untouched, saving a decode/re-encode generation and nearly all
// CPU. Anything else (mono, longer packets, filters) is transcoded to 20ms
// stereo 48kHz Opus frames.
type OpusSource struct {
	url         string
	body        io.ReadCloser
	demux       *oggDemuxer
	passthrough bool

	// Transcode state; nil when passthrough.
	decoder     *opus.Decoder
	encoder     *opus.Encoder
	filterProc  *filter.Processor
	srcChannels int

	resampleRatio          float64
	inputSamplesPerChannel int

	pcmQueue     []int16
	decodeBuf    []int16
	inputSamples []int16
	pcmSamples   []int16
	opusBuffer   []byte

	firstPacket []byte

	position atomic.Int64
	closed   atomic.Bool
	mutex    sync.Mutex
}

// NewOpusSource builds a source from an already-fetched Ogg Opus response.
// shortcut: startTimeMs is ignored — streams are treated as live and start at
// the live edge; add packet-skip resume if VOD Opus playback becomes common.
func NewOpusSource(resp *http.Response, probe []byte, urlStr string, filters *filter.Filters) (*OpusSource, error) {
	body := &prefixedReadCloser{
		Reader: io.MultiReader(bytes.NewReader(probe), resp.Body),
		closer: resp.Body,
	}
	demux := newOGGDemuxer(body)

	channels, firstPacket, err := readOpusHeaders(demux)
	if err != nil {
		body.Close()
		return nil, err
	}

	// Passthrough keeps the radio's own encoding. Filters need PCM, so any
	// filter forces the transcode path. An undecodable probe falls through to
	// transcode, which surfaces the real error.
	passthrough := false
	if filters == nil || filters.IsEmpty() {
		if isSingleFrameStereo(firstPacket) {
			if durationMs, err := opusPacketDurationMs(firstPacket, channels); err == nil {
				passthrough = durationMs == OPUS_FRAME_DURATION_MS
			}
		}
	}

	source := &OpusSource{
		url:         urlStr,
		body:        body,
		demux:       demux,
		passthrough: passthrough,
		srcChannels: channels,
		firstPacket: firstPacket,
	}

	if !passthrough {
		// Opus always decodes to 48 kHz, so there is nothing to resample
		// unless filters change the timing.
		filterProc, ratio, inputSamplesPerChannel := newFramePipeline(filters, 1.0)

		decoder, err := opus.NewDecoder(OPUS_SAMPLE_RATE, channels)
		if err != nil {
			body.Close()
			return nil, fmt.Errorf("create opus decoder: %w", err)
		}

		encoder, err := opus.NewEncoder(OPUS_SAMPLE_RATE, OPUS_CHANNELS, opus.AppAudio)
		if err != nil {
			body.Close()
			return nil, fmt.Errorf("create opus encoder: %w", err)
		}

		source.decoder = decoder
		source.encoder = encoder
		source.filterProc = filterProc
		source.resampleRatio = ratio
		source.inputSamplesPerChannel = inputSamplesPerChannel
		source.decodeBuf = make([]int16, maxOpusPacketSamples*channels)
		source.inputSamples = make([]int16, inputSamplesPerChannel*OPUS_CHANNELS)
		source.pcmSamples = make([]int16, OPUS_FRAME_SIZE*OPUS_CHANNELS)
		source.opusBuffer = make([]byte, OPUS_MAX_FRAME_BYTES)
	}

	return source, nil
}

func (s *OpusSource) ProvideOpusFrame() ([]byte, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Load() {
		return nil, io.EOF
	}

	if s.passthrough {
		return s.providePassthroughFrame()
	}
	return s.provideTranscodeFrame()
}

func (s *OpusSource) providePassthroughFrame() ([]byte, error) {
	packet := s.firstPacket
	s.firstPacket = nil
	if packet == nil {
		var err error
		packet, err = s.demux.readPacket()
		if err != nil {
			return nil, err
		}
	}

	s.position.Add(OPUS_FRAME_DURATION_MS)
	return packet, nil
}

func (s *OpusSource) provideTranscodeFrame() ([]byte, error) {
	needed := s.inputSamplesPerChannel * s.srcChannels
	for len(s.pcmQueue) < needed {
		packet := s.firstPacket
		s.firstPacket = nil
		if packet == nil {
			var err error
			packet, err = s.demux.readPacket()
			if err != nil {
				// EOF ends the track; a partial tail under one frame is
				// dropped, mirroring the MP3 source.
				return nil, err
			}
		}

		samples, err := s.decoder.Decode(packet, s.decodeBuf)
		if err != nil {
			return nil, fmt.Errorf("decode opus: %w", err)
		}
		s.pcmQueue = append(s.pcmQueue, s.decodeBuf[:samples*s.srcChannels]...)
	}

	frameSamples := s.pcmQueue[:needed]
	s.pcmQueue = s.pcmQueue[needed:]

	if s.srcChannels == 1 {
		for i := range s.inputSamplesPerChannel {
			sample := frameSamples[i]
			s.inputSamples[i*2] = sample
			s.inputSamples[i*2+1] = sample
		}
	} else {
		copy(s.inputSamples, frameSamples)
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

func (s *OpusSource) Close() {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Swap(true) {
		return
	}
	s.body.Close()
}

func (s *OpusSource) Position() int64 {
	return s.position.Load()
}

func (s *OpusSource) SeekTo(_ int64) error {
	return errors.New("seek not supported for HTTP streams")
}

func (s *OpusSource) Duration() int64 {
	return 0
}

func (s *OpusSource) CanSeek() bool {
	return false
}

func (s *OpusSource) URL() string {
	return s.url
}
