package rtspproxy

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Only the camera-to-client direction needs framing. The camera announces
// payload types in DESCRIBE and assigns TCP channels in SETUP responses.
type relay struct {
	dst      io.Writer
	h264     [128]bool
	channels [256]*packetizer
}

func relayRTSP(dst io.Writer, src io.Reader) error {
	r := relay{dst: dst}
	in := bufio.NewReaderSize(src, 16<<10)
	frame := make([]byte, 4+65535)
	for {
		first, err := in.Peek(1)
		if err != nil {
			return err
		}
		if first[0] != '$' {
			if err := r.control(in); err != nil {
				return err
			}
			continue
		}
		if _, err := io.ReadFull(in, frame[:4]); err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint16(frame[2:4]))
		if _, err := io.ReadFull(in, frame[4:4+n]); err != nil {
			return err
		}
		p := r.channels[frame[1]]
		if p != nil && n >= 12 && frame[4]>>6 == 2 {
			err = p.forward(dst, frame[:4+n], r.h264[frame[5]&127])
		} else {
			_, err = dst.Write(frame[:4+n])
		}
		if err != nil {
			return err
		}
	}
}

// Forward headers verbatim and respect Content-Length even for binary bodies
// containing '$'. Only buffer bounded SDP bodies for inspection.
func (r *relay) control(in *bufio.Reader) error {
	var length int64
	var sdp, success bool
	for i := 0; ; i++ {
		line, err := in.ReadSlice('\n')
		if err != nil {
			return err
		}
		if _, err = r.dst.Write(line); err != nil {
			return err
		}
		text := strings.TrimSpace(string(line))
		if text == "" {
			break
		}
		if i == 0 {
			fields := strings.Fields(text)
			success = len(fields) >= 2 && strings.HasPrefix(fields[0], "RTSP/") && fields[1] == "200"
			continue
		}
		name, value, _ := strings.Cut(text, ":")
		value = strings.TrimSpace(value)
		switch strings.ToLower(name) {
		case "content-length":
			length, err = strconv.ParseInt(value, 10, 64)
			if err != nil || length < 0 {
				return fmt.Errorf("invalid RTSP content length")
			}
		case "content-type":
			mime, _, _ := strings.Cut(value, ";")
			sdp = strings.EqualFold(strings.TrimSpace(mime), "application/sdp")
		case "transport":
			if success {
				r.setup(value)
			}
		}
	}
	if success && sdp && length <= 1<<20 {
		body := make([]byte, length)
		if _, err := io.ReadFull(in, body); err != nil {
			return err
		}
		r.h264 = h264Types(string(body))
		_, err := r.dst.Write(body)
		return err
	}
	_, err := io.CopyN(r.dst, in, length)
	return err
}

func (r *relay) setup(transport string) {
	parts := strings.Split(strings.ToLower(transport), ";")
	if strings.TrimSpace(parts[0]) != "rtp/avp/tcp" {
		return
	}
	for _, param := range parts[1:] {
		key, value, _ := strings.Cut(strings.TrimSpace(param), "=")
		if strings.TrimSpace(key) != "interleaved" {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimSpace(value), "-")
		channel, err := strconv.ParseUint(first, 10, 8)
		if err == nil {
			r.channels[channel] = &packetizer{}
		}
	}
}

// RFC 6184 permits FU-A in non-interleaved mode. A payload type reused
// across tracks is ambiguous without parsing the client's SETUP requests.
func h264Types(sdp string) [128]bool {
	var video, seen, duplicate, codec, mode [128]bool
	for line := range strings.SplitSeq(sdp, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.HasPrefix(fields[0], "m=") && len(fields) >= 4 {
			for _, id := range fields[3:] {
				pt, err := strconv.ParseUint(id, 10, 7)
				if err != nil {
					continue
				}
				duplicate[pt] = seen[pt]
				seen[pt] = true
				video[pt] = fields[0] == "m=video" && fields[2] == "RTP/AVP"
			}
			continue
		}
		attr, id, _ := strings.Cut(fields[0], ":")
		pt, err := strconv.ParseUint(id, 10, 7)
		if err != nil {
			continue
		}
		switch attr {
		case "a=rtpmap":
			codec[pt] = strings.EqualFold(fields[1], "H264/90000")
		case "a=fmtp":
			for param := range strings.SplitSeq(strings.Join(fields[1:], ""), ";") {
				if param == "packetization-mode=1" {
					mode[pt] = true
				}
			}
		}
	}
	for pt := range video {
		video[pt] = video[pt] && !duplicate[pt] && codec[pt] && mode[pt]
	}
	return video
}
