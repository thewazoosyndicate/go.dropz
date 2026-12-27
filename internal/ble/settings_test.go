package ble

import (
	"reflect"
	"testing"
)

func TestParseTLV(t *testing.T) {
	// One triplet per option in a capability answer: repeats and order matter
	narrow := []byte{2, 1, 9, 2, 1, 12, 3, 1, 0, 4, 9, 1}
	want := []tlvEntry{{2, []byte{9}}, {2, []byte{12}}, {3, []byte{0}}}
	if got := parseTLV(narrow, false); !reflect.DeepEqual(got, want) {
		t.Errorf("narrow = %v, want %v without the cut-off entry", got, want)
	}
	wide := []byte{0, 2, 1, 9, 1, 0, 1, 7}
	want = []tlvEntry{{2, []byte{9}}, {256, []byte{7}}}
	if got := parseTLV(wide, true); !reflect.DeepEqual(got, want) {
		t.Errorf("wide = %v, want %v", got, want)
	}
}

func TestEncodeIDs(t *testing.T) {
	ids := []uint16{2, 256}
	if got := encodeIDs(ids, false); !reflect.DeepEqual(got, []byte{2}) {
		t.Errorf("narrow = %v, want IDs that fit only", got)
	}
	if got := encodeIDs(ids, true); !reflect.DeepEqual(got, []byte{0, 2, 1, 0}) {
		t.Errorf("wide = %v", got)
	}
}

func TestWideSettingStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp Response
		want byte
	}{
		{"status only", Response{Status: 2}, 2},
		{"id then status", Response{Status: 1, Data: []byte{0, 2}}, 2},
	} {
		if got := wideSettingStatus(256, tc.resp); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestSettingValueRoundTrip(t *testing.T) {
	if v, ok := settingBytesToInt64([]byte{0x01, 0x02}); !ok || v != 0x0102 {
		t.Errorf("decode = %d, %v", v, ok)
	}
	if _, ok := settingBytesToInt64(nil); ok {
		t.Error("empty value must not decode")
	}

	// setting 2 (Video Resolution) is int8ub
	if got := settingInt64ToBytes(2, 9); !reflect.DeepEqual(got, []byte{9}) {
		t.Errorf("int8ub encode = %v", got)
	}
	// setting 30 (Photo Timelapse Rate) is int64ub
	got := settingInt64ToBytes(30, 3600)
	if len(got) != 8 {
		t.Fatalf("int64ub length = %d", len(got))
	}
	if v, _ := settingBytesToInt64(got); v != 3600 {
		t.Errorf("int64ub round trip = %d", v)
	}
	// unknown setting defaults to 1 byte
	if got := settingInt64ToBytes(200, 5); !reflect.DeepEqual(got, []byte{5}) {
		t.Errorf("unknown encode = %v", got)
	}
}

func TestSettingDefsTable(t *testing.T) {
	res, ok := SettingDefs[2]
	if !ok || res.Name != "Video Resolution" {
		t.Fatalf("setting 2 = %+v", res)
	}
	if res.Options[9] != "1080" {
		t.Errorf("option 9 = %q, want 1080", res.Options[9])
	}
	for id, def := range SettingDefs {
		if def.Format != "int8ub" && def.Format != "int64ub" {
			t.Errorf("setting %d has unexpected format %q", id, def.Format)
		}
	}
}
