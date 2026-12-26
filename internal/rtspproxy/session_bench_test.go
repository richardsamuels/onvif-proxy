package rtspproxy

import (
	"bytes"
	"testing"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/pion/rtp"
)

// Include the RTSP interleaving header in the measured output, but exclude
// the FFmpeg process and socket I/O.
func BenchmarkRelayOutput(b *testing.B) {
	first := rtp.Packet{Header: rtp.Header{Version: 2, SSRC: 1234, PayloadType: 96}}
	pkt := rtp.Packet{Header: first.Header, Payload: make([]byte, 1188)}
	sent := 0
	forward := relayOutput(new(sessionBuffers), &first, 2, func(wire []byte) error { sent += len(wire); return nil }, func() { b.Fatal("write failed") })
	b.ReportAllocs()
	b.SetBytes(1200)
	for b.Loop() {
		pkt.SequenceNumber++
		forward(&pkt)
	}
	if sent != 1204*b.N {
		b.Fatalf("sent %d bytes", sent)
	}
}

func BenchmarkRelayInput(b *testing.B) {
	data := make([]byte, 1476)
	data[0] = '$'
	data[2], data[3] = 5, 192
	r := bytes.NewReader(data)
	buffers := new(sessionBuffers)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		r.Reset(data)
		frame, err := buffers.readFrame(r)
		if err != nil || len(frame) != len(data) {
			b.Fatal("bad frame")
		}
	}
}

func TestPreallocatedSessionBuffers(t *testing.T) {
	pool := newBufferPool(2)
	if len(pool) != 2 {
		t.Fatal("missing main and sub buffers")
	}
	main, sub, extra := pool.acquire(), pool.acquire(), pool.acquire()
	if main == sub || extra == main || extra == sub {
		t.Fatal("concurrent readers share memory")
	}
	pool.release(main)
	pool.release(sub)
	pool.release(extra)
	if len(pool) != 2 || pool.acquire() != main || pool.acquire() != sub {
		t.Fatal("expected bounded reuse after reconnect")
	}
	data := make([]byte, 65539)
	data[0] = '$'
	data[2], data[3] = 255, 255
	data[len(data)-1] = 42
	if frame, err := main.readFrame(bytes.NewReader(data)); err != nil || !bytes.Equal(frame, data) {
		t.Fatal("maximum frame did not round trip")
	}
}

func TestSessionVideoNegotiation(t *testing.T) {
	const sdp = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=Test\r\nt=0 0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\n"
	const mode = "a=fmtp:96 packetization-mode=1\r\n"
	const audio = "m=audio 0 RTP/AVP 96\r\na=rtpmap:96 opus/48000/2\r\n"
	for _, params := range []string{mode, "", "a=fmtp:96 profile-level-id=42001f;packetization-mode=0\r\n"} {
		res := &base.Response{Body: []byte(sdp + params)}
		if v := sessionVideo(res); v == nil || v.PacketizationMode != 1 || bytes.Count(res.Body, []byte("packetization-mode=1")) != 1 || bytes.Contains(res.Body, []byte("packetization-mode=0")) {
			t.Fatalf("unexpected SDP %s", res.Body)
		}
		if params != "" && params != mode && !bytes.Contains(res.Body, []byte("profile-level-id=42001f")) {
			t.Fatal("lost profile")
		}
	}
	for _, body := range []string{sdp + mode + audio, sdp + "a=fmtp:96 packetization-mode=2\r\n"} {
		if sessionVideo(&base.Response{Body: []byte(body)}) != nil {
			t.Fatal("unexpected remux for unsupported or ambiguous format")
		}
	}
}

func TestInterleavedVideoRTP(t *testing.T) {
	var packet [12]byte
	packet[0] = 0x80
	for _, kind := range []byte{96, 224, 97, 200, 201} {
		packet[1] = kind
		if isVideoRTP(packet[:], 96) != (kind == 96 || kind == 224) {
			t.Errorf("unexpected video match for byte %d", kind)
		}
	}
	if isVideoRTP(packet[:2], 96) || isVideoRTP(packet[:], 73) {
		t.Fatal("short frame or RTCP matched video")
	}
}
