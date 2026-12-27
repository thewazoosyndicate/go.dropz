package tlv

import (
	"log/slog"
	"sync"
	"time"
)

// HeaderType represents the TLV packet header type
type HeaderType int

const (
	// HeaderTypeGeneral is for 5-bit length messages (≤31 bytes)
	HeaderTypeGeneral HeaderType = iota
	// HeaderTypeExtended13 is for 13-bit length messages (≤8191 bytes) - RECOMMENDED for sending
	HeaderTypeExtended13
	// HeaderTypeExtended16 is for 16-bit length messages - RECEIVE ONLY (not for sending to camera)
	HeaderTypeExtended16
)

// PacketHeader represents a parsed TLV packet header
type PacketHeader struct {
	IsStart        bool       // True if this is a start packet
	IsContinuation bool       // True if this is a continuation packet
	PacketType     HeaderType // Type of packet (only valid for start packets)
	MessageLength  int        // Total message length (only valid for start packets)
	PacketCounter  int        // Packet counter (only valid for continuation packets)
	HeaderSize     int        // Number of bytes consumed by the header
}

// TLVMessage represents a complete reassembled TLV message
type TLVMessage struct {
	CommandID byte   // Command/Query/Setting ID
	Status    byte   // Response status
	Payload   []byte // Message payload (after command ID and status)
}

// pendingMessage accumulates payload in arrival order: the 4-bit counter wraps
// after 0xF, so it can only validate sequence, never index storage.
type pendingMessage struct {
	length    int
	data      []byte
	packets   int // continuation packets received
	startTime time.Time
}

// FragmentCollector reassembles the messages of one characteristic. The camera
// sends them one after the other there, so a new start ends the previous one.
type FragmentCollector struct {
	pending *pendingMessage
	mu      sync.Mutex
	timeout time.Duration
	log     *slog.Logger // nil = silent; set via SetLogger
}

// ResponseTracker tracks pending command responses
type ResponseTracker struct {
	pendingCommands map[byte]chan *TLVMessage
	pushHandler     func(string, *TLVMessage)
	mu              sync.RWMutex
	log             *slog.Logger // nil = silent; set via SetLogger
}
