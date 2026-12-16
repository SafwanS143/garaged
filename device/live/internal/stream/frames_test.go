package stream

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

func TestFrameReader(t *testing.T) {
	idr := []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 0, 1, 0x68, 3, 0, 0, 0, 1, 0x65, 9, 9}
	p := []byte{0, 0, 0, 1, 0x41, 7, 7}
	var buf bytes.Buffer
	buf.Write(AppendHeader(nil, len(idr), 1_000_000*time.Microsecond, true))
	buf.Write(idr)
	buf.Write(AppendHeader(nil, len(p), 1_066_667*time.Microsecond, false))
	buf.Write(p)
	buf.Write(AppendHeader(nil, len(p), 5_000_000*time.Microsecond, false)) // a 4 s gap
	buf.Write(p)
	buf.Write([]byte{0, 0}) // truncated header: garaged went away mid-write

	fr := NewFrameReader(&buf)
	f, d, err := fr.Next()
	if err != nil || !f.Key || !bytes.Equal(f.Data, idr) || d != time.Second/15 {
		t.Fatalf("first: %+v %v %v", f, d, err)
	}
	f, d, err = fr.Next()
	if err != nil || f.Key || d != 66667*time.Microsecond {
		t.Fatalf("second: %+v %v %v", f, d, err)
	}
	if _, d, _ = fr.Next(); d != time.Second {
		t.Fatalf("gap not clamped: %v", d)
	}
	if _, _, err = fr.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestFrameReaderRejectsHugeFrames(t *testing.T) {
	fr := NewFrameReader(bytes.NewReader(AppendHeader(nil, MaxFrame+1, 0, false)))
	if _, _, err := fr.Next(); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("want a length error, got %v", err)
	}
}

func TestHasIDR(t *testing.T) {
	if !HasIDR([]byte{0, 0, 0, 1, 0x67, 0, 0, 1, 0x65, 1}) {
		t.Error("IDR not found")
	}
	if HasIDR([]byte{0, 0, 0, 1, 0x41, 1, 2, 3}) {
		t.Error("P frame taken for IDR")
	}
}
