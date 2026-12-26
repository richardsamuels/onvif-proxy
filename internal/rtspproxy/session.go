package rtspproxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/conn"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
	"github.com/bluenviron/gortsplib/v5/pkg/sdpunmarshaler"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

// Leave authorization headers untouched. Only configured presentations
// can be described and only the fixed camera address can receive requests.
func (h *readerServer) forwardRequests(client, camera net.Conn, send func([]byte) error) {
	requests := conn.NewConn(bufio.NewReader(client), camera)
	described := false
	for {
		msg, err := requests.Read()
		if err != nil {
			return
		}
		switch v := msg.(type) {
		case *base.Request:
			switch v.Method {
			case base.Describe:
				if v.URL == nil || h.sources[streamRoute(v.URL.Path, v.URL.RawQuery)] == nil {
					res := base.Response{StatusCode: base.StatusNotFound, Header: base.Header{"CSeq": v.Header["CSeq"]}}
					data, _ := res.Marshal()
					send(data)
					return
				}
				described = true
			case base.Setup:
				if !described {
					return
				}
				// UDP would send media directly from the camera to the reader.
				var transport headers.Transport
				if h.stripSEI && (transport.Unmarshal(v.Header["Transport"]) != nil || transport.Protocol != headers.TransportProtocolTCP) {
					res := base.Response{StatusCode: base.StatusUnsupportedTransport, Header: base.Header{"CSeq": v.Header["CSeq"]}}
					data, _ := res.Marshal()
					if send(data) != nil {
						return
					}
					continue
				}
			case base.Announce, base.Record:
				return
			}
			if requests.WriteRequest(v) != nil {
				return
			}
		case *base.InterleavedFrame:
			if requests.WriteInterleavedFrame(v, make([]byte, v.MarshalSize())) != nil {
				return
			}
		case *base.Response:
			if requests.WriteResponse(v) != nil {
				return
			}
		}
	}
}

// A TCP interleaved frame has a 16-bit length and a four-byte prefix.
// FFmpeg emits RTP packets of at most 1200 bytes.
type sessionBuffers struct {
	incoming [4 + 65535]byte
	outgoing [4 + 1200]byte
}

type bufferPool chan *sessionBuffers

func newBufferPool(streams int) bufferPool {
	pool := make(bufferPool, streams)
	for range streams {
		pool <- new(sessionBuffers)
	}
	return pool
}

func (pool bufferPool) acquire() *sessionBuffers {
	select {
	case b := <-pool:
		return b
	default:
		return new(sessionBuffers) // another viewer
	}
}

func (pool bufferPool) release(b *sessionBuffers) {
	select {
	case pool <- b:
	default: // retain at most one pair per configured stream
	}
}

// Read into reusable storage. The caller consumes each frame synchronously.
func (b *sessionBuffers) readFrame(r io.Reader) ([]byte, error) {
	hdr := b.incoming[:4]
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, err
	}
	frame := b.incoming[:4+int(binary.BigEndian.Uint16(hdr[2:]))]
	_, err := io.ReadFull(r, frame[4:])
	return frame, err
}

// Keep the client's original RTSP connection to the camera. Only video from
// this session goes through FFmpeg. The camera authenticates every request.
func (h *readerServer) relaySession(ctx context.Context, client, camera net.Conn, closeBoth func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var buffers *sessionBuffers
	defer func() {
		if buffers != nil {
			h.buffers.release(buffers)
		}
	}()
	defer func() { cancel(); closeBoth(); wg.Wait() }()
	var mu sync.Mutex
	send := func(b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		_, err := client.Write(b)
		return err
	}
	wg.Go(func() {
		defer closeBoth()
		h.forwardRequests(client, camera, send)
	})
	reader := bufio.NewReader(camera)
	input := conn.NewConn(reader, nil)
	var video *format.H264
	var feed net.Conn

	var channel int
	for {
		prefix, err := reader.Peek(1)
		if err != nil {
			return
		}
		if prefix[0] != base.InterleavedFrameMagicByte {
			msg, err := input.Read()
			if err != nil {
				return
			}
			if v, ok := msg.(*base.Response); ok && v.StatusCode == base.StatusOK {
				if ct := v.Header["Content-Type"]; len(ct) > 0 && strings.HasPrefix(strings.ToLower(ct[0]), "application/sdp") {
					video = sessionVideo(v)
					if video == nil {
						log.Printf("RTSP %s: cannot identify a unique supported H.264 payload in camera SDP (strip_sei=%t)", client.LocalAddr(), h.stripSEI)
						if h.stripSEI {
							res := base.Response{StatusCode: base.StatusBadGateway, Header: base.Header{"CSeq": v.Header["CSeq"]}}
							data, _ := res.Marshal()
							send(data)
							return
						}
					}
				}
			}
			wire, err := msg.(interface{ Marshal() ([]byte, error) }).Marshal()
			if err != nil || send(wire) != nil {
				return
			}
			continue
		}
		if buffers == nil {
			buffers = h.buffers.acquire()
		}
		wire, err := buffers.readFrame(reader)
		if err != nil {
			return
		}
		payload := wire[4:]
		if h.stripSEI && video == nil {
			log.Printf("RTSP %s: refusing unfiltered media without video SDP", client.LocalAddr())
			return
		}
		// The SDP guarantees a unique video payload type. Read the actual
		// channel from the frame, independent of vendor Transport parameters.
		if video != nil && isVideoRTP(payload, video.PayloadTyp) {
			if feed == nil {
				var first rtp.Packet
				if first.Unmarshal(payload) != nil {
					return
				}
				channel = int(wire[1])
				log.Printf("RTSP %s: starting FFmpeg for H.264 channel %d (strip_sei=%t)", client.LocalAddr(), channel, h.stripSEI)
				job := &remux{token: "/" + rand.Text(), ready: make(chan struct{})}
				job.forward = relayOutput(buffers, &first, channel, send, closeBoth)
				feed, err = startFeed(ctx, &wg, h, job, video, closeBoth)
				if err != nil {
					return
				}
				defer feed.Close()
			}
			if int(wire[1]) != channel {
				log.Printf("RTSP %s: video changed channels during playback", client.LocalAddr())
				return
			}
			wire[1] = 0
			feed.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := feed.Write(wire); err != nil {
				return
			}
			continue
		}
		if send(wire) != nil {
			return
		}
	}
}

// RTCP shares the interleaved connection. Its packet types occupy 192–223.
func isVideoRTP(payload []byte, pt byte) bool {
	return len(payload) >= 12 && payload[0]>>6 == 2 && (payload[1] < 192 || payload[1] > 223) && payload[1]&127 == pt
}

// Some cameras write payload 96 as 60 (hex) only in fmtp. Repair it
// before parsing so both FFmpeg and the reader get the same SPS and PPS.
func repairCameraFMTP(m *sdp.MediaDescription) bool {
	if len(m.MediaName.Formats) != 1 || m.MediaName.Formats[0] != "96" {
		return false
	}
	var attr *sdp.Attribute
	for i := range m.Attributes {
		if m.Attributes[i].Key == "fmtp" {
			if attr != nil {
				return false
			}
			attr = &m.Attributes[i]
		}
	}
	if attr == nil || !strings.HasPrefix(attr.Value, "60 ") {
		return false
	}
	attr.Value = "96" + attr.Value[2:]
	return true
}

// Only the video payload must be understood. Cameras may also advertise
// proprietary tracks that the reader can handle without our help.
func sessionVideo(res *base.Response) *format.H264 {
	sd, err := sdpunmarshaler.Unmarshal(res.Body)
	if err != nil {
		return nil
	}
	var video *format.H264
	var media *sdp.MediaDescription
	var counts [256]int
	var repaired bool
	for _, m := range sd.MediaDescriptions {
		for _, pt := range m.MediaName.Formats {
			if id, err := strconv.ParseUint(pt, 10, 8); err == nil {
				counts[id]++
			}
			if m.MediaName.Media != "video" {
				continue
			}
			repaired = repairCameraFMTP(m)
			f, err := format.Unmarshal(m, pt)
			h, ok := f.(*format.H264)
			if err != nil || !ok || video != nil || h.PacketizationMode > 1 {
				return nil
			}
			video, media = h, m
		}
	}
	if video == nil || counts[video.PayloadTyp] != 1 {
		return nil
	}
	if repairProfileLevelID(media, video) {
		repaired = true
	}
	if video.PacketizationMode == 1 && !repaired {
		return video
	}
	if video.PacketizationMode == 0 {
		advertiseFragmentation(media, video.PayloadTyp)
	}
	body, err := sd.Marshal()
	if err != nil {
		return nil
	}
	res.Body = body
	video.PacketizationMode = 1
	return video
}

// RFC 6184 takes profile-level-id from the three bytes after the SPS NAL
// header. Only correct the known off-by-one value, preserving other profiles.
func repairProfileLevelID(media *sdp.MediaDescription, video *format.H264) bool {
	sps := video.SPS
	if len(sps) < 4 || sps[0]&0x1f != 7 {
		return false
	}
	prefix := strconv.Itoa(int(video.PayloadTyp)) + " "
	for i, attr := range media.Attributes {
		if attr.Key != "fmtp" || !strings.HasPrefix(attr.Value, prefix) {
			continue
		}
		params := strings.Split(strings.TrimPrefix(attr.Value, prefix), ";")
		for j, param := range params {
			key, value, ok := strings.Cut(param, "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "profile-level-id") && strings.EqualFold(strings.TrimSpace(value), hex.EncodeToString(sps[:3])) {
				params[j] = key + "=" + hex.EncodeToString(sps[1:4])
				media.Attributes[i].Value = prefix + strings.Join(params, ";")
				return true
			}
		}
	}
	return false
}

func advertiseFragmentation(media *sdp.MediaDescription, pt uint8) {
	// FFmpeg can fragment large NAL units. Advertise mode 1 to the reader
	// even when the source advertises single NAL units or omits the mode.
	prefix := strconv.Itoa(int(pt)) + " "
	found := false
	for i, attr := range media.Attributes {
		if attr.Key != "fmtp" || !strings.HasPrefix(attr.Value, prefix) {
			continue
		}
		params := strings.Split(strings.TrimPrefix(attr.Value, prefix), ";")
		var kept []string
		for _, param := range params {
			key, _, _ := strings.Cut(param, "=")
			if strings.TrimSpace(param) != "" && !strings.EqualFold(strings.TrimSpace(key), "packetization-mode") {
				kept = append(kept, param)
			}
		}
		media.Attributes[i].Value = prefix + strings.Join(append(kept, "packetization-mode=1"), ";")
		found = true
		break
	}
	if !found {
		media.WithValueAttribute("fmtp", prefix+"packetization-mode=1")
	}
}

// The reader already negotiated the camera's payload type, SSRC and RTP
// timeline. FFmpeg owns packetization and generates a fresh sequence space.
func relayOutput(buffers *sessionBuffers, first *rtp.Packet, channel int, send func([]byte) error, closeBoth func()) func(*rtp.Packet) {
	// Each callback writes synchronously. Keep a single interleaved buffer
	// for this connection without retaining the first packet's payload.
	baseTS, baseSeq, pt, ssrc := first.Timestamp, first.SequenceNumber, first.PayloadType, first.SSRC

	var once sync.Once
	var timestamp uint32
	var sequence uint16
	return func(p *rtp.Packet) {
		once.Do(func() {
			timestamp = baseTS - p.Timestamp
			sequence = baseSeq - p.SequenceNumber
		})
		p.Timestamp += timestamp
		p.SequenceNumber += sequence
		p.PayloadType, p.SSRC = pt, ssrc
		size := 4 + p.MarshalSize()
		if size > len(buffers.outgoing) {
			closeBoth()
			return
		}
		wire := buffers.outgoing[:size]
		wire[0], wire[1] = base.InterleavedFrameMagicByte, byte(channel)
		binary.BigEndian.PutUint16(wire[2:], uint16(size-4))
		if _, err := p.MarshalTo(wire[4:]); err != nil || send(wire) != nil {
			closeBoth()
		}
	}
}

// FFmpeg reads a single H.264 track from a private local RTSP endpoint.
// Feed original interleaved frames directly, including oversized camera RTP.
func startFeed(ctx context.Context, wg *sync.WaitGroup, server *readerServer, job *remux, h *format.H264, closeBoth func()) (net.Conn, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	token := "/" + rand.Text()
	source := "rtsp://" + ln.Addr().String() + token
	wg.Go(func() {
		err := server.run(ctx, job, source)
		ln.Close()
		if ctx.Err() == nil {
			if err != nil {
				log.Printf("RTSP session remux failed: %v", err)
			}
			closeBoth()
		}
	})
	c, err := ln.Accept()
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := feedHandshake(c, token, h); err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	wg.Go(func() {
		_, _ = io.Copy(io.Discard, c)
		closeBoth()
	})
	return c, nil
}

func feedHandshake(c net.Conn, token string, h *format.H264) error {
	desc := description.Session{Medias: []*description.Media{{Type: description.MediaTypeVideo, Control: "trackID=0", Formats: []format.Format{h}}}}
	sd, err := desc.Marshal()
	if err != nil {
		return err
	}
	control := conn.NewConn(bufio.NewReader(c), c)
	for {
		req, err := control.ReadRequest()
		if err != nil {
			return err
		}
		if req.URL == nil {
			if req.Method != base.Options {
				return errors.New("missing local FFmpeg path")
			}
		} else if req.URL.Path != token && req.URL.Path != token+"/trackID=0" && req.URL.Path != token+"/" {
			return errors.New("unexpected local FFmpeg path")
		}
		res := &base.Response{StatusCode: base.StatusOK, Header: base.Header{"CSeq": req.Header["CSeq"]}}
		switch req.Method {
		case base.Options:
			res.Header["Public"] = base.HeaderValue{"OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN"}
		case base.Describe:
			res.Header["Content-Type"] = base.HeaderValue{"application/sdp"}
			res.Header["Content-Base"] = base.HeaderValue{strings.TrimSuffix(req.URL.String(), "/") + "/"}
			res.Body = sd
		case base.Setup:
			res.Header["Session"] = base.HeaderValue{"1;timeout=86400"}
			res.Header["Transport"] = base.HeaderValue{"RTP/AVP/TCP;unicast;interleaved=0-1"}
		case base.Play:
			res.Header["Session"] = base.HeaderValue{"1"}
			return control.WriteResponse(res)
		default:
			return errors.New("unexpected local FFmpeg method")
		}
		if err := control.WriteResponse(res); err != nil {
			return err
		}
	}
}
