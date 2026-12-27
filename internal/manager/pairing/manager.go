package pairing

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/store"
)

const pairingTimeout = 30 * time.Second

// bleClient is what pairing needs from ble.Manager; an interface so tests run
// without a radio.
type bleClient interface {
	AcquireSession(macAddress string, timeout time.Duration) (func(), error)
	ConnectForPairing(macAddress string) error
	DisconnectQuietly(macAddress string) error
}

type Manager struct {
	db           *store.Store
	ble          bleClient
	log          *slog.Logger
	ctx          context.Context
	bleOperation ble.Operation
	notifier     func()
}

func NewManager(ctx context.Context, db *store.Store, bleManager bleClient, log *slog.Logger, bleOperation ble.Operation, notifier func()) *Manager {
	return &Manager{
		db:           db,
		ble:          bleManager,
		log:          log.With("component", "pairing"),
		ctx:          ctx,
		bleOperation: bleOperation,
		notifier:     notifier,
	}
}

// PairCamera pairs with a GoPro camera using BLE
func (pm *Manager) PairCamera(cameraID string) (*model.ManagedCamera, error) {
	cs, found := pm.db.GetCameraByID(cameraID)
	if !found {
		return nil, fmt.Errorf("%w: %s", model.ErrCameraNotFound, cameraID)
	}
	bleAddress := cs.Camera.BLEAddress
	name := cs.Camera.Name

	pm.log.Info("Pairing started", cs.LogAttrs()...)

	_ = pm.db.UpdateCameraPairingStatusByID(cameraID, true)
	pm.notifier()

	ctx, cancel := context.WithTimeout(pm.ctx, pairingTimeout)
	defer cancel()

	release, sessionErr := pm.ble.AcquireSession(bleAddress, 15*time.Second)
	if sessionErr != nil {
		_ = pm.db.UpdateCameraPairingStatusByID(cameraID, false)
		pm.notifier()
		return nil, sessionErr
	}
	defer release()

	var verifiedPairingState bool

	bleErr := pm.bleOperation(ctx, func() error {
		if err := pm.ble.ConnectForPairing(bleAddress); err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}

		// Verify pairing succeeded by checking if WiFi credentials were read.
		// ConnectForPairing reads them after D-Bus bonding and the metadata
		// callback persists them to the database.
		cam, exists := pm.db.GetCameraByID(cameraID)
		isPaired := exists && cam.Camera.WiFiSSID != "" && cam.Camera.WiFiPassword != ""

		if !isPaired {
			// A bond without credentials cannot sync; user must retry
			pm.log.Warn("Pairing completed but WiFi credentials not received", "camera", name)
		}

		// Only record paired when credentials were actually read; a bond
		// without credentials can't sync and should be retried by the user.
		_ = pm.db.SetCameraPairedByID(cameraID, isPaired)
		pm.notifier()
		verifiedPairingState = isPaired

		if err := pm.ble.DisconnectQuietly(bleAddress); err != nil {
			pm.log.Warn("Failed to disconnect after pairing", "camera", name, "err", err)
		}

		return nil
	})

	if bleErr != nil {
		// Returned wrapped; callers own the failure log
		_ = pm.db.UpdateCameraPairingStatusByID(cameraID, false)
		_ = pm.db.SetCameraPairedByID(cameraID, false)
		pm.notifier()
		return nil, fmt.Errorf("failed in BLE pairing operation: %w", bleErr)
	}

	_ = pm.db.UpdateCameraPairingStatusByID(cameraID, false)
	pm.notifier()

	managedCamera, _ := pm.db.GetManagedCameraByID(cameraID)
	if managedCamera == nil {
		if cs, ok := pm.db.GetCameraByID(cameraID); ok {
			managedCamera = &model.ManagedCamera{CameraState: cs}
		}
	}

	pm.log.Info("Pairing completed", append(cs.LogAttrs(), "paired", verifiedPairingState)...)
	return managedCamera, nil
}
