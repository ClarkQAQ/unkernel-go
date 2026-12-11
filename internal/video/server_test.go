package video

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	hw "github.com/shibukawa/hwmediacodec"
)

// pcmPicture is one valid 64x64 H.264 IDR, with explicitly coded macroblock pixels.
func pcmPicture() ([][3]int, []byte) {
	const side = 64
	var slice bits
	slice.ue(0)
	slice.ue(2)
	slice.ue(0)
	slice.put(0, 4)
	slice.ue(0)
	slice.put(0, 2)
	slice.se(0)
	for mb := 0; mb < 16; mb++ {
		slice.ue(25)
		for slice.count%8 != 0 {
			slice.put(0, 1)
		}
		for i := 0; i < 256; i++ {
			slice.put(32+mb*8, 8)
		}
		for i := 0; i < 64; i++ {
			slice.put(90, 8)
		}
		for i := 0; i < 64; i++ {
			slice.put(155, 8)
		}
	}
	nal := slice.nal(0x65)
	pic := make([]byte, 640)
	binary.LittleEndian.PutUint16(pic[612:], 3)
	binary.LittleEndian.PutUint16(pic[614:], 3)
	pic[618] = 1
	binary.LittleEndian.PutUint32(pic[620:], 1|16|64|2<<12)
	binary.LittleEndian.PutUint32(pic[632:], 1<<10)
	sp := make([]byte, 28)
	binary.LittleEndian.PutUint32(sp, uint32(len(nal)))
	sp[16] = 2
	return [][3]int{{0, len(pic), 1}, {4, len(sp), 1}, {5, len(nal), 1}}, append(append(pic, sp...), nal...)
}
func TestNativeReadback(t *testing.T) {
	caps, err := hw.Probe(context.Background())
	if err != nil {
		t.Skip(err)
	}
	found := false
	for _, c := range caps {
		if c.Direction == hw.Decode && c.Codec == hw.H264 {
			t.Logf("H264 backend %s (%s), hardware=%v", c.Backend, c.Device, c.Hardware)
			found = true
			break
		}
	}
	if !found {
		t.Skip("no H.264 backend on this host")
	}
	server, c := net.Pipe()
	defer c.Close()
	go serveStream(context.Background(), server)
	c.SetDeadline(time.Now().Add(10 * time.Second))
	send := func(m message, b []byte) {
		t.Helper()
		if err := writeFrame(c, m, b); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (message, []byte) {
		t.Helper()
		var m message
		b, e := readFrame(c, &m)
		if e != nil {
			t.Fatal(e)
		}
		if m["err"] != nil {
			t.Fatalf("kwva error: %v", m)
		}
		return m, b
	}
	send(message{"op": "hello", "version": 5, "r": 1}, nil)
	read()
	send(message{"op": "ctx", "id": 2, "profile": "h264.cb", "width": 64, "height": 64, "r": 2}, nil)
	read()
	desc, b := pcmPicture()
	send(message{"op": "dec", "ctx": 2, "surface": 3, "pic": 4, "profile": "h264.cb", "bufs": desc}, b)
	m, _ := read()
	if m["ev"] != "ready" {
		t.Fatalf("event: %v", m)
	}
	send(message{"op": "get", "surface": 3, "pic": 4, "r": 3}, nil)
	m, pixels := read()
	if len(pixels) != 6144 || m["format"] != "NV12" {
		t.Fatalf("readback: %v len=%d", m, len(pixels))
	}
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			want := 32 + 8*(y/16*4+x/16)
			if got := int(pixels[y*64+x]); got != want {
				t.Fatalf("Y[%d,%d]=%d want %d", x, y, got, want)
			}
		}
	}
	for i := 4096; i < len(pixels); i += 2 {
		if pixels[i] != 90 || pixels[i+1] != 155 {
			t.Fatalf("UV[%d]=%d,%d", i, pixels[i], pixels[i+1])
		}
	}
	// The P picture has no residual: every macroblock predicts from the IDR.
	var pred bits
	pred.ue(0)
	pred.ue(0)
	pred.ue(0)
	pred.put(1, 4)
	pred.put(0, 3)
	pred.se(0)
	pred.ue(16)
	nal := pred.nal(0x41)
	b = b[:640+28]
	binary.LittleEndian.PutUint16(b[636:], 1)
	binary.LittleEndian.PutUint32(b[640:], uint32(len(nal)))
	b[640+16] = 0
	desc[2][1] = len(nal)
	send(message{"op": "dec", "ctx": 2, "surface": 5, "pic": 6, "profile": "h264.cb", "refs": []int{4}, "bufs": desc}, append(b, nal...))
	m, _ = read()
	if m["ev"] != "ready" {
		t.Fatalf("P picture: %v", m)
	}
	send(message{"op": "get", "surface": 5, "pic": 6, "r": 4}, nil)
	_, next := read()
	if !bytes.Equal(next, pixels) {
		t.Fatal("H.264 inter-predicted frame changed")
	}

}
