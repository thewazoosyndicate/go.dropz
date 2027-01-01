package ble

import (
	"fmt"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// Model IDs from the OpenGoPro camera table (references.json), only those
// treated differently somewhere.
const (
	modelHero9       = 55
	modelHero10      = 57
	modelMax2        = 64
	modelHero13      = 65
	modelMission1Pro = 69
	modelLitHero     = 70
	modelMission1    = 71
)

// narrowModels only know 1-byte setting and status IDs and have no
// capabilities query, so asking them would cost a full response timeout.
var narrowModels = map[int]bool{55: true, 57: true, 58: true, 60: true, 62: true, 64: true, 65: true, 70: true}

// SleepNeedsReconnect reports cameras that ignore Sleep on the first
// connection after idle and obey it on the second. Seen on HERO13 and MAX 2;
// later models are assumed alike, since a needless reconnect is harmless.
// 0 is a camera whose model is not known yet.
func SleepNeedsReconnect(modelID int) bool {
	return modelID != modelLitHero && (modelID == 0 || modelID >= modelMax2)
}

// BondSettleTime is how long a camera that just booted must be left alone.
// A HERO13 that knows many devices loads its pairings for about 2.5 minutes.
// A connect before that fails, and so does every later one until it reboots.
func BondSettleTime(modelID int) time.Duration {
	if modelID == modelHero13 {
		return 3 * time.Minute
	}
	return 0
}

func hasSleepCommand(modelID int) bool { return modelID != modelLitHero }

// hasLocalDateTime: HERO9 and HERO10 only take a time without a timezone.
func hasLocalDateTime(modelID int) bool { return modelID != modelHero9 && modelID != modelHero10 }

const (
	featureQuery          = 0xF5
	actionGetCapabilities = 0x6C
)

// detectIDWidth settles whether this camera needs 2-byte IDs.
func (m *Manager) detectIDWidth(macAddress string) {
	c := m.getConn(macAddress)
	if c == nil {
		return
	}
	model := int(c.model.Load())
	if model == 0 || narrowModels[model] {
		return
	}
	wide, err := m.supports2ByteIDs(macAddress)
	if err != nil {
		// The Mission family does not list the 1-byte queries at all
		wide = model == modelMission1 || model == modelMission1Pro
		m.log.Debug("Camera capabilities unknown", "ble_addr", macAddress, "model", model, "assume_wide", wide, "err", err)
	}
	c.wideIDs.Store(wide)
}

func (m *Manager) supports2ByteIDs(macAddress string) (bool, error) {
	resp, err := m.sendProtobufCommand(macAddress, CharQuery, featureQuery, actionGetCapabilities, nil)
	if err != nil {
		return false, err
	}
	return parseCapabilities(resp)
}

// parseCapabilities reads protocol.supports_2byte_ids out of a
// ResponseGetCameraCapabilities.
func parseCapabilities(data []byte) (bool, error) {
	if result, ok := protoVarint(data, 1); !ok || result != protoResultSuccess {
		return false, fmt.Errorf("capabilities request refused: response %x", data)
	}
	protocol, _ := protoBytes(data, 3)
	wide, _ := protoVarint(protocol, 1)
	return wide != 0, nil
}

func protoVarint(data []byte, field protowire.Number) (uint64, bool) {
	raw, ok := protoField(data, field, protowire.VarintType)
	if !ok {
		return 0, false
	}
	v, n := protowire.ConsumeVarint(raw)
	return v, n > 0
}

func protoBytes(data []byte, field protowire.Number) ([]byte, bool) {
	raw, ok := protoField(data, field, protowire.BytesType)
	if !ok {
		return nil, false
	}
	v, n := protowire.ConsumeBytes(raw)
	return v, n > 0
}

func protoField(data []byte, field protowire.Number, typ protowire.Type) ([]byte, bool) {
	for len(data) > 0 {
		num, t, n := protowire.ConsumeTag(data)
		if n < 0 {
			return nil, false
		}
		data = data[n:]
		size := protowire.ConsumeFieldValue(num, t, data)
		if size < 0 {
			return nil, false
		}
		if num == field && t == typ {
			return data[:size], true
		}
		data = data[size:]
	}
	return nil, false
}
