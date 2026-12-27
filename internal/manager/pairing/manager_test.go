package pairing

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/store"
)

type fakeBLE struct {
	connect  func() error
	released bool
}

func (f *fakeBLE) AcquireSession(string, time.Duration) (func(), error) {
	return func() { f.released = true }, nil
}
func (f *fakeBLE) ConnectForPairing(string) error { return f.connect() }
func (f *fakeBLE) DisconnectQuietly(string) error { return nil }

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
