package rtspproxy

import (
	"encoding/binary"
	"io"
)

const maxRTP = 1200

// A camera normally sends one SSRC per channel. Offset the original
// sequence numbers by only the extra packets, retaining gaps and wraparound.
type packetizer struct {
	ssrc  uint32
	extra uint16
	buf   [4 + maxRTP]byte
}

func (p *packetizer) forward(dst io.Writer, frame []byte, h264 bool) error {
	rtp := frame[4:]
	ssrc := binary.BigEndian.Uint32(rtp[8:])
	if p.ssrc != ssrc {
		p.ssrc = ssrc
		p.extra = 0
	}
	original := binary.BigEndian.Uint16(rtp[2:])
	seq := original + p.extra
	binary.BigEndian.PutUint16(rtp[2:], seq)
	if !h264 || len(rtp) <= maxRTP {
		_, err := dst.Write(frame)
		return err
	}

	// Keep CSRCs and header extensions. Padding belongs to the input only.
	h := 12 + 4*int(rtp[0]&15)
	if rtp[0]&16 != 0 {
		h += 4 + 4*int(binary.BigEndian.Uint16(rtp[h+2:]))
	}
	end := len(rtp)
	if rtp[0]&32 != 0 {
		end -= int(rtp[end-1])
	}
	if h > maxRTP-3 || h >= end || !splittable(rtp[h:end]) {
		_, err := dst.Write(frame)
		return err
	}
	payload := rtp[h:end]
	copy(p.buf[:], frame[:4+h])
	p.buf[4] &^= 32
	out := p.buf[4+h:]
	emit := func(n int, last bool) error {
		binary.BigEndian.PutUint16(p.buf[2:], uint16(h+n))
		p.buf[5] = rtp[1]
		if !last {
			p.buf[5] &= 127
		}
		binary.BigEndian.PutUint16(p.buf[6:], seq)
		seq++
		_, err := dst.Write(p.buf[:4+h+n])
		return err
	}
	aggregate := payload[0]&31 == 24
	if aggregate {
		payload = payload[1:]
	}
	for len(payload) > 0 {
		nal := payload
		if aggregate {
			size := int(binary.BigEndian.Uint16(payload))
			nal = payload[2 : 2+size]
			payload = payload[2+size:]
		} else {
			payload = nil
		}
		if len(nal) <= len(out) {
			if err := emit(copy(out, nal), len(payload) == 0); err != nil {
				return err
			}
			continue
		}
		// Split a complete NAL or subdivide an existing FU-A, inheriting its
		// start and end flags only on the corresponding outer fragments.
		indicator, kind, data := nal[0]&0xe0|28, nal[0]&31|0xc0, nal[1:]
		if nal[0]&31 == 28 {
			indicator, kind, data = nal[0], nal[1], nal[2:]
		}
		for len(data) > 0 {
			n := copy(out[2:], data)
			data = data[n:]
			out[0], out[1] = indicator, kind
			if len(data) > 0 {
				out[1] &^= 0x40
			}
			if err := emit(n+2, len(data) == 0 && len(payload) == 0); err != nil {
				return err
			}
			kind &^= 0x80
		}
	}
	p.extra = seq - (original + 1)
	return nil
}

// Validate an entire aggregate before sending any of its NAL units.
func splittable(b []byte) bool {
	switch b[0] & 31 {
	case 24:
		b = b[1:]
		if len(b) == 0 {
			return false
		}
		for len(b) > 0 {
			if len(b) < 3 {
				return false
			}
			size := int(binary.BigEndian.Uint16(b))
			if size == 0 || size > len(b)-2 || b[2]&31 == 0 || b[2]&31 > 23 {
				return false
			}
			b = b[2+size:]
		}
		return true
	case 28:
		return len(b) > 2
	default:
		return b[0]&31 >= 1 && b[0]&31 <= 23
	}
}
