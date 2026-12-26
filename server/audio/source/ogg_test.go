package source

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hraban/opus"
	"github.com/shi-gg/linkdave/server/audio/filter"
)

// bitwiseOGGCRC computes the Ogg CRC without tables: polynomial 0x04c11db7,
// no reflection, init 0, no final XOR. It verifies the table-driven
// implementation against an independent formulation.
func bitwiseOGGCRC(data []byte) uint32 {
	crc := uint32(0)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func TestOGGCRCMatchesBitwise(t *testing.T) {
	data := []byte("the quick brown fox jumps over the lazy dog 0123456789")
	if got, want := oggChecksum(0, data), bitwiseOGGCRC(data); got != want {
		t.Fatalf("oggChecksum = %#08x, want %#08x", got, want)
	}
}

func oggLacing(p []byte) []byte {
	var segments []byte
	for len(p) >= 255 {
		segments = append(segments, 255)
		p = p[255:]
	}
	return append(segments, byte(len(p)))
}

// buildPage assembles a CRC-valid Ogg page from explicit segment and payload
// bytes, so tests can place packet boundaries wherever they need.
func buildPage(segments, payload []byte, seq uint32, headerType byte) []byte {
	page := make([]byte, 0, oggPageHeaderSize+len(segments)+len(payload))
	header := make([]byte, oggPageHeaderSize)
	copy(header, oggPageMagic)
	header[5] = headerType
	binary.LittleEndian.PutUint32(header[14:], 42)
	binary.LittleEndian.PutUint32(header[18:], seq)
	header[26] = byte(len(segments))
	page = append(page, header...)
	page = append(page, segments...)
	page = append(page, payload...)

	crc := oggChecksum(0, page[:22])
	crc = oggChecksum(crc, []byte{0, 0, 0, 0})
	crc = oggChecksum(crc, page[26:27+len(segments)])
	crc = oggChecksum(crc, page[27+len(segments):])
	binary.LittleEndian.PutUint32(page[22:26], crc)
	return page
}

func buildOGGPage(packets [][]byte, seq uint32, headerType byte) []byte {
	var segments, payload []byte
	for _, p := range packets {
		segments = append(segments, oggLacing(p)...)
		payload = append(payload, p...)
	}
	return buildPage(segments, payload, seq, headerType)
}

func TestOGGDemuxerPackets(t *testing.T) {
	small := []byte{1, 2, 3}
	exact := make([]byte, 255)
	for i := range exact {
		exact[i] = byte(i % 251)
	}
	spans := make([]byte, 605)
	for i := range spans {
		spans[i] = byte(i % 251)
	}

	// Page 1 carries a whole small packet plus the first 255 bytes of a packet
	// that continues on page 2 (a spanning packet's page portion must end with
	// a 255 lacing segment); page 3 packs several whole packets.
	page1 := buildPage([]byte{3, 255}, append(append([]byte{}, small...), spans[:255]...), 0, 0x02)
	page2 := buildPage([]byte{255, 95}, spans[255:], 1, 0x01)
	page3 := buildOGGPage([][]byte{exact, small}, 2, 0x00)

	demux := newOGGDemuxer(bytes.NewReader(bytes.Join([][]byte{page1, page2, page3}, nil)))

	for i, want := range [][]byte{small, spans, exact, small} {
		got, err := demux.readPacket()
		if err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("packet %d differs", i)
		}
	}
	if _, err := demux.readPacket(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestOGGDemuxerSkipsCorruptPage(t *testing.T) {
	good1 := buildOGGPage([][]byte{{1, 2, 3}}, 0, 0x02)
	corrupt := buildOGGPage([][]byte{{4, 5, 6}}, 1, 0x00)
	corrupt[len(corrupt)-1] ^= 0xFF // fail the checksum
	good2 := buildOGGPage([][]byte{{7, 8, 9}}, 2, 0x01)

	demux := newOGGDemuxer(bytes.NewReader(bytes.Join([][]byte{good1, corrupt, good2}, nil)))

	got, err := demux.readPacket()
	if err != nil || !bytes.Equal(got, []byte{1, 2, 3}) {
		t.Fatalf("first packet: %v %v", got, err)
	}
	// The corrupt page is skipped; the next valid page still arrives.
	got, err = demux.readPacket()
	if err != nil || !bytes.Equal(got, []byte{7, 8, 9}) {
		t.Fatalf("post-corruption packet: %v %v", got, err)
	}
}

func buildOpusHead(channels byte) []byte {
	head := make([]byte, 19)
	copy(head, opusHeadMagic)
	head[8] = 0 // version
	head[9] = channels
	binary.LittleEndian.PutUint32(head[12:], OPUS_SAMPLE_RATE)
	return head
}

func buildOpusTags() []byte {
	return []byte("OpusTags\x00\x00\x00\x00")
}

func TestParseOpusHead(t *testing.T) {
	channels, err := parseOpusHead(buildOpusHead(2))
	if err != nil || channels != 2 {
		t.Fatalf("channels = %d, err = %v", channels, err)
	}

	if _, err := parseOpusHead(buildOpusHead(6)); err == nil {
		t.Fatal("want error for 6 channels")
	}
	if _, err := parseOpusHead([]byte("OpusHead")); err == nil {
		t.Fatal("want error for short packet")
	}
	if _, err := parseOpusHead([]byte("NotOpusHead packet")); err == nil {
		t.Fatal("want error for wrong magic")
	}
}

// encodeOpusPackets encodes count real Opus packets of frameMs milliseconds
// from deterministic noise, so every packet is distinct.
func encodeOpusPackets(t *testing.T, count, channels, frameMs int) [][]byte {
	t.Helper()

	encoder, err := opus.NewEncoder(OPUS_SAMPLE_RATE, channels, opus.AppAudio)
	if err != nil {
		t.Fatal(err)
	}

	samplesPerChannel := OPUS_FRAME_SIZE * frameMs / OPUS_FRAME_DURATION_MS
	pcm := make([]int16, samplesPerChannel*channels)
	rng := rand.New(rand.NewSource(42))

	packets := make([][]byte, 0, count)
	for range count {
		for i := range pcm {
			pcm[i] = int16(rng.Intn(60000) - 30000)
		}
		buf := make([]byte, OPUS_MAX_FRAME_BYTES)
		n, err := encoder.Encode(pcm, buf)
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, buf[:n])
	}
	return packets
}

// oggStream wraps packets in a complete Ogg Opus stream: one page with the
// OpusHead and OpusTags packets, then one page per audio packet.
func oggStream(channels byte, packets [][]byte) []byte {
	pages := [][]byte{buildOGGPage([][]byte{buildOpusHead(channels), buildOpusTags()}, 0, 0x02)}
	for i, p := range packets {
		headerType := byte(0x00)
		if i == len(packets)-1 {
			headerType = 0x01 // EOS
		}
		pages = append(pages, buildOGGPage([][]byte{p}, uint32(i+1), headerType))
	}
	return bytes.Join(pages, nil)
}

func newTestOpusSource(t *testing.T, stream []byte, filters *filter.Filters) *OpusSource {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/ogg")
		w.Write(stream)
	}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })

	probe := make([]byte, PROBE_SIZE)
	rn, err := io.ReadFull(resp.Body, probe)
	if err != nil && err != io.ErrUnexpectedEOF {
		t.Fatal(err)
	}

	src, err := NewOpusSource(resp, probe[:rn], srv.URL, filters)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return src
}

func TestOpusSourcePassthrough(t *testing.T) {
	packets := encodeOpusPackets(t, 10, 2, 20)
	src := newTestOpusSource(t, oggStream(2, packets), nil)

	if !src.passthrough {
		t.Fatal("stereo 20ms stream should pass through")
	}

	for i, want := range packets {
		got, err := src.ProvideOpusFrame()
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %d differs from source packet", i)
		}
	}
	if _, err := src.ProvideOpusFrame(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
	if got, want := src.Position(), int64(len(packets)*OPUS_FRAME_DURATION_MS); got != want {
		t.Fatalf("position = %d, want %d", got, want)
	}
}

func TestOpusSourceTranscodeMono(t *testing.T) {
	packets := encodeOpusPackets(t, 10, 1, 20)
	src := newTestOpusSource(t, oggStream(1, packets), nil)

	if src.passthrough {
		t.Fatal("mono stream must transcode to stereo")
	}

	decoder, err := opus.NewDecoder(OPUS_SAMPLE_RATE, OPUS_CHANNELS)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, maxOpusPacketSamples*OPUS_CHANNELS)

	for range len(packets) {
		frame, err := src.ProvideOpusFrame()
		if err != nil {
			t.Fatal(err)
		}
		samples, err := decoder.Decode(frame, pcm)
		if err != nil {
			t.Fatal(err)
		}
		if samples != OPUS_FRAME_SIZE {
			t.Fatalf("output frame = %d samples, want %d", samples, OPUS_FRAME_SIZE)
		}
	}
	if _, err := src.ProvideOpusFrame(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
	if got, want := src.Position(), int64(len(packets)*OPUS_FRAME_DURATION_MS); got != want {
		t.Fatalf("position = %d, want %d", got, want)
	}
}

func TestOpusSourceTranscodeLongPackets(t *testing.T) {
	// 5 × 40ms stereo = 200ms, which must come out as 10 × 20ms frames.
	packets := encodeOpusPackets(t, 5, 2, 40)
	src := newTestOpusSource(t, oggStream(2, packets), nil)

	if src.passthrough {
		t.Fatal("40ms packets must transcode")
	}

	decoder, err := opus.NewDecoder(OPUS_SAMPLE_RATE, OPUS_CHANNELS)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, maxOpusPacketSamples*OPUS_CHANNELS)

	for range len(packets) * 2 {
		frame, err := src.ProvideOpusFrame()
		if err != nil {
			t.Fatal(err)
		}
		samples, err := decoder.Decode(frame, pcm)
		if err != nil {
			t.Fatal(err)
		}
		if samples != OPUS_FRAME_SIZE {
			t.Fatalf("output frame = %d samples, want %d", samples, OPUS_FRAME_SIZE)
		}
	}
	if _, err := src.ProvideOpusFrame(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestOpusSourceTranscodeWithFilters(t *testing.T) {
	// Filters need PCM, so even a passthrough-eligible stream transcodes.
	packets := encodeOpusPackets(t, 10, 2, 20)
	src := newTestOpusSource(t, oggStream(2, packets), &filter.Filters{Pitch: 1.1})

	if src.passthrough {
		t.Fatal("filters must force the transcode path")
	}

	decoder, err := opus.NewDecoder(OPUS_SAMPLE_RATE, OPUS_CHANNELS)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, maxOpusPacketSamples*OPUS_CHANNELS)

	frames := 0
	for {
		frame, err := src.ProvideOpusFrame()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		samples, err := decoder.Decode(frame, pcm)
		if err != nil {
			t.Fatal(err)
		}
		if samples != OPUS_FRAME_SIZE {
			t.Fatalf("output frame = %d samples, want %d", samples, OPUS_FRAME_SIZE)
		}
		frames++
	}
	if frames == 0 {
		t.Fatal("no frames produced")
	}
	if src.Position()%OPUS_FRAME_DURATION_MS != 0 {
		t.Fatalf("position %d is not a frame count", src.Position())
	}
}

// TestNewHTTPSourceDispatch verifies the sniffing dispatcher picks Opus for
// Ogg streams and MP3 otherwise, over a real HTTP fetch.
func TestNewHTTPSourceDispatch(t *testing.T) {
	packets := encodeOpusPackets(t, 3, 2, 20)
	stream := oggStream(2, packets)

	mp3Probe := cbrProbe()

	tests := []struct {
		name   string
		stream []byte
		wantOp bool
	}{
		{"ogg stream", stream, true},
		{"mp3 stream", mp3Probe, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write(tt.stream)
			}))
			t.Cleanup(srv.Close)

			src, err := NewHTTPSource(context.Background(), srv.URL, "127.0.0.1", 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()

			_, isOpus := src.(*OpusSource)
			if isOpus != tt.wantOp {
				t.Fatalf("opus source = %v, want %v", isOpus, tt.wantOp)
			}
		})
	}
}
