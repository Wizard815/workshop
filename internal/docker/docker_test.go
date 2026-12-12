package docker

import (
	"bytes"
	"testing"
)

func TestDocker_Demux(t *testing.T) {
	frame := func(stream byte, s string) []byte {
		n := len(s)
		return append([]byte{stream, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, s...)
	}
	in := append(append(frame(1, "out\n"), frame(2, "err\n")...), frame(1, "more")...)
	var out bytes.Buffer
	if err := Demux(bytes.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "out\nerr\nmore" {
		t.Fatalf("%q", out.String())
	}
	out.Reset()
	_ = Demux(bytes.NewReader([]byte("plain tty text")), &out)
	if out.String() != "plain tty text" {
		t.Fatalf("raw %q", out.String())
	}
}
