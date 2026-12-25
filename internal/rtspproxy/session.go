package rtspproxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/conn"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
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

// Keep the client's original RTSP connection to the camera. Only video from
// this session goes through FFmpeg. The camera authenticates every request.
func (h *readerServer) relaySession(ctx context.Context, client, camera net.Conn, closeBoth func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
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
	input := conn.NewConn(bufio.NewReader(camera), nil)
	var video *format.H264
	var channels [256]bool
	var feed net.Conn
	var channel int
	for {
		msg, err := input.Read()
		if err != nil {
			return
		}
		switch v := msg.(type) {
		case *base.Response:
			if v.StatusCode == base.StatusOK {
				if ct := v.Header["Content-Type"]; len(ct) > 0 && strings.HasPrefix(strings.ToLower(ct[0]), "application/sdp") {
					video = nil
					var sd sdp.SessionDescription
					var desc description.Session
					if sd.Unmarshal(v.Body) == nil && desc.Unmarshal2(&sd) == nil {
						desc.FindFormat(&video)
					}
				}
				var tr headers.Transport
				if tr.Unmarshal(v.Header["Transport"]) == nil && tr.InterleavedIDs != nil {
					id := tr.InterleavedIDs[0]
					if id >= 0 && id < len(channels) {
						channels[id] = true
					}
				}
			}
		case *base.InterleavedFrame:
			if video != nil && channels[v.Channel] && len(v.Payload) >= 12 && v.Payload[1]&127 == video.PayloadTyp {
				if feed == nil {
					var first rtp.Packet
					if first.Unmarshal(v.Payload) != nil {
						return
					}
					channel = v.Channel
					job := &remux{token: "/" + rand.Text(), ready: make(chan struct{})}
					job.forward = relayOutput(&first, channel, send, closeBoth)
					feed, err = startFeed(ctx, &wg, job, video, closeBoth)
					if err != nil {
						return
					}
					defer feed.Close()
				}
				if v.Channel == channel {
					v.Channel = 0
					data, _ := v.Marshal()
					feed.SetWriteDeadline(time.Now().Add(10 * time.Second))
					if _, err := feed.Write(data); err != nil {
						return
					}
					continue
				}
			}
		}
		wire, err := msg.(interface{ Marshal() ([]byte, error) }).Marshal()
		if err != nil || send(wire) != nil {
			return
		}
	}
}

// The reader already negotiated the camera's payload type, SSRC and RTP
// timeline. FFmpeg owns packetization and generates a fresh sequence space.
func relayOutput(first *rtp.Packet, channel int, send func([]byte) error, closeBoth func()) func(*rtp.Packet) {
	var once sync.Once
	var timestamp uint32
	var sequence uint16
	return func(p *rtp.Packet) {
		once.Do(func() {
			timestamp = first.Timestamp - p.Timestamp
			sequence = first.SequenceNumber - p.SequenceNumber
		})
		p.Timestamp += timestamp
		p.SequenceNumber += sequence
		p.PayloadType, p.SSRC = first.PayloadType, first.SSRC
		b, err := p.Marshal()
		if err != nil {
			closeBoth()
			return
		}
		frame := base.InterleavedFrame{Channel: channel, Payload: b}
		wire, _ := frame.Marshal()
		if send(wire) != nil {
			closeBoth()
		}
	}
}

// FFmpeg reads a single H.264 track from a private local RTSP endpoint.
// Feed original interleaved frames directly, including oversized camera RTP.
func startFeed(ctx context.Context, wg *sync.WaitGroup, job *remux, h *format.H264, closeBoth func()) (net.Conn, error) {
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
		err := job.run(ctx, source)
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
		if req.URL.Path != token && req.URL.Path != token+"/trackID=0" && req.URL.Path != token+"/" {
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
