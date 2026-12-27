package tlv

import (
	"fmt"
	"log/slog"
	"time"
)

// NewFragmentCollector drops a message that is still incomplete after timeout.
func NewFragmentCollector(timeout time.Duration) *FragmentCollector {
	return &FragmentCollector{timeout: timeout}
}

// SetLogger enables diagnostics for silently discarded data; nil stays silent.
func (fc *FragmentCollector) SetLogger(log *slog.Logger) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.log = log
}

// ProcessFragment takes one packet and returns the message it completes, if any.
func (fc *FragmentCollector) ProcessFragment(data []byte) (*TLVMessage, error) {
	header, err := ParseHeader(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse header: %w", err)
	}
	payload, err := ExtractPayload(data, header)
	if err != nil {
		return nil, fmt.Errorf("failed to extract payload: %w", err)
	}

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if header.IsStart {
		fc.dropPending("superseded by a new message")
		fc.pending = &pendingMessage{length: header.MessageLength, startTime: time.Now()}
	} else {
		if fc.pending != nil && time.Since(fc.pending.startTime) > fc.timeout {
			fc.dropPending("timed out")
		}
		if fc.pending == nil {
			return nil, fmt.Errorf("continuation packet %d with no matching start packet", header.PacketCounter)
		}
		// A duplicated packet (stale BlueZ watcher, retransmission) fails this
		// check and is dropped; the original stream continues undamaged.
		if expected := fc.pending.packets & PacketCountMask; header.PacketCounter != expected {
			return nil, fmt.Errorf("packet sequence error: expected %d, got %d", expected, header.PacketCounter)
		}
		fc.pending.packets++
	}

	msg := fc.pending
	msg.data = append(msg.data, payload...)
	if len(msg.data) < msg.length {
		return nil, nil
	}
	fc.pending = nil
	return ParseTLVResponse(msg.data[:msg.length])
}

// dropPending says why a response will surface as a command timeout.
func (fc *FragmentCollector) dropPending(reason string) {
	if fc.pending == nil {
		return
	}
	if fc.log != nil {
		fc.log.Debug("Incomplete message dropped", "reason", reason,
			"received", len(fc.pending.data), "expected", fc.pending.length)
	}
	fc.pending = nil
}

// NewResponseTracker creates a new response tracker
func NewResponseTracker() *ResponseTracker {
	return &ResponseTracker{
		pendingCommands: make(map[byte]chan *TLVMessage),
	}
}

// SetLogger enables diagnostics for silently discarded data; nil stays silent.
func (rt *ResponseTracker) SetLogger(log *slog.Logger) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.log = log
}

// RegisterCommand registers a command expecting a response
func (rt *ResponseTracker) RegisterCommand(commandID byte) chan *TLVMessage {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	respChan := make(chan *TLVMessage, 1)

	if existing, exists := rt.pendingCommands[commandID]; exists {
		// The earlier waiter's channel closes and it sees a nil response
		if rt.log != nil {
			rt.log.Warn("Pending command clobbered by concurrent register",
				"cmd", fmt.Sprintf("0x%02X", commandID))
		}
		close(existing)
	}

	rt.pendingCommands[commandID] = respChan
	return respChan
}

// UnregisterCommand removes a command from tracking
func (rt *ResponseTracker) UnregisterCommand(commandID byte) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	if ch, exists := rt.pendingCommands[commandID]; exists {
		close(ch)
		delete(rt.pendingCommands, commandID)
	}
}

// FailPending ends every wait at once: a dead link will not answer.
func (rt *ResponseTracker) FailPending() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for id, ch := range rt.pendingCommands {
		close(ch)
		delete(rt.pendingCommands, id)
	}
}

// SetPushHandler sets the handler for unsolicited status pushes
func (rt *ResponseTracker) SetPushHandler(handler func(string, *TLVMessage)) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.pushHandler = handler
}

// RouteResponse routes a response to the appropriate waiting channel,
// or dispatches to the push handler for async notifications.
func (rt *ResponseTracker) RouteResponse(macAddress string, msg *TLVMessage) bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	if ch, exists := rt.pendingCommands[msg.CommandID]; exists {
		select {
		case ch <- msg:
			return true
		default:
			if rt.log != nil {
				rt.log.Debug("Response dropped, channel full",
					"cmd", fmt.Sprintf("0x%02X", msg.CommandID))
			}
			return false
		}
	}

	// Unsolicited push notifications have no pending command
	if (msg.CommandID == AsyncStatus || msg.CommandID == AsyncStatusWide) && rt.pushHandler != nil {
		rt.pushHandler(macAddress, msg)
		return true
	}

	return false
}
