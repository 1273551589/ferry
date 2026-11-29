package proto

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sleep/ferry/internal/errs"
)

var update = flag.Bool("update", false, "regenerate reviewed FSP golden vectors")

func samples() []Frame {
	sid := SessionID{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	id := DeviceID{1, 2, 3, 4, 5, 6, 7, 8}
	hash := [32]byte{0x80, 0xff, 0x12, 0x34}
	hello := Hello{1, id, "电脑 Ferry", 2, 31, 1 << 20, hash}
	return []Frame{
		{HelloType, hello}, {HelloAckType, HelloAck(hello)},
		{AuthType, Auth{id, DeviceID{8, 7, 6, 5, 4, 3, 2, 1}, true, bytes.Repeat([]byte{0xab}, 32)}},
		{PairReqType, PairReq{id, "NAS", 2, hash}}, {PairProofType, PairProof{hash}}, {PairResultType, PairResult{true, false, 2}},
		{OfferType, Offer{sid, 2, 123456789, 1 << 20, 0, []FileItem{{1, "目录/a.txt", 123456789, 0644, -123456789, hash}, {2, "empty", 0, 0600, 42, [32]byte{}}}}},
		{AcceptType, Accept{sid, hash, []uint32{1, 3}, []RejectedID{{2, 2}, {4, 5}}}}, {RejectType, Reject{sid, 4}},
		{FileBeginType, FileBegin{sid, 1, 1 << 20}}, {FileEndType, FileEnd{sid, 1, hash, true}},
		{ChunkType, Chunk{sid, 1, 2, 2 << 20, hash, []byte{0, 1, 2, 0xff}}},
		{AckType, Ack{sid, 1, Bitmap{64, []uint64{0x8000000000000001, 0x0102030405060708}}, 987654321}},
		{CancelType, Cancel{sid, 9}}, {DoneType, Done{sid, 2, 123456789}},
		{ResumeStateType, ResumeState{sid, []FileState{{1, Bitmap{0, []uint64{1, 3}}}, {2, Bitmap{64, []uint64{math.MaxUint64}}}}}},
		{PingType, Ping{0x0102030405060708}}, {PongType, Pong{0x0807060504030201}},
		{ErrorType, Error{errs.CodeTimeout, "连接超时", true}}, {StatsType, Stats{sid, 123, 100, PathRelay, 12345}},
	}
}
func mustEncode(t *testing.T, f Frame) []byte {
	t.Helper()
	b, e := f.MarshalBinary()
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func requireFrameError(t *testing.T, e error) {
	t.Helper()
	if !errors.Is(e, errs.ErrFrame) {
		t.Fatalf("want E_FRAME, got %v", e)
	}
}
func packet(typ Type, p []byte) []byte {
	b := make([]byte, 5+len(p))
	b[0] = byte(typ)
	binary.BigEndian.PutUint32(b[1:5], uint32(len(p)))
	copy(b[5:], p)
	return b
}

type vector struct {
	Type    Type
	Payload json.RawMessage
	WireHex string
}

func TestGolden(t *testing.T) {
	for _, f := range samples() {
		t.Run(fmt.Sprintf("%02x", f.Type), func(t *testing.T) {
			base := filepath.Join("..", "..", "test", "vectors", fmt.Sprintf("%02x", f.Type))
			actual := mustEncode(t, f)
			if *update {
				if err := os.MkdirAll(filepath.Dir(base), 0755); err != nil {
					t.Fatal(err)
				}
				payload, err := json.Marshal(f.Payload)
				if err != nil {
					t.Fatal(err)
				}
				meta, err := json.MarshalIndent(vector{f.Type, payload, hex.EncodeToString(actual)}, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(base+".bin", actual, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(base+".json", append(meta, '\n'), 0644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(base + ".bin")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(actual, want) {
				t.Fatalf("wire differs: %x != %x", actual, want)
			}
			meta, err := os.ReadFile(base + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var v vector
			if err = json.Unmarshal(meta, &v); err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(f.Payload)
			var a, b any
			_ = json.Unmarshal(payload, &a)
			_ = json.Unmarshal(v.Payload, &b)
			if v.Type != f.Type || v.WireHex != hex.EncodeToString(want) || !reflect.DeepEqual(a, b) {
				t.Fatal("JSON vector differs")
			}
			var got Frame
			if err = got.UnmarshalBinary(want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, f) {
				t.Fatalf("roundtrip: %#v != %#v", got, f)
			}
		})
	}
}
func TestAllTruncations(t *testing.T) {
	for _, f := range samples() {
		t.Run(fmt.Sprintf("%02x", f.Type), func(t *testing.T) {
			b := mustEncode(t, f)
			for n := 0; n < len(b); n++ {
				var got Frame
				requireFrameError(t, got.UnmarshalBinary(b[:n]))
				if n >= 5 {
					cut := bytes.Clone(b[:n])
					binary.BigEndian.PutUint32(cut[1:5], uint32(n-5))
					requireFrameError(t, got.UnmarshalBinary(cut))
				}
			}
			extra := append(bytes.Clone(b), 0)
			binary.BigEndian.PutUint32(extra[1:5], uint32(len(extra)-5))
			var got Frame
			requireFrameError(t, got.UnmarshalBinary(extra))
			wrong := f
			wrong.Type = 0xff
			_, err := wrong.MarshalBinary()
			requireFrameError(t, err)
		})
	}
}
func TestMalformedFields(t *testing.T) {
	for _, tc := range []struct {
		typ    Type
		offset int
		value  []byte
	}{
		{HelloType, 10, []byte{255, 255}}, // string length
		{HelloType, 12, []byte{255}},      // invalid UTF8
		{AuthType, 16, []byte{2}},
		{AuthType, 17, []byte{255, 255, 255, 255}},
		{PairResultType, 0, []byte{2}},
		{OfferType, 32, []byte{1}},
		{OfferType, 33, []byte{255, 255, 255, 255}},
		{AcceptType, 48, []byte{255, 255, 255, 255}},
		{AcceptType, 60, []byte{255, 255, 255, 255}},
		{ChunkType, 32, []byte{255, 255, 255, 255}},
		{AckType, 24, []byte{255, 255, 255, 255}},
		{ResumeStateType, 16, []byte{255, 255, 255, 255}},
	} {
		for _, f := range samples() {
			if f.Type != tc.typ {
				continue
			}
			b := mustEncode(t, f)
			copy(b[5+tc.offset:], tc.value)
			var got Frame
			requireFrameError(t, got.UnmarshalBinary(b))
		}
	}
	// Invalid resume-token length, otherwise complete and well framed.
	p := make([]byte, 22)
	binary.BigEndian.PutUint32(p[17:21], 1)
	var f Frame
	requireFrameError(t, f.UnmarshalBinary(packet(AuthType, p)))
	_, err := (Frame{AuthType, Auth{ResumeToken: []byte{1}}}).MarshalBinary()
	requireFrameError(t, err)
	_, err = (Frame{OfferType, Offer{Compress: 1}}).MarshalBinary()
	requireFrameError(t, err)
	_, err = (Frame{PingType, nil}).MarshalBinary()
	requireFrameError(t, err)
	_, err = (Frame{HelloType, []byte{}}).MarshalBinary()
	requireFrameError(t, err)
	var nilFrame *Frame
	requireFrameError(t, nilFrame.UnmarshalBinary(nil))
	// Failed decode does not replace previously valid state.
	f = Frame{PingType, Ping{7}}
	requireFrameError(t, f.UnmarshalBinary([]byte{1}))
	if f.Payload != (Ping{7}) {
		t.Fatal("mutated on failure")
	}
}
func TestPayloadLimitAndUnknown(t *testing.T) {
	for _, n := range []int{0, MaxPayload} {
		f := Frame{0xfe, make([]byte, n)}
		b := mustEncode(t, f)
		var got Frame
		if err := got.UnmarshalBinary(b); err != nil {
			t.Fatal(err)
		}
		if len(got.Payload.([]byte)) != n {
			t.Fatal("length")
		}
	}
	_, err := (Frame{0xfe, make([]byte, MaxPayload+1)}).MarshalBinary()
	requireFrameError(t, err)
	var f Frame
	requireFrameError(t, f.UnmarshalBinary(packet(0xfe, make([]byte, MaxPayload+1))))
	data := make([]byte, MaxPayload-68)
	b := mustEncode(t, Frame{ChunkType, Chunk{Data: data}})
	if err := f.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	_, err = (Frame{ChunkType, Chunk{Data: append(data, 0)}}).MarshalBinary()
	requireFrameError(t, err)
	b = mustEncode(t, Frame{ChunkType, Chunk{Data: []byte{3}}})
	if err := f.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] = 4
	if f.Payload.(Chunk).Data[0] != 3 {
		t.Fatal("decoded data aliases input")
	}
}
func TestWriterReader(t *testing.T) {
	w := new(Writer)
	w.WriteUint8(255)
	w.WriteUint16(0x1234)
	w.WriteUint32(0x12345678)
	w.WriteUint64(math.MaxUint64)
	w.WriteInt64(-7)
	w.WriteBool(true)
	w.WriteBool(false)
	w.WriteString("你好")
	w.WriteBytes([]byte{1, 2})
	w.WriteUvarint(math.MaxUint64)
	if w.Err() != nil {
		t.Fatal(w.Err())
	}
	r := NewReader(w.Bytes())
	if r.ReadUint8() != 255 || r.ReadUint16() != 0x1234 || r.ReadUint32() != 0x12345678 || r.ReadUint64() != math.MaxUint64 || r.ReadInt64() != -7 || !r.ReadBool() || r.ReadBool() || r.ReadString(6) != "你好" || !bytes.Equal(r.ReadBytes(2), []byte{1, 2}) || r.ReadUvarint() != math.MaxUint64 || r.finish() != nil {
		t.Fatal("roundtrip")
	}
	for _, b := range [][]byte{nil, {0x80}, bytes.Repeat([]byte{255}, 10)} {
		r = NewReader(b)
		r.ReadUvarint()
		requireFrameError(t, r.Err())
		r.ReadUvarint()
		requireFrameError(t, r.Err())
	}
	r = NewReader([]byte{0, 3, 'a', 'b', 'c'})
	r.ReadString(2)
	requireFrameError(t, r.Err())
	r = NewReader([]byte{0, 0, 0, 3, 1, 2, 3})
	r.ReadBytes(2)
	requireFrameError(t, r.Err())
	r = NewReader(nil)
	r.ReadRaw(-1)
	requireFrameError(t, r.Err())
	for _, s := range []string{strings.Repeat("x", 65536), string([]byte{255})} {
		w = new(Writer)
		w.WriteString(s)
		requireFrameError(t, w.Err())
	}
	w = new(Writer)
	w.WriteBytes(make([]byte, MaxPayload+1))
	requireFrameError(t, w.Err())
	w = new(Writer)
	w.WriteRaw(make([]byte, MaxPayload))
	w.WriteUint8(1)
	w.WriteUint8(2)
	requireFrameError(t, w.Err())
	// Exact string maximum and overflowing compound frame writer.
	b := mustEncode(t, Frame{PairReqType, PairReq{DeviceName: strings.Repeat("a", 65535)}})
	var f Frame
	if err := f.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	_, err := (Frame{HelloType, Hello{DeviceName: string([]byte{255})}}).MarshalBinary()
	requireFrameError(t, err)
	_, err = (Frame{AuthType, Auth{ResumeToken: make([]byte, 32)}}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	b = mustEncode(t, Frame{AuthType, Auth{}})
	if err = f.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
}
func TestBitmap(t *testing.T) {
	p := Bitmap{63, []uint64{1, 1 << 63, 0x0102030405060708}}
	b, err := p.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(b) != "0000003f00000003000000000000000180000000000000000102030405060708" {
		t.Fatalf("endianness: %x", b)
	}
	var got Bitmap
	if err = got.UnmarshalBinary(b); err != nil || !reflect.DeepEqual(got, p) {
		t.Fatal(err, got)
	}
	for i := 0; i < len(b); i++ {
		requireFrameError(t, got.UnmarshalBinary(b[:i]))
	}
	requireFrameError(t, got.UnmarshalBinary(append(bytes.Clone(b), 0)))
	var nilBitmap *Bitmap
	requireFrameError(t, nilBitmap.UnmarshalBinary(nil))
	requireFrameError(t, got.UnmarshalBinary(make([]byte, MaxPayload+1)))
	_, err = (Bitmap{Words: make([]uint64, MaxPayload/8)}).MarshalBinary()
	requireFrameError(t, err)
}
func TestOfferFragments(t *testing.T) {
	p := Offer{SessionID: SessionID{1}, TotalFiles: 300, ChunkSize: 1 << 20, TotalBytes: 123, Items: make([]FileItem, 300)}
	for i := range p.Items {
		p.Items[i] = FileItem{FileID: uint32(i + 1), RelPath: strings.Repeat("a", 4096), Size: 1}
	}
	parts, err := SplitOffer(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 {
		t.Fatalf("fragments=%d", len(parts))
	}
	for i, f := range parts {
		b := mustEncode(t, f)
		if len(b)-5 > OfferFragmentSize {
			t.Fatal("oversized")
		}
		if i > 0 && f.Payload.(Offer).TotalFiles != 0 {
			t.Fatal("continuation total")
		}
		var got Frame
		if err = got.UnmarshalBinary(b); err != nil {
			t.Fatal(err)
		}
		parts[i] = got
	}
	// Exercise multiple continuation fragments, including a continuation flush.
	multi := p
	multi.Items = append(append([]FileItem{}, p.Items...), p.Items...)
	multi.TotalFiles = 600
	more, e := SplitOffer(multi)
	if e != nil || len(more) < 3 {
		t.Fatal(e)
	}
	if _, e = JoinOffers(more); e != nil {
		t.Fatal(e)
	}
	got, err := JoinOffers(parts)
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatal("join", err)
	}
	_, err = JoinOffers(nil)
	requireFrameError(t, err)
	_, err = JoinOffers([]Frame{{PingType, Ping{}}})
	requireFrameError(t, err)
	bad := append([]Frame(nil), parts...)
	part := bad[1].Payload.(Offer)
	part.SessionID[0]++
	bad[1].Payload = part
	_, err = JoinOffers(bad)
	requireFrameError(t, err)
	_, err = JoinOffers(parts[:1])
	requireFrameError(t, err)
	part = parts[1].Payload.(Offer)
	part.TotalFiles = 1
	bad[1].Payload = part
	_, err = JoinOffers(bad)
	requireFrameError(t, err)
	part = parts[1].Payload.(Offer)
	part.Items = append(part.Items, p.Items...)
	bad[1].Payload = part
	_, err = JoinOffers(bad)
	requireFrameError(t, err)
	_, err = JoinOffers([]Frame{{OfferType, Offer{Items: []FileItem{{}}}}})
	requireFrameError(t, err)
	_, err = SplitOffer(Offer{TotalFiles: 1})
	requireFrameError(t, err)
	_, err = SplitOffer(Offer{Compress: 1})
	requireFrameError(t, err)
	_, err = SplitOffer(Offer{TotalFiles: 1, Items: []FileItem{{RelPath: strings.Repeat("x", 65536)}}})
	requireFrameError(t, err)
	parts, err = SplitOffer(Offer{})
	if err != nil || len(parts) != 1 {
		t.Fatal(err)
	}
	if _, err = JoinOffers(parts); err != nil {
		t.Fatal(err)
	}
	// Exact threshold: 37-byte header + 16 * 58-byte items + path bytes.
	exact := Offer{TotalFiles: 16, Items: make([]FileItem, 16)}
	for i := range exact.Items {
		exact.Items[i].RelPath = strings.Repeat("x", 65475)
	}
	exact.Items[0].RelPath += strings.Repeat("x", 11)
	// 37 + 16*(58+65475) + 11 = 1048576.
	parts, err = SplitOffer(exact)
	if err != nil || len(parts) != 1 {
		t.Fatal("exact boundary", err, len(parts))
	}
	exact.Items[0].RelPath += "x"
	parts, err = SplitOffer(exact)
	if err != nil || len(parts) != 2 {
		t.Fatal("above boundary", err, len(parts))
	}
	huge := Offer{Items: make([]FileItem, 130)}
	for i := range huge.Items {
		huge.Items[i].RelPath = strings.Repeat("x", 65535)
	}
	_, err = (Frame{OfferType, huge}).MarshalBinary()
	requireFrameError(t, err)
}

// TestWirePaths covers only structurally invalid names. Containment (absolute
// paths, "..") is deliberately NOT enforced here: the receiver decides it with
// fs.SafeJoin against its own root, and duplicating the check would turn a
// clear rejection into an opaque E_FRAME on the sender.
func TestWirePaths(t *testing.T) {
	for _, name := range []string{"", ".", "./", "a\x00b", "a\nb"} {
		w := new(Writer)
		// Build invalid compact item independently of the encoder validator.
		w.WriteRaw(make([]byte, 56))
		w.WriteString(name)
		p := new(Writer)
		p.WriteRaw(make([]byte, 33))
		p.WriteUint32(1)
		p.WriteRaw(w.Bytes())
		var f Frame
		requireFrameError(t, f.UnmarshalBinary(packet(OfferType, p.Bytes())))
		_, err := (Frame{OfferType, Offer{Items: []FileItem{{RelPath: name}}}}).MarshalBinary()
		requireFrameError(t, err)
	}
}

// A traversal path must survive the wire layer so the receiver can refuse it
// with a reason. The safety property lives in fs.SafeJoin, not in the codec.
func TestWireAllowsTraversalForReceiverToJudge(t *testing.T) {
	for _, name := range []string{"../a", "a/../b", "/root/evil", "....//x"} {
		b, err := (Frame{OfferType, Offer{TotalFiles: 1, Items: []FileItem{{RelPath: name}}}}).MarshalBinary()
		if err != nil {
			t.Fatalf("%q must be encodable: %v", name, err)
		}
		var f Frame
		if err := f.UnmarshalBinary(b); err != nil {
			t.Fatalf("%q must be decodable: %v", name, err)
		}
	}
}

func FuzzFrameUnmarshal(f *testing.F) {
	for _, v := range samples() {
		b, err := v.MarshalBinary()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte{0x15, 255, 255, 255, 255})
	f.Add([]byte{})
	f.Add(packet(0xfe, []byte{1}))
	f.Fuzz(func(t *testing.T, b []byte) {
		var v Frame
		if err := v.UnmarshalBinary(b); err != nil {
			requireFrameError(t, err)
			return
		}
		out, err := v.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out, b) {
			t.Fatalf("noncanonical roundtrip")
		}
	})
}
