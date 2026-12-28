package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
)

const (
	oggHeaderSize   = 27
	oggFlagContinue = 0x01
	oggFlagBOS      = 0x02
	maxOpusPacket   = 64 << 10
)

var (
	oggCapture = []byte("OggS")
	opusHead   = []byte("OpusHead")
	opusTags   = []byte("OpusTags")
)

type oggOpusDemuxer struct {
	r            io.Reader
	packetBuf    []byte
	skipOrphan   bool
	expectHeader int
	hasStream    bool
	serial       uint32
	lastSeq      uint32
}

func newOggOpusDemuxer(r io.Reader) *oggOpusDemuxer {
	return &oggOpusDemuxer{r: r}
}

func (d *oggOpusDemuxer) readPackets(emit func(pkt []byte) error) error {
	var hdr [oggHeaderSize]byte
	var segTable [255]byte

	for {
		if err := d.readHeader(&hdr); err != nil {
			return err
		}
		flags := hdr[5]
		serial := binary.LittleEndian.Uint32(hdr[14:18])
		seq := binary.LittleEndian.Uint32(hdr[18:22])
		numSegs := int(hdr[26])
		segs := segTable[:numSegs]
		if _, err := io.ReadFull(d.r, segs); err != nil {
			return err
		}

		bodyLen := 0
		for _, s := range segs {
			bodyLen += int(s)
		}
		body := make([]byte, bodyLen)
		if _, err := io.ReadFull(d.r, body); err != nil {
			return err
		}

		if flags&oggFlagBOS != 0 {
			d.packetBuf = d.packetBuf[:0]
			d.skipOrphan = false
			d.expectHeader = 2
			d.hasStream = true
			d.serial = serial
			d.lastSeq = seq
		}
		if flags&oggFlagContinue == 0 {
			d.packetBuf = d.packetBuf[:0]
			d.skipOrphan = false
		} else if len(d.packetBuf) == 0 || !d.hasStream || serial != d.serial || seq != d.lastSeq+1 {
			d.packetBuf = d.packetBuf[:0]
			d.skipOrphan = true
		}
		d.hasStream = true
		d.serial = serial
		d.lastSeq = seq

		off := 0
		for _, segLen := range segs {
			n := int(segLen)
			seg := body[off : off+n]
			off += n

			if d.skipOrphan {
				if segLen < 255 {
					d.skipOrphan = false
				}
				continue
			}

			if len(d.packetBuf)+n > maxOpusPacket {
				return errors.New("ogg packet exceeds maximum size")
			}
			d.packetBuf = append(d.packetBuf, seg...)

			if segLen < 255 {
				pkt := d.packetBuf
				d.packetBuf = nil
				if err := d.handlePacket(pkt, emit); err != nil {
					return err
				}
			}
		}
	}
}

func (d *oggOpusDemuxer) handlePacket(pkt []byte, emit func(pkt []byte) error) error {
	if len(pkt) == 0 {
		return nil
	}
	if d.expectHeader > 0 {
		if bytes.HasPrefix(pkt, opusHead) || bytes.HasPrefix(pkt, opusTags) {
			d.expectHeader--
			return nil
		}
		d.expectHeader = 0
	}
	return emit(pkt)
}

func (d *oggOpusDemuxer) readHeader(hdr *[oggHeaderSize]byte) error {
	if _, err := io.ReadFull(d.r, hdr[:]); err != nil {
		return err
	}
	if !bytes.Equal(hdr[:4], oggCapture) {
		return errors.New("lost ogg capture pattern")
	}
	if hdr[4] != 0 {
		return errors.New("unsupported ogg version")
	}
	return nil
}
