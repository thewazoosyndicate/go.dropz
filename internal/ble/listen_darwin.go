package ble

// CoreBluetooth has no such option here; rescanEvery does it.
func hearStillCameras() (func(), error) { return func() {}, nil }

func endDiscovery() {}
