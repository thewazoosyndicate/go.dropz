// Package power keeps the computer from suspending. The screen may turn off:
// Electron's powerSaveBlocker also kept it lit on Wayland.
package power

type Blocker struct {
	release func()
}

// Set reports whether the state changed.
func (b *Blocker) Set(wanted bool) (bool, error) {
	if wanted == (b.release != nil) {
		return false, nil
	}
	if !wanted {
		b.release()
		b.release = nil
		return true, nil
	}
	release, err := inhibit("Waiting for cameras and downloading clips")
	if err != nil {
		return false, err
	}
	b.release = release
	return true, nil
}
