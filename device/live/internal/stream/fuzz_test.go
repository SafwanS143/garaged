package stream

import (
	"bytes"
	"testing"
	"time"
)

// FuzzFrameReader: anything on the pipe ends in an error, never a panic, and
// each frame is within its limits.
func FuzzFrameReader(f *testing.F) {
	frame := append(AppendHeader(nil, 5, time.Second, true), 0, 0, 1, 0x65, 9)
	f.Add(frame)
	f.Add(append(frame, frame[:7]...))
	f.Add(AppendHeader(nil, MaxFrame+1, 0, false))
	f.Add(bytes.Repeat([]byte{0xff}, 64))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		fr := NewFrameReader(bytes.NewReader(data))
		for total := 0; ; {
			fm, d, err := fr.Next()
			if err != nil {
				return
			}
			total += HeaderSize + len(fm.Data)
			if len(fm.Data) == 0 || d < time.Millisecond || d > time.Second || total > len(data) {
				t.Fatalf("frame of %d bytes lasting %v, %d read of %d", len(fm.Data), d, total, len(data))
			}
			HasIDR(fm.Data)
		}
	})
}
