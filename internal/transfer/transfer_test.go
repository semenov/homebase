package transfer

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func noFail(b []byte) error { return errors.New(string(b)) }

func tempFile(t *testing.T, b []byte) *os.File {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	f.Write(b)
	t.Cleanup(func() { f.Close() })
	return f
}

// data is part compressible, part random, and not a multiple of the chunk size.
func data() []byte {
	random := make([]byte, 3<<20)
	rand.New(rand.NewSource(1)).Read(random)
	return append([]byte(strings.Repeat("the same line again\n", 200000)), append(random, 'x')...)
}

func TestRoundTripAndResume(t *testing.T) {
	want := data()
	src := tempFile(t, want)
	dst := tempFile(t, nil)

	var full bytes.Buffer
	w := NewWriter(&full)
	if err := w.Send(Header{ID: "a", Size: int64(len(want))}, src, nil); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if full.Len() > len(want)*2/3 {
		t.Errorf("not compressed: %d of %d", full.Len(), len(want))
	}

	// the connection breaks in the middle
	r := NewReader(io.LimitReader(&full, int64(full.Len()/2)))
	h, err := r.Next(noFail)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Receive(h, dst, nil, noFail); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("broken stream: %v", err)
	}
	fi, _ := dst.Stat()
	if fi.Size() == 0 || fi.Size() >= int64(len(want)) {
		t.Fatalf("partial size %d", fi.Size())
	}

	// and continues from what arrived
	var rest bytes.Buffer
	var sent, got int64
	w = NewWriter(&rest)
	if err := w.Send(Header{ID: "a", Offset: fi.Size(), Size: int64(len(want))}, src, func(n int64) { sent += n }); err != nil {
		t.Fatal(err)
	}
	w.Close()
	r = NewReader(&rest)
	if h, err = r.Next(noFail); err != nil {
		t.Fatal(err)
	}
	if err := r.Receive(h, dst, func(n int64) { got += n }, noFail); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Next(noFail); err != io.EOF {
		t.Fatalf("end of stream: %v", err)
	}
	if sent != int64(len(want))-fi.Size() || got != sent {
		t.Errorf("progress: sent %d, got %d", sent, got)
	}
	b, _ := os.ReadFile(dst.Name())
	if !bytes.Equal(b, want) {
		t.Error("content differs")
	}
}

func TestDamagedPartIsDetected(t *testing.T) {
	want := data()
	part := bytes.Clone(want[:1<<20])
	part[5] ^= 1
	dst := tempFile(t, part)
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.Send(Header{ID: "a", Offset: 1 << 20, Size: int64(len(want))}, bytes.NewReader(want), nil)
	r := NewReader(&buf)
	h, _ := r.Next(noFail)
	if err := r.Receive(h, dst, nil, noFail); !errors.Is(err, ErrChecksum) {
		t.Fatalf("got %v", err)
	}
}

func TestShrunkAndEmpty(t *testing.T) {
	w := NewWriter(io.Discard)
	if err := w.Send(Header{Size: 100}, strings.NewReader("short"), nil); !errors.Is(err, ErrChanged) {
		t.Errorf("shrunk file: %v", err)
	}
	var buf bytes.Buffer
	w = NewWriter(&buf)
	w.Send(Header{ID: "e"}, strings.NewReader(""), nil)
	w.Fail("disk on fire")
	r := NewReader(&buf)
	h, _ := r.Next(noFail)
	if err := r.Receive(h, tempFile(t, nil), nil, noFail); err != nil {
		t.Errorf("empty file: %v", err)
	}
	if _, err := r.Next(noFail); err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Errorf("sender's error: %v", err)
	}
}
