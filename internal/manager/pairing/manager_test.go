package pairing

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/store"
)

type fakeBLE struct {
	connect  func() error
	released bool
	forgets  int
}

func (f *fakeBLE) AcquireSession(string, time.Duration) (func(), error) {
	return func() { f.released = true }, nil
}
func (f *fakeBLE) ConnectForPairing(string) error { return f.connect() }
func (f *fakeBLE) DisconnectQuietly(string) error { return nil }
func (f *fakeBLE) ForgetForPairing(string) error  { f.forgets++; return nil }

func pair(t *testing.T, connect func(*store.Store) error) (*model.CameraWithState, error) {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "dropz.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddOrUpdateDiscoveredCamera(&model.DiscoveredCamera{CameraState: &model.CameraWithState{
		Camera: model.Camera{ID: "cam1", Name: "GoPro 1", BLEAddress: "AA"},
	}}); err != nil {
		t.Fatal(err)
	}
	fb := &fakeBLE{connect: func() error { return connect(st) }}
	pm := NewManager(context.Background(), st, fb, slog.New(slog.DiscardHandler),
		func(_ context.Context, op func() error) error { return op() }, func() {})
	_, err = pm.PairCamera("cam1")
	if !fb.released {
		t.Error("BLE session not released")
	}
	cs, _ := st.GetCameraByID("cam1")
	if cs.Status.IsPairing {
		t.Error("camera left in pairing state")
	}
	return cs, err
}

func TestPairedOnlyWithCredentials(t *testing.T) {
	cs, err := pair(t, func(st *store.Store) error {
		return st.UpdateCameraByID("cam1", func(cs *model.CameraWithState) {
			cs.Camera.WiFiSSID, cs.Camera.WiFiPassword = "GP1", "pw"
		})
	})
	if err != nil || !cs.Status.IsPaired {
		t.Errorf("paired = %v, err = %v", cs.Status.IsPaired, err)
	}

	cs, err = pair(t, func(*store.Store) error { return nil })
	if !errors.Is(err, errNoCredentials) || cs.Status.IsPaired {
		t.Errorf("without credentials: paired = %v, err = %v", cs.Status.IsPaired, err)
	}
}

func TestPairingFailureIsReported(t *testing.T) {
	refused := errors.New("refused")
	cs, err := pair(t, func(*store.Store) error { return refused })
	if !errors.Is(err, refused) || cs.Status.IsPaired {
		t.Errorf("paired = %v, err = %v", cs.Status.IsPaired, err)
	}
}

// From the field: a HERO13 refused its stored bond, and pairing again kept
// using that bond because the computer still had it.
func TestPairingReplacesARefusedBondOnlyOnThePairingScreen(t *testing.T) {
	for name, tc := range map[string]struct {
		pairingScreen  bool
		aborts         int
		refused        bool
		forgets, tries int
		paired         bool
	}{
		"known to refuse":                {pairingScreen: true, aborts: model.BondRefusedAborts, forgets: 1, tries: 1, paired: true},
		"refuses now":                    {pairingScreen: true, refused: true, forgets: 1, tries: 2, paired: true},
		"refuses, not on pairing screen": {aborts: model.BondRefusedAborts, refused: true, tries: 1},
		"healthy":                        {pairingScreen: true, tries: 1, paired: true},
	} {
		t.Run(name, func(t *testing.T) {
			st, err := store.New(filepath.Join(t.TempDir(), "dropz.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.AddOrUpdateDiscoveredCamera(&model.DiscoveredCamera{CameraState: &model.CameraWithState{
				Camera:   model.Camera{ID: "cam1", Name: "GoPro 1", BLEAddress: "AA", WiFiSSID: "GP1", WiFiPassword: "pw"},
				Status:   model.CameraStatus{InPairingMode: tc.pairingScreen, ReadyAt: time.Now().Add(time.Minute)},
				Metadata: model.CameraMetadata{ConnectAborts: tc.aborts},
			}}); err != nil {
				t.Fatal(err)
			}
			fb, tries := &fakeBLE{}, 0
			fb.connect = func() error {
				tries++
				if tc.refused && fb.forgets == 0 {
					return ble.ErrBondRejected
				}
				return nil
			}
			_, _ = NewManager(context.Background(), st, fb, slog.New(slog.DiscardHandler),
				func(_ context.Context, op func() error) error { return op() }, func() {}).PairCamera("cam1")
			cs, _ := st.GetCameraByID("cam1")
			if fb.forgets != tc.forgets || tries != tc.tries || cs.Status.IsPaired != tc.paired {
				t.Errorf("forgets %d, tries %d, paired %v", fb.forgets, tries, cs.Status.IsPaired)
			}
			if tc.paired && cs.Status.StartingFor() > 0 {
				t.Error("a camera that just paired is ready")
			}
		})
	}
}
