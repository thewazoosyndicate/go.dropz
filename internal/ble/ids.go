package ble

import (
	"encoding/binary"
	"fmt"
)

// idQuery is one query with its 1-byte and 2-byte ID forms.
type idQuery struct{ narrow, wide byte }

var (
	queryGetSettings     = idQuery{0x12, 0x15}
	queryGetStatus       = idQuery{0x13, 0x16}
	queryRegisterStatus  = idQuery{0x53, 0x56}
	queryGetCapabilities = idQuery{0x32, 0x32} // the spec has no 2-byte form
)

// Marks a setting write whose ID follows in 2 bytes
const wideSettingMarker = 0xFF

type tlvEntry struct {
	id    uint16
	value []byte
}

// parseTLV reads [ID][Length][Value...] triplets, in order and with repeats:
// a capability response holds one triplet per supported option.
func parseTLV(data []byte, wide bool) []tlvEntry {
	idSize := 1
	if wide {
		idSize = 2
	}
	var entries []tlvEntry
	for len(data) > idSize {
		id := uint16(data[0])
		if wide {
			id = binary.BigEndian.Uint16(data)
		}
		length := int(data[idSize])
		data = data[idSize+1:]
		if length > len(data) {
			break
		}
		entries = append(entries, tlvEntry{id, append([]byte(nil), data[:length]...)})
		data = data[length:]
	}
	return entries
}

func encodeIDs(ids []uint16, wide bool) []byte {
	var out []byte
	for _, id := range ids {
		if wide {
			out = binary.BigEndian.AppendUint16(out, id)
		} else if id <= 0xFF {
			out = append(out, byte(id))
		}
	}
	return out
}

// queryIDs runs q for the given IDs; none means all of them.
func (m *Manager) queryIDs(macAddress string, q idQuery, ids []uint16) ([]tlvEntry, error) {
	c := m.getConn(macAddress)
	if c == nil {
		return nil, fmt.Errorf("device not connected")
	}
	query, wide := q.narrow, false
	if c.wideIDs.Load() && q.wide != q.narrow {
		query, wide = q.wide, true
	}
	payload := encodeIDs(ids, wide)
	if len(ids) > 0 && len(payload) == 0 {
		return nil, fmt.Errorf("query 0x%02X cannot carry these IDs", query)
	}
	resp, err := m.sendQuery(macAddress, query, payload)
	if err != nil {
		return nil, err
	}
	entries := parseTLV(resp.Data, wide)
	// One unknown ID can fail the status while the others are answered
	if resp.Status != 0 && len(entries) == 0 {
		return nil, fmt.Errorf("query 0x%02X failed: status=0x%02X", query, resp.Status)
	}
	return entries, nil
}

func (m *Manager) queryStatuses(macAddress string, q idQuery, statusIDs []byte) (map[byte][]byte, error) {
	ids := make([]uint16, len(statusIDs))
	for i, id := range statusIDs {
		ids[i] = uint16(id)
	}
	entries, err := m.queryIDs(macAddress, q, ids)
	if err != nil {
		return nil, err
	}
	return statusMap(entries), nil
}

// statusMap keys by byte: every status in the spec fits, on all models.
func statusMap(entries []tlvEntry) map[byte][]byte {
	statuses := make(map[byte][]byte, len(entries))
	for _, e := range entries {
		if e.id <= 0xFF {
			statuses[byte(e.id)] = e.value
		}
	}
	return statuses
}

// writeSetting sends one setting value and returns the camera's status.
func (m *Manager) writeSetting(macAddress string, id uint16, value []byte) (byte, error) {
	c := m.getConn(macAddress)
	if c == nil {
		return 0, fmt.Errorf("device not connected")
	}
	params := append([]byte{byte(len(value))}, value...)
	if !c.wideIDs.Load() {
		if id > 0xFF {
			return 0, fmt.Errorf("setting %d needs a camera with 2-byte IDs", id)
		}
		resp, err := m.sendSetting(macAddress, byte(id), params)
		return resp.Status, err
	}
	resp, err := m.sendSetting(macAddress, wideSettingMarker, append(binary.BigEndian.AppendUint16(nil, id), params...))
	return wideSettingStatus(id, resp), err
}

// wideSettingStatus accepts both readings of the spec, which does not say
// whether a 2-byte answer repeats the ID before its status.
func wideSettingStatus(id uint16, resp Response) byte {
	if len(resp.Data) >= 2 && resp.Status == byte(id>>8) && resp.Data[0] == byte(id) {
		return resp.Data[1]
	}
	return resp.Status
}
