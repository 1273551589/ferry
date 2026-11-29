// Package proto implements the stateless FSP v1 wire codec. It does not
// authenticate peers, access files, or manage transfer/persistence state.
package proto

import (
	"encoding/binary"
	"github.com/sleep/ferry/internal/errs"
	"unicode/utf8"
)

const MaxPayload = 8 << 20
const OfferFragmentSize = 1 << 20

// Writer has a sticky error and a hard allocation limit. Its zero value is ready.
type Writer struct {
	buf []byte
	err error
}

func (w *Writer) Err() error    { return w.err }
func (w *Writer) Bytes() []byte { return w.buf }
func (w *Writer) WriteRaw(b []byte) {
	if w.err != nil {
		return
	}
	if len(b) > MaxPayload-len(w.buf) {
		w.err = errs.ErrFrame
		return
	}
	w.buf = append(w.buf, b...)
}
func (w *Writer) WriteUint8(v uint8) { w.WriteRaw([]byte{v}) }
func (w *Writer) WriteUint16(v uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	w.WriteRaw(b[:])
}
func (w *Writer) WriteUint32(v uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	w.WriteRaw(b[:])
}
func (w *Writer) WriteUint64(v uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	w.WriteRaw(b[:])
}
func (w *Writer) WriteInt64(v int64) { w.WriteUint64(uint64(v)) }
func (w *Writer) WriteBool(v bool) {
	if v {
		w.WriteUint8(1)
	} else {
		w.WriteUint8(0)
	}
}
func (w *Writer) WriteString(v string) {
	if len(v) > 65535 || !utf8.ValidString(v) {
		w.err = errs.ErrFrame
		return
	}
	w.WriteUint16(uint16(len(v)))
	w.WriteRaw([]byte(v))
}
func (w *Writer) WriteBytes(v []byte) {
	if len(v) > MaxPayload {
		w.err = errs.ErrFrame
		return
	}
	w.WriteUint32(uint32(len(v)))
	w.WriteRaw(v)
}
func (w *Writer) WriteUvarint(v uint64) {
	var b [10]byte
	n := binary.PutUvarint(b[:], v)
	w.WriteRaw(b[:n])
}

// Reader borrows its input. ReadRaw/ReadBytes return borrowed slices; decoded
// Frame payloads own their data. Sticky errors make compound reads fail closed.
type Reader struct {
	buf []byte
	off int
	err error
}

func NewReader(b []byte) *Reader { return &Reader{buf: b} }
func (r *Reader) Err() error     { return r.err }
func (r *Reader) Remaining() int { return len(r.buf) - r.off }
func (r *Reader) ReadRaw(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > r.Remaining() {
		r.err = errs.ErrFrame
		return nil
	}
	b := r.buf[r.off : r.off+n]
	r.off += n
	return b
}
func (r *Reader) ReadUint8() uint8 {
	b := r.ReadRaw(1)
	if b == nil {
		return 0
	}
	return b[0]
}
func (r *Reader) ReadUint16() uint16 {
	b := r.ReadRaw(2)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint16(b)
}
func (r *Reader) ReadUint32() uint32 {
	b := r.ReadRaw(4)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint32(b)
}
func (r *Reader) ReadUint64() uint64 {
	b := r.ReadRaw(8)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}
func (r *Reader) ReadInt64() int64 { return int64(r.ReadUint64()) }
func (r *Reader) ReadBool() bool {
	v := r.ReadUint8()
	if v > 1 {
		r.err = errs.ErrFrame
	}
	return v == 1
}
func (r *Reader) ReadString(max uint16) string {
	n := r.ReadUint16()
	if n > max {
		r.err = errs.ErrFrame
		return ""
	}
	b := r.ReadRaw(int(n))
	if !utf8.Valid(b) {
		r.err = errs.ErrFrame
		return ""
	}
	return string(b)
}
func (r *Reader) ReadBytes(max uint32) []byte {
	n := r.ReadUint32()
	if n > max || uint64(n) > uint64(r.Remaining()) {
		r.err = errs.ErrFrame
		return nil
	}
	return r.ReadRaw(int(n))
}
func (r *Reader) ReadUvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.buf[r.off:])
	if n <= 0 {
		r.err = errs.ErrFrame
		return 0
	}
	r.off += n
	return v
}

// count validates the entire minimum wire footprint BEFORE any allocation.
func (r *Reader) count(minSize int) int {
	n := r.ReadUint32()
	if uint64(n) > uint64(r.Remaining()/minSize) {
		r.err = errs.ErrFrame
		return 0
	}
	return int(n)
}
func (r *Reader) finish() error {
	if r.err != nil || r.Remaining() != 0 {
		return errs.ErrFrame
	}
	return nil
}
