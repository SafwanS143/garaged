// Package stream carries garaged's H.264 frames to WebRTC viewers.
//
// garaged owns the camera and the encoder (picamera2 with libx264; the Pi 5
// has no hardware encoder). It writes one encoded frame (an H.264 access
// unit, Annex B) at a time to this helper's stdin, each with a 13-byte
// header:
//
//	uint32 big-endian  length of the frame in bytes
//	uint64 big-endian  capture timestamp in microseconds
//	uint8              flags: bit 0 = keyframe (IDR, with SPS/PPS before it)
//
// The helper writes JSON lines to stdout for garaged:
//
//	{"event":"ready"}             connected to the signalling channel
//	{"event":"keyframe"}          a viewer needs a keyframe now
//	{"event":"peers","count":2}   viewers currently connected
package stream

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// HeaderSize is the size of a frame header on stdin.
const HeaderSize = 13

// MaxFrame is the largest frame accepted. A 960x720 keyframe at the default
// bitrate is ~30-80 KB; anything near this is a broken stream.
const MaxFrame = 4 << 20

// Frame is one encoded frame.
type Frame struct {
	Data      []byte
	Timestamp time.Duration // capture time (only differences matter)
	Key       bool
}

// FrameReader reads frames from garaged.
type FrameReader struct {
	r    io.Reader
	hdr  [HeaderSize]byte
	last time.Duration
	seen bool
}

// NewFrameReader reads frames from r.
func NewFrameReader(r io.Reader) *FrameReader { return &FrameReader{r: r} }

// Next returns the next frame and how long it lasts (the time since the
// previous frame, clamped to 1 ms..1 s; 1/15 s for the first). io.EOF means
// garaged closed the pipe: time to stop.
func (fr *FrameReader) Next() (Frame, time.Duration, error) {
	if _, err := io.ReadFull(fr.r, fr.hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return Frame{}, 0, io.EOF
		}
		return Frame{}, 0, err
	}
	n := binary.BigEndian.Uint32(fr.hdr[0:4])
	if n == 0 || n > MaxFrame {
		return Frame{}, 0, fmt.Errorf("bad frame length %d", n)
	}
	f := Frame{
		Timestamp: time.Duration(binary.BigEndian.Uint64(fr.hdr[4:12])) * time.Microsecond,
		Key:       fr.hdr[12]&1 == 1,
		Data:      make([]byte, n),
	}
	if _, err := io.ReadFull(fr.r, f.Data); err != nil {
		return Frame{}, 0, io.EOF
	}
	d := time.Second / 15
	if fr.seen {
		d = min(max(f.Timestamp-fr.last, time.Millisecond), time.Second)
	}
	fr.last, fr.seen = f.Timestamp, true
	return f, d, nil
}

// AppendHeader appends a frame header (for tests and tools that feed the
// helper).
func AppendHeader(b []byte, size int, ts time.Duration, key bool) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(size))
	b = binary.BigEndian.AppendUint64(b, uint64(ts/time.Microsecond))
	var flags byte
	if key {
		flags = 1
	}
	return append(b, flags)
}

// HasIDR reports whether an Annex B access unit contains an IDR slice
// (NAL type 5). Used by tools that feed raw .h264 files.
func HasIDR(au []byte) bool {
	for i := 0; i+3 < len(au); i++ {
		if au[i] == 0 && au[i+1] == 0 && au[i+2] == 1 {
			if au[i+3]&0x1f == 5 {
				return true
			}
			i += 2
		}
	}
	return false
}
