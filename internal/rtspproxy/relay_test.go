package rtspproxy

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

const sessionSDP = "v=0\r\ns=test $ camera\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=fmtp:96 profile-level-id=42001f; packetization-mode=1\r\nm=audio 0 RTP/AVP 97\r\na=rtpmap:97 opus/48000/2\r\n"

func handshake(sdp string) string {
	return fmt.Sprintf("RTSP/1.0 200 OK\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", len(sdp), sdp) +
		"RTSP/1.0 200 OK\r\nTransport: RTP/AVP/TCP;unicast;interleaved=4-5\r\n\r\n" +
		"RTSP/1.0 200 OK\r\nTransport: RTP/AVP/TCP;unicast;interleaved=6-7\r\n\r\n"
}

func testFrame(channel, pt byte, seq uint16, payload []byte) []byte {
	frame := []byte{'$', channel, 0, 0, 0x80, pt, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}
	binary.BigEndian.PutUint16(frame[2:], uint16(len(payload)+12))
	binary.BigEndian.PutUint16(frame[6:], seq)
	return append(frame, payload...)
}

func runRelay(t *testing.T, in []byte) []byte {
	t.Helper()
	var dst bytes.Buffer
	if err := relayRTSP(&dst, iotest.HalfReader(bytes.NewReader(in))); err != io.EOF {
		t.Fatal(err)
	}
	return dst.Bytes()
}

func TestInterleavedRelay(t *testing.T) {
	const marked = 96 | 128
	data := bytes.Repeat([]byte{0x24, 0x0d, 0x0a}, 900)
	video := testFrame(4, marked, 65535, append([]byte{0x65}, data...))
	audio := testFrame(6, 97, 1, append([]byte{0x65}, data...))
	rtcp := testFrame(5, 200, 2, data)
	control := []byte("RTSP/1.0 200 OK\r\nContent-Length: 3\r\n\r\n$ab")
	next := testFrame(4, 96, 0, []byte{1})
	prefix := []byte(handshake(sessionSDP))
	got := runRelay(t, bytes.Join([][]byte{prefix, video, audio, rtcp, control, next}, nil))
	want := bytes.Join([][]byte{prefix,
		testFrame(4, 96, 65535, append([]byte{0x7c, 0x85}, data[:1186]...)),
		testFrame(4, 96, 0, append([]byte{0x7c, 5}, data[1186:2372]...)),
		testFrame(4, marked, 1, append([]byte{0x7c, 0x45}, data[2372:]...)),
		audio, rtcp, control, testFrame(4, 96, 2, []byte{1})}, nil)
	if !bytes.Equal(got, want) {
		t.Fatalf("incorrect RTP or control bytes, got %d bytes, want %d", len(got), len(want))
	}
}

func TestUnsupportedPassThrough(t *testing.T) {
	video := testFrame(4, 96, 9, bytes.Repeat([]byte{0x65}, 2000))
	for _, sdp := range []string{"", strings.Replace(sessionSDP, "mode=1", "mode=0", 1), strings.Replace(sessionSDP, "H264", "H265", 1), sessionSDP + "m=audio 0 RTP/AVP 96\r\n"} {
		in := append([]byte(handshake(sdp)), video...)
		if !bytes.Equal(runRelay(t, in), in) {
			t.Fatalf("modified unsupported stream %q", sdp)
		}
	}
}

func TestSplitAggregateAndExistingFragments(t *testing.T) {
	data := bytes.Repeat([]byte{9}, 1300)
	for _, tc := range []struct {
		name        string
		prefix      []byte
		first, last byte
	}{
		{"start", []byte{0x7c, 0x81}, 0x81, 1},
		{"middle", []byte{0x7c, 1}, 1, 1},
		{"end", []byte{0x7c, 0x41}, 1, 0x41},
		{"aggregate", []byte{0x78, 0, 2, 0x67, 1, 5, 21, 0x61}, 0x81, 0x41},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p packetizer
			var dst bytes.Buffer
			if err := p.forward(&dst, testFrame(4, 96, 1, append(tc.prefix, data...)), true); err != nil {
				t.Fatal(err)
			}
			var want []byte
			seq := uint16(1)
			if tc.name == "aggregate" {
				want = testFrame(4, 96, seq, []byte{0x67, 1})
				seq++
			}
			want = append(want, testFrame(4, 96, seq, append([]byte{0x7c, tc.first}, data[:1186]...))...)
			want = append(want, testFrame(4, 96, seq+1, append([]byte{0x7c, tc.last}, data[1186:]...))...)
			if !bytes.Equal(dst.Bytes(), want) {
				t.Fatalf("unexpected fragments (%d bytes)", dst.Len())
			}
		})
	}
}

func TestRTPHeaderAndPadding(t *testing.T) {
	// One CSRC, an extension containing one word, and four bytes of padding.
	header := []byte{0, 1, 2, 3, 0xbe, 0xde, 0, 1, 9, 8, 7, 6}
	data := bytes.Repeat([]byte{7}, 1300)
	frame := testFrame(4, 224, 42, bytes.Join([][]byte{header, {0x65}, data, {0, 0, 0, 4}}, nil))
	frame[4] = 0xb1
	var p packetizer
	var dst bytes.Buffer
	if err := p.forward(&dst, frame, true); err != nil {
		t.Fatal(err)
	}
	first := testFrame(4, 96, 42, bytes.Join([][]byte{header, {0x7c, 0x85}, data[:1174]}, nil))
	last := testFrame(4, 224, 43, bytes.Join([][]byte{header, {0x7c, 0x45}, data[1174:]}, nil))
	first[4], last[4] = 0x91, 0x91
	if !bytes.Equal(dst.Bytes(), append(first, last...)) {
		t.Fatal("incorrect CSRC, extension or padding handling")
	}
}

func TestMalformedAggregate(t *testing.T) {
	// A valid first NAL followed by a truncated second one.
	payload := append([]byte{0x78, 0, 1, 0x67, 0xff, 0xff}, bytes.Repeat([]byte{1}, 1300)...)
	in := append([]byte(handshake(sessionSDP)), testFrame(4, 96, 5, payload)...)
	if !bytes.Equal(runRelay(t, in), in) {
		t.Fatal("partially forwarded malformed aggregate")
	}
}
