// Package core schedules Ferry transfers: it turns a manifest into frames,
// pumps chunks with flow control, and lands bytes through the safe writer.
package core

import (
	"errors"
	"io"
	"sync"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// FrameHeader is the on-wire prefix: type(1) + payload length(4, big endian).
// proto.Frame.MarshalBinary already emits header and payload together, so the
// reader peeks five bytes to learn the total size before allocating anything.
const FrameHeader = 5

// Conn is the whole transport surface the scheduler needs. internal/transport
// provides the QUIC implementation; Loopback below is the in-memory one used by
// tests, so the scheduler can be validated before the wire is ready.
//
// Send must not be called concurrently with itself; Recv must have exactly one
// reader. Both are safe to call from different goroutines.
type Conn interface {
	Send(f proto.Frame) error
	Recv() (proto.Frame, error)
	Close() error
}

// readFrame reads one frame. The declared length is validated against the
// protocol ceiling before the buffer is allocated, so a hostile header cannot
// force a large allocation (docs/02 §13).
func readFrame(r io.Reader) (proto.Frame, error) {
	var head [FrameHeader]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return proto.Frame{}, errs.ErrFrame.Wrap(err)
	}
	n := uint32(head[1])<<24 | uint32(head[2])<<16 | uint32(head[3])<<8 | uint32(head[4])
	if n == 0 {
		return proto.Frame{}, errs.ErrFrame.Wrap(errors.New("empty payload"))
	}
	if n > proto.MaxPayload {
		return proto.Frame{}, errs.ErrFrame.Wrap(errors.New("payload exceeds 8 MiB"))
	}
	buf := make([]byte, FrameHeader+int(n))
	copy(buf, head[:])
	if _, err := io.ReadFull(r, buf[FrameHeader:]); err != nil {
		return proto.Frame{}, errs.ErrFrame.Wrap(err)
	}
	var f proto.Frame
	if err := f.UnmarshalBinary(buf); err != nil {
		return proto.Frame{}, err
	}
	return f, nil
}

func writeFrame(w io.Writer, f proto.Frame) error {
	b, err := f.MarshalBinary()
	if err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	return nil
}

// pipeConn is one end of an in-memory full-duplex connection. Frames travel
// through a buffered channel, so a slow reader applies real backpressure
// instead of letting memory grow.
//
// Both ends share one shutdown channel: closing either side is a connection
// failure for both, exactly as a dropped link behaves. A per-end channel would
// leave the peer blocked in Recv forever, which is the shape of a hang rather
// than a disconnect.
type pipeConn struct {
	out    chan proto.Frame
	in     chan proto.Frame
	closed chan struct{}
	once   *sync.Once
}

func newPipePair(depth int) (*pipeConn, *pipeConn) {
	a2b := make(chan proto.Frame, depth)
	b2a := make(chan proto.Frame, depth)
	shutdown := make(chan struct{})
	once := new(sync.Once)
	a := &pipeConn{out: a2b, in: b2a, closed: shutdown, once: once}
	b := &pipeConn{out: b2a, in: a2b, closed: shutdown, once: once}
	return a, b
}

func (c *pipeConn) Send(f proto.Frame) error {
	if f.Payload != nil {
		// Round-trip through the codec so loopback cannot accept a frame a real
		// peer would reject. This is what makes these tests statements about the
		// protocol rather than about Go structs. It also gives the receiver its
		// own copy of the payload bytes: without the round trip, a sender reusing
		// one read buffer would mutate frames already queued here.
		b, err := f.MarshalBinary()
		if err != nil {
			return err
		}
		var decoded proto.Frame
		if err := decoded.UnmarshalBinary(b); err != nil {
			return err
		}
		f = decoded
	}
	// Check the shutdown signal first: when a frame is still buffered and the
	// connection is also closed, sending must report the closure rather than
	// silently succeeding into a queue nobody will drain.
	select {
	case <-c.closed:
		return errs.ErrTimeout.Wrap(errors.New("connection closed"))
	default:
	}
	select {
	case c.out <- f:
		return nil
	case <-c.closed:
		return errs.ErrTimeout.Wrap(errors.New("connection closed"))
	}
}

func (c *pipeConn) Recv() (proto.Frame, error) {
	select {
	case f := <-c.in:
		return f, nil
	case <-c.closed:
		return proto.Frame{}, errs.ErrTimeout.Wrap(errors.New("connection closed"))
	}
}

func (c *pipeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// Loopback returns the two ends of an in-memory connection pair.
func Loopback(depth int) (Conn, Conn) {
	if depth <= 0 {
		depth = 64
	}
	return newPipePair(depth)
}

// NewStreamConn adapts a duplex byte stream (a QUIC stream, a TCP socket, or a
// pipe) into a Conn. This is the path internal/transport will use: frames are
// length-checked as they are read off the wire.
func NewStreamConn(rw io.ReadWriter) Conn {
	return &streamConn{rw: rw, sendMu: make(chan struct{}, 1)}
}

type streamConn struct {
	rw     io.ReadWriter
	sendMu chan struct{}
}

func (c *streamConn) Send(f proto.Frame) error {
	// One frame at a time on the wire: interleaved writes would corrupt layout.
	c.sendMu <- struct{}{}
	defer func() { <-c.sendMu }()
	return writeFrame(c.rw, f)
}

func (c *streamConn) Recv() (proto.Frame, error) { return readFrame(c.rw) }

func (c *streamConn) Close() error {
	if closer, ok := c.rw.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
