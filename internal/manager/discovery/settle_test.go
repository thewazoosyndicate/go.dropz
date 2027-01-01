package discovery

import (
	"testing"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/model"
)

func TestHero13IsLeftAloneAfterItStarts(t *testing.T) {
	for name, tc := range map[string]struct {
		model        int
		away, booted bool
		waits        bool
	}{
		"HERO13 back":     {model: 65, away: true, waits: true},
		"HERO13 restarts": {model: 65, booted: true, waits: true},
		"HERO13 stays":    {model: 65},
		"HERO11 back":     {model: 58, away: true},
	} {
		t.Run(name, func(t *testing.T) {
			p, st := newTestProcessor(t)
			dev := ble.Device{Name: "GoPro 0711", BLEAddress: "aa", ModelID: tc.model}
			p.processDevice(dev)
			id := st.GetAllCameras()[0].Camera.ID
			_ = st.UpdateCameraByID(id, func(cs *model.CameraWithState) {
				cs.Status.IsPaired, cs.Status.IsReachable = true, !tc.away
			})
			dev.Booted = tc.booted
			p.processDevice(dev)
			cs, _ := st.GetCameraByID(id)
			if wait := cs.Status.StartingFor(); (wait > 2*time.Minute) != tc.waits {
				t.Errorf("waits %v", wait)
			}
		})
	}
}
