package proto

import (
	"encoding/binary"
	"github.com/sleep/ferry/internal/errs"
	"path"
	"strings"
	"unicode"
)

func writeHello(w *Writer, p Hello) {
	w.WriteUint16(p.ProtoVersion)
	w.WriteRaw(p.DeviceID[:])
	w.WriteString(p.DeviceName)
	w.WriteUint8(p.Platform)
	w.WriteUint32(p.Features)
	w.WriteUint32(p.ChunkSize)
	w.WriteRaw(p.Nonce[:])
}
func readHello(r *Reader) (p Hello) {
	p.ProtoVersion = r.ReadUint16()
	copy(p.DeviceID[:], r.ReadRaw(8))
	p.DeviceName = r.ReadString(65535)
	p.Platform = r.ReadUint8()
	p.Features = r.ReadUint32()
	p.ChunkSize = r.ReadUint32()
	copy(p.Nonce[:], r.ReadRaw(32))
	return
}
func writeBitmap(w *Writer, p Bitmap) {
	w.WriteUint32(p.Base)
	w.WriteUint32(uint32(len(p.Words)))
	for _, v := range p.Words {
		w.WriteUint64(v)
	}
}
func readBitmap(r *Reader) (p Bitmap) {
	p.Base = r.ReadUint32()
	n := r.count(8)
	p.Words = make([]uint64, n)
	for i := range p.Words {
		p.Words[i] = r.ReadUint64()
	}
	return
}

// validWirePath checks the platform-independent §13 syntax only. Native
// filesystem containment and symlink checks still belong to internal/fs.
// validWirePath rejects only what cannot be a path at all: empty, control
// characters, and a form that normalises away. Containment is NOT decided here.
//
// Traversal is the receiver's decision, made by fs.SafeJoin against its own
// root. Encoding it here too would make the sender enforce the receiver's
// policy, and would turn "your path was refused" into an opaque E_FRAME before
// the receiver ever saw the offer. A peer is free to send "..", and the
// receiver is free to refuse it.
func validWirePath(s string) bool {
	if s == "" || path.Clean(s) == "." {
		return false
	}
	return strings.IndexFunc(s, unicode.IsControl) < 0
}
func writeItem(w *Writer, p FileItem) {
	if !validWirePath(p.RelPath) {
		w.err = errs.ErrFrame
		return
	}
	w.WriteUint32(p.FileID)
	w.WriteUint64(p.Size)
	w.WriteUint32(p.Mode)
	w.WriteInt64(p.MtimeMS)
	w.WriteRaw(p.FileHash[:])
	w.WriteString(p.RelPath)
}
func readItem(r *Reader) (p FileItem) {
	p.FileID = r.ReadUint32()
	p.Size = r.ReadUint64()
	p.Mode = r.ReadUint32()
	p.MtimeMS = r.ReadInt64()
	copy(p.FileHash[:], r.ReadRaw(32))
	p.RelPath = r.ReadString(65535)
	if !validWirePath(p.RelPath) {
		r.err = errs.ErrFrame
	}
	return
}

func (f Frame) MarshalBinary() ([]byte, error) {
	w := new(Writer)
	// Dispatch on both type and value: accidental mismatches never emit a frame.
	switch p := f.Payload.(type) {
	case Hello:
		if f.Type != HelloType {
			return nil, errs.ErrFrame
		}
		writeHello(w, p)
	case HelloAck:
		if f.Type != HelloAckType {
			return nil, errs.ErrFrame
		}
		writeHello(w, Hello(p))
	case Auth:
		if f.Type != AuthType || (len(p.ResumeToken) != 0 && len(p.ResumeToken) != 32) {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.DeviceID[:])
		w.WriteRaw(p.PeerDeviceID[:])
		w.WriteBool(p.Trusted)
		w.WriteBytes(p.ResumeToken)
	case PairReq:
		if f.Type != PairReqType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.DeviceID[:])
		w.WriteString(p.DeviceName)
		w.WriteUint8(p.Platform)
		w.WriteRaw(p.PK[:])
	case PairProof:
		if f.Type != PairProofType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.Commitment[:])
	case PairResult:
		if f.Type != PairResultType {
			return nil, errs.ErrFrame
		}
		w.WriteBool(p.Accepted)
		w.WriteBool(p.VerifyOK)
		w.WriteUint8(p.Reason)
	case Offer:
		if f.Type != OfferType || p.Compress != 0 {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(p.TotalFiles)
		w.WriteUint64(p.TotalBytes)
		w.WriteUint32(p.ChunkSize)
		w.WriteUint8(p.Compress)
		w.WriteUint32(uint32(len(p.Items)))
		for _, v := range p.Items {
			writeItem(w, v)
		}
	case Accept:
		if f.Type != AcceptType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteRaw(p.ResumeToken[:])
		w.WriteUint32(uint32(len(p.AcceptedIDs)))
		for _, v := range p.AcceptedIDs {
			w.WriteUint32(v)
		}
		w.WriteUint32(uint32(len(p.RejectIDs)))
		for _, v := range p.RejectIDs {
			w.WriteUint32(v.FileID)
			w.WriteUint8(v.Reason)
		}
	case Reject:
		if f.Type != RejectType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint8(p.Reason)
	case FileBegin:
		if f.Type != FileBeginType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(p.FileID)
		w.WriteUint32(p.ChunkSize)
	case FileEnd:
		if f.Type != FileEndType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(p.FileID)
		w.WriteRaw(p.FileHash[:])
		w.WriteBool(p.OK)
	case Chunk:
		if f.Type != ChunkType || len(p.Data) > MaxPayload-68 {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(p.FileID)
		w.WriteUint32(p.ChunkIndex)
		w.WriteUint64(p.Offset)
		w.WriteUint32(uint32(len(p.Data)))
		w.WriteRaw(p.DataHash[:])
		w.WriteRaw(p.Data)
	case Ack:
		if f.Type != AckType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(p.FileID)
		writeBitmap(w, p.Bitmap)
		w.WriteUint64(p.AckedBytes)
	case Cancel:
		if f.Type != CancelType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint8(p.Reason)
	case Done:
		if f.Type != DoneType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(p.FilesDone)
		w.WriteUint64(p.BytesVerified)
	case ResumeState:
		if f.Type != ResumeStateType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint32(uint32(len(p.PerFile)))
		for _, v := range p.PerFile {
			w.WriteUint32(v.FileID)
			writeBitmap(w, v.Bitmap)
		}
	case PathHint:
		if f.Type != PathHintType {
			return nil, errs.ErrFrame
		}
		if len(p.IP) == 0 {
			// A hint without an address is legal (STUN failed). Only the version is
			// written: emitting a port the reader would ignore makes two encodings
			// of the same message, and a codec that does not round-trip byte for
			// byte is a codec whose frames cannot be compared or hashed.
			w.WriteUint8(p.Version)
			break
		}
		if len(p.IP) != 4 {
			return nil, errs.ErrFrame.WithHint("path hint IP must be 4 bytes or empty")
		}
		w.WriteUint8(p.Version)
		w.WriteUint16(p.Port)
		w.WriteRaw(p.IP)
	case Ping:
		if f.Type != PingType {
			return nil, errs.ErrFrame
		}
		w.WriteUint64(p.Nonce)
	case Pong:
		if f.Type != PongType {
			return nil, errs.ErrFrame
		}
		w.WriteUint64(p.Nonce)
	case Error:
		if f.Type != ErrorType {
			return nil, errs.ErrFrame
		}
		w.WriteUint16(uint16(p.Code))
		w.WriteString(p.Msg)
		w.WriteBool(p.Retryable)
	case Stats:
		if f.Type != StatsType {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p.SessionID[:])
		w.WriteUint64(p.BytesSent)
		w.WriteUint64(p.BytesAcked)
		w.WriteUint8(uint8(p.Path))
		w.WriteUint32(p.RTTUS)
	case []byte:
		if known(f.Type) {
			return nil, errs.ErrFrame
		}
		w.WriteRaw(p)
	default:
		return nil, errs.ErrFrame
	}
	if w.Err() != nil {
		return nil, w.Err()
	}
	b := make([]byte, 5+len(w.buf))
	b[0] = byte(f.Type)
	binary.BigEndian.PutUint32(b[1:5], uint32(len(w.buf)))
	copy(b[5:], w.buf)
	return b, nil
}
func known(t Type) bool {
	return t >= HelloType && t <= PairResultType ||
		t >= OfferType && t <= PathHintType ||
		t >= PingType && t <= StatsType
}

// UnmarshalBinary consumes exactly one frame and commits only on success.
// Length and collection footprints are checked before copying or allocating.
func (f *Frame) UnmarshalBinary(b []byte) error {
	if f == nil || len(b) < 5 {
		return errs.ErrFrame
	}
	n := binary.BigEndian.Uint32(b[1:5])
	if n > MaxPayload || uint64(n) != uint64(len(b)-5) {
		return errs.ErrFrame
	}
	t := Type(b[0])
	r := NewReader(b[5:])
	var payload any
	switch t {
	case HelloType:
		payload = readHello(r)
	case HelloAckType:
		payload = HelloAck(readHello(r))
	case AuthType:
		p := Auth{}
		copy(p.DeviceID[:], r.ReadRaw(8))
		copy(p.PeerDeviceID[:], r.ReadRaw(8))
		p.Trusted = r.ReadBool()
		p.ResumeToken = append([]byte(nil), r.ReadBytes(32)...)
		if len(p.ResumeToken) != 0 && len(p.ResumeToken) != 32 {
			return errs.ErrFrame
		}
		payload = p
	case PairReqType:
		p := PairReq{}
		copy(p.DeviceID[:], r.ReadRaw(8))
		p.DeviceName = r.ReadString(65535)
		p.Platform = r.ReadUint8()
		copy(p.PK[:], r.ReadRaw(32))
		payload = p
	case PairProofType:
		p := PairProof{}
		copy(p.Commitment[:], r.ReadRaw(32))
		payload = p
	case PairResultType:
		payload = PairResult{r.ReadBool(), r.ReadBool(), r.ReadUint8()}
	case OfferType:
		p := Offer{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.TotalFiles = r.ReadUint32()
		p.TotalBytes = r.ReadUint64()
		p.ChunkSize = r.ReadUint32()
		p.Compress = r.ReadUint8()
		if p.Compress != 0 {
			return errs.ErrFrame
		}
		n := r.count(58)
		p.Items = make([]FileItem, n)
		for i := range p.Items {
			p.Items[i] = readItem(r)
		}
		payload = p
	case AcceptType:
		p := Accept{}
		copy(p.SessionID[:], r.ReadRaw(16))
		copy(p.ResumeToken[:], r.ReadRaw(32))
		n := r.count(4)
		p.AcceptedIDs = make([]uint32, n)
		for i := range p.AcceptedIDs {
			p.AcceptedIDs[i] = r.ReadUint32()
		}
		n = r.count(5)
		p.RejectIDs = make([]RejectedID, n)
		for i := range p.RejectIDs {
			p.RejectIDs[i] = RejectedID{r.ReadUint32(), r.ReadUint8()}
		}
		payload = p
	case RejectType:
		p := Reject{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.Reason = r.ReadUint8()
		payload = p
	case FileBeginType:
		p := FileBegin{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.FileID = r.ReadUint32()
		p.ChunkSize = r.ReadUint32()
		payload = p
	case FileEndType:
		p := FileEnd{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.FileID = r.ReadUint32()
		copy(p.FileHash[:], r.ReadRaw(32))
		p.OK = r.ReadBool()
		payload = p
	case ChunkType:
		p := Chunk{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.FileID = r.ReadUint32()
		p.ChunkIndex = r.ReadUint32()
		p.Offset = r.ReadUint64()
		n := r.ReadUint32()
		copy(p.DataHash[:], r.ReadRaw(32))
		if uint64(n) > uint64(r.Remaining()) {
			return errs.ErrFrame
		}
		p.Data = append([]byte(nil), r.ReadRaw(int(n))...)
		payload = p
	case AckType:
		p := Ack{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.FileID = r.ReadUint32()
		p.Bitmap = readBitmap(r)
		p.AckedBytes = r.ReadUint64()
		payload = p
	case CancelType:
		p := Cancel{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.Reason = r.ReadUint8()
		payload = p
	case DoneType:
		p := Done{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.FilesDone = r.ReadUint32()
		p.BytesVerified = r.ReadUint64()
		payload = p
	case ResumeStateType:
		p := ResumeState{}
		copy(p.SessionID[:], r.ReadRaw(16))
		n := r.count(12)
		p.PerFile = make([]FileState, n)
		for i := range p.PerFile {
			p.PerFile[i] = FileState{r.ReadUint32(), readBitmap(r)}
		}
		payload = p
	case PathHintType:
		// The layout is fixed: version, has-IP flag, port, then four address bytes
		// only when the flag is set. The first version read the port only when the
		// flag was set, so a hint without an address left two bytes unread and the
		// frame was rejected as malformed — a shape mismatch between writer and
		// reader that the round-trip test caught immediately.
		// The address is optional and its presence is implied by the frame length,
		// not by a flag byte: version alone means "STUN failed", version+port+ip
		// means an address. A flag added a redundant encoding for the same message
		// and the writer and reader disagreed about the port, which the round-trip
		// test caught as a fuzz failure.
		h := PathHint{Version: r.ReadUint8()}
		if r.Remaining() >= 6 {
			h.Port = r.ReadUint16()
			h.IP = append([]byte(nil), r.ReadRaw(4)...)
		}
		payload = h
	case PingType:
		payload = Ping{r.ReadUint64()}
	case PongType:
		payload = Pong{r.ReadUint64()}
	case ErrorType:
		payload = Error{errs.Code(r.ReadUint16()), r.ReadString(65535), r.ReadBool()}
	case StatsType:
		p := Stats{}
		copy(p.SessionID[:], r.ReadRaw(16))
		p.BytesSent = r.ReadUint64()
		p.BytesAcked = r.ReadUint64()
		p.Path = PathKind(r.ReadUint8())
		p.RTTUS = r.ReadUint32()
		payload = p
	default:
		payload = append([]byte(nil), r.ReadRaw(r.Remaining())...)
	}
	if err := r.finish(); err != nil {
		return err
	}
	*f = Frame{t, payload}
	return nil
}
