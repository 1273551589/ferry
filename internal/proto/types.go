package proto

import "github.com/sleep/ferry/internal/errs"

type Type uint8

const (
	HelloType       Type = 0x01
	HelloAckType    Type = 0x02
	AuthType        Type = 0x03
	PairReqType     Type = 0x04
	PairProofType   Type = 0x05
	PairResultType  Type = 0x06
	OfferType       Type = 0x10
	AcceptType      Type = 0x11
	RejectType      Type = 0x12
	FileBeginType   Type = 0x13
	FileEndType     Type = 0x14
	ChunkType       Type = 0x15
	AckType         Type = 0x16
	CancelType      Type = 0x17
	DoneType        Type = 0x18
	ResumeStateType Type = 0x19
	// PathHintType carries a punching address: the sender's own STUN mapping, so
	// the peer can aim a probe at it. It rides the encrypted relay channel, which
	// is the only path the two peers share before one exists.
	PathHintType Type = 0x1A
	PingType     Type = 0x20
	PongType     Type = 0x21
	ErrorType    Type = 0x22
	StatsType    Type = 0x23
)
const ProtocolVersion uint16 = 1
const (
	FeatureResume uint32 = 1 << iota
	FeatureMultiStream
	FeatureHRP
	FeatureSparse
	FeatureSymlink
)

// PathKind is how a connection was established. The String form is what the CLI
// prints, so it names the user-visible concept rather than the wire value.
type PathKind uint8

// String renders a path the way `ferry path` shows it.
func (k PathKind) String() string {
	switch k {
	case PathLAN:
		return "lan_direct"
	case PathWAN:
		return "wan_direct"
	case PathRelay:
		return "relay"
	case PathWeb:
		return "web"
	}
	return "unknown"
}

const (
	PathLAN PathKind = 1 + iota
	PathWAN
	PathRelay
	PathWeb
)

type DeviceID [8]byte
type SessionID [16]byte

type Hello struct {
	ProtoVersion uint16
	DeviceID     DeviceID
	DeviceName   string
	Platform     uint8
	Features     uint32
	ChunkSize    uint32
	Nonce        [32]byte
}
type HelloAck Hello
type Auth struct {
	DeviceID     DeviceID
	PeerDeviceID DeviceID
	Trusted      bool
	ResumeToken  []byte
}
type PairReq struct {
	DeviceID   DeviceID
	DeviceName string
	Platform   uint8
	PK         [32]byte
}
type PairProof struct{ Commitment [32]byte }
type PairResult struct {
	Accepted bool
	VerifyOK bool
	Reason   uint8
}
type FileItem struct {
	FileID   uint32
	RelPath  string
	Size     uint64
	Mode     uint32
	MtimeMS  int64
	FileHash [32]byte
}
type Offer struct {
	SessionID  SessionID
	TotalFiles uint32
	TotalBytes uint64
	ChunkSize  uint32
	Compress   uint8
	Items      []FileItem
}
type RejectedID struct {
	FileID uint32
	Reason uint8
}
type Accept struct {
	SessionID   SessionID
	ResumeToken [32]byte
	AcceptedIDs []uint32
	RejectIDs   []RejectedID
}
type Reject struct {
	SessionID SessionID
	Reason    uint8
}
type FileBegin struct {
	SessionID SessionID
	FileID    uint32
	ChunkSize uint32
}
type FileEnd struct {
	SessionID SessionID
	FileID    uint32
	FileHash  [32]byte
	OK        bool
}
type Chunk struct {
	SessionID  SessionID
	FileID     uint32
	ChunkIndex uint32
	Offset     uint64
	DataHash   [32]byte
	Data       []byte
}

// WordCount and DataLen are derived from slices, never independently mutable.
type Bitmap struct {
	Base  uint32
	Words []uint64
}
type Ack struct {
	SessionID  SessionID
	FileID     uint32
	Bitmap     Bitmap
	AckedBytes uint64
}
type Cancel struct {
	SessionID SessionID
	Reason    uint8
}
type Done struct {
	SessionID     SessionID
	FilesDone     uint32
	BytesVerified uint64
}
type FileState struct {
	FileID uint32
	Bitmap Bitmap
}
type ResumeState struct {
	SessionID SessionID
	PerFile   []FileState
}

// PathHint is one side's punching address, sent over the relay.
//
// Version is present so a future change (IPv6, several candidates) can be told
// apart from this one instead of being misparsed as a v4 address.
type PathHint struct {
	Version uint8
	Port    uint16
	// IP is four bytes, network order. Empty means "I could not learn my mapping".
	IP []byte
}

type Ping struct{ Nonce uint64 }
type Pong struct{ Nonce uint64 }
type Error struct {
	Code      errs.Code
	Msg       string
	Retryable bool
}
type Stats struct {
	SessionID  SessionID
	BytesSent  uint64
	BytesAcked uint64
	Path       PathKind
	RTTUS      uint32
}

// Frame holds a value payload of the type corresponding to Type. Unknown types
// carry []byte, enabling §12 forward compatibility outside the handshake.
type Frame struct {
	Type    Type
	Payload any
}
