// Package transfer is the stream homebase and shipd copy volume files with,
// over ssh. It is a sequence of frames: a file header, the file's chunks
// (compressed when that helps), and an end frame with the SHA-256 of the whole
// file. A file can start at an offset, so a broken transfer continues where it
// stopped; both sides hash the part that is already there, so the checksum
// always covers the complete file.
package transfer

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync/atomic"
	"time"
)

const (
	chunkSize = 1 << 20
	maxFrame  = 4 << 20

	kindFile    = 'F' // JSON Header
	kindRaw     = 'R' // a chunk
	kindDeflate = 'D' // a compressed chunk
	kindEnd     = 'E' // SHA-256 of the file
	kindPing    = 'P' // keeps the stream alive while the sender reads
	kindDone    = 'Z' // the end of the stream
	kindError   = 'X' // the sender gave up; JSON
)

const pingEvery = 5 * time.Second

// Header announces a file. Bytes before Offset are already on the other side.
type Header struct {
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
}

// ErrChecksum means the received file differs from the sent one.
var ErrChecksum = errors.New("checksum mismatch")

// ErrChanged means the file changed while it was being sent.
var ErrChanged = errors.New("the file changed while it was being copied")

type Writer struct {
	w    *bufio.Writer
	last time.Time
}

func NewWriter(w io.Writer) *Writer {
	return &Writer{w: bufio.NewWriterSize(w, 64<<10), last: time.Now()}
}

func (w *Writer) frame(kind byte, b []byte) error {
	var h [5]byte
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:], uint32(len(b)))
	if _, err := w.w.Write(h[:]); err != nil {
		return err
	}
	if _, err := w.w.Write(b); err != nil {
		return err
	}
	w.last = time.Now()
	return nil
}

func (w *Writer) ping() error {
	if time.Since(w.last) < pingEvery {
		return nil
	}
	if err := w.frame(kindPing, nil); err != nil {
		return err
	}
	return w.w.Flush()
}

// Close ends the stream. It does not close the underlying writer.
func (w *Writer) Close() error {
	if err := w.frame(kindDone, nil); err != nil {
		return err
	}
	return w.w.Flush()
}

// Fail tells the receiver why the stream ends early.
func (w *Writer) Fail(v any) error {
	b, _ := json.Marshal(v)
	if err := w.frame(kindError, b); err != nil {
		return err
	}
	return w.w.Flush()
}

type chunk struct {
	kind byte
	data []byte
	raw  int
	err  error
	sum  []byte // set on the last one
}

// Send sends a file from h.Offset. progress gets the number of file bytes each
// step covered.
func (w *Writer) Send(h Header, f io.ReaderAt, progress func(int64)) error {
	b, _ := json.Marshal(h)
	if err := w.frame(kindFile, b); err != nil {
		return err
	}
	if err := w.w.Flush(); err != nil {
		return err
	}
	sum := sha256.New()
	if err := hashPrefix(sum, f, h.Offset, w.ping); err != nil {
		return err
	}
	// read, hash and compress ahead of the network
	chunks, stop := make(chan chunk, 4), make(chan struct{})
	defer close(stop)
	go func() {
		defer close(chunks)
		put := func(c chunk) bool {
			select {
			case chunks <- c:
				return true
			case <-stop:
				return false
			}
		}
		var comp bytes.Buffer
		fl, _ := flate.NewWriter(&comp, flate.BestSpeed)
		skip := 0 // chunks to leave uncompressed, after one that didn't shrink
		for off := h.Offset; off < h.Size; {
			buf := make([]byte, min(chunkSize, h.Size-off))
			if n, err := f.ReadAt(buf, off); n < len(buf) {
				if errors.Is(err, io.EOF) {
					err = ErrChanged
				}
				put(chunk{err: err})
				return
			}
			sum.Write(buf)
			off += int64(len(buf))
			c := chunk{kind: kindRaw, data: buf, raw: len(buf)}
			if skip > 0 {
				skip--
			} else {
				comp.Reset()
				fl.Reset(&comp)
				fl.Write(buf)
				fl.Close()
				if comp.Len() < len(buf)*9/10 {
					c.kind, c.data = kindDeflate, bytes.Clone(comp.Bytes())
				} else {
					skip = 15
				}
			}
			if !put(c) {
				return
			}
		}
		put(chunk{kind: kindEnd, sum: sum.Sum(nil)})
	}()
	for c := range chunks {
		if c.err != nil {
			return c.err
		}
		if c.kind == kindEnd {
			if err := w.frame(kindEnd, c.sum); err != nil {
				return err
			}
			return w.w.Flush()
		}
		if err := w.frame(c.kind, c.data); err != nil {
			return err
		}
		if progress != nil {
			progress(int64(c.raw))
		}
	}
	return io.ErrUnexpectedEOF
}

func hashPrefix(sum hash.Hash, f io.ReaderAt, n int64, each func() error) error {
	buf := make([]byte, chunkSize)
	r := io.NewSectionReader(f, 0, n)
	var done int64
	for done < n {
		m, err := r.Read(buf)
		sum.Write(buf[:m])
		done += int64(m)
		if done < n && err != nil {
			return ErrChanged
		}
		if each != nil {
			if err := each(); err != nil {
				return err
			}
		}
	}
	return nil
}

type Reader struct {
	r *bufio.Reader
	// waiting is when the reader started to wait for the sender, 0 if it isn't
	waiting atomic.Int64
}

func NewReader(r io.Reader) *Reader { return &Reader{r: bufio.NewReaderSize(r, 256<<10)} }

// Idle is how long the reader has been waiting for the sender.
func (r *Reader) Idle() time.Duration {
	if t := r.waiting.Load(); t != 0 {
		return time.Since(time.Unix(0, t))
	}
	return 0
}

func (r *Reader) frame() (byte, []byte, error) {
	r.waiting.Store(time.Now().UnixNano())
	defer r.waiting.Store(0)
	var h [5]byte
	if _, err := io.ReadFull(r.r, h[:]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF // a complete stream ends with kindDone
		}
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("invalid stream: frame of %d bytes", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r.r, b); err != nil {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return h[0], b, nil
}

// Next returns the next file's header, or io.EOF after the last file. An
// error the sender reported is passed to fail.
func (r *Reader) Next(fail func([]byte) error) (*Header, error) {
	for {
		kind, b, err := r.frame()
		if err != nil {
			return nil, err
		}
		switch kind {
		case kindPing:
		case kindDone:
			return nil, io.EOF
		case kindError:
			return nil, fail(b)
		case kindFile:
			var h Header
			if err := json.Unmarshal(b, &h); err != nil || h.Offset < 0 || h.Size < h.Offset {
				return nil, fmt.Errorf("invalid stream: bad file header")
			}
			return &h, nil
		default:
			return nil, fmt.Errorf("invalid stream: unexpected frame %q", kind)
		}
	}
}

// File is what Receive writes to: an *os.File.
type File interface {
	io.ReaderAt
	io.WriterAt
	Truncate(int64) error
}

// Receive writes the file announced by h to f, which holds its first h.Offset
// bytes, and checks the result against the sender's checksum.
func (r *Reader) Receive(h *Header, f File, progress func(int64), fail func([]byte) error) error {
	if err := f.Truncate(h.Offset); err != nil {
		return err
	}
	sum := sha256.New()
	if err := hashPrefix(sum, f, h.Offset, nil); err != nil {
		return err
	}
	off := h.Offset
	for {
		kind, b, err := r.frame()
		if err != nil {
			return err
		}
		switch kind {
		case kindPing:
			continue
		case kindError:
			return fail(b)
		case kindEnd:
			if off != h.Size || !bytes.Equal(b, sum.Sum(nil)) {
				return ErrChecksum
			}
			return nil
		case kindDeflate:
			if b, err = io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(b)), chunkSize+1)); err != nil {
				return fmt.Errorf("invalid stream: %w", err)
			}
		case kindRaw:
		default:
			return fmt.Errorf("invalid stream: unexpected frame %q", kind)
		}
		if len(b) > chunkSize || off+int64(len(b)) > h.Size {
			return fmt.Errorf("invalid stream: more data than announced")
		}
		if _, err := f.WriteAt(b, off); err != nil {
			return err
		}
		sum.Write(b)
		off += int64(len(b))
		if progress != nil {
			progress(int64(len(b)))
		}
	}
}
