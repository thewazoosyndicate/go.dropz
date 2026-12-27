// Device stores: discovered and managed cameras by camera ID. Not by BLE
// address, which macOS rotates.
let discoveredDevices = $state({});
let managedDevices = $state({});
let allDevices = $derived({ ...discoveredDevices, ...managedDevices });
let pairingInProgress = $state({});

export function getDiscoveredDevices() { return discoveredDevices; }
export function getManagedDevices() { return managedDevices; }
export function getAllDevices() { return allDevices; }
export function getPairingInProgress() { return pairingInProgress; }

// Cameras in range that are not managed yet: what "nearby" means to the user
export function getNearbyCount() {
  return Object.values(discoveredDevices).filter(d => d.isReachable).length;
}

// The user's name first; the SSID is the stable factory identity
// ("GoPro 7115"), the advertised name a last resort.
export function displayName(device) {
  if (!device) return 'Camera';
  if (device.alias?.trim()) return device.alias.trim();
  if (device.wifiSsid?.trim()) return device.wifiSsid.substring(0, 12);
  return device.name || 'Unknown GoPro';
}

// The factory identity, shown under an alias so the camera stays
// recognisable on its own screen
export function factoryName(device) {
  if (!device) return '';
  if (device.wifiSsid?.trim()) return device.wifiSsid.substring(0, 12);
  return device.name || '';
}

export function findDeviceById(id) {
  return allDevices[id] || null;
}

function inManagedPool(device) {
  // Mirrors the backend. Reachability must not decide membership: a managed
  // camera that is asleep stays on its card as "unreachable".
  return device.isPaired && device.isManaged;
}

// A stream snapshot is the whole pool: a camera missing from it left.
export function setPool(managed, devices) {
  const pool = Object.fromEntries(devices.map(d => [d.id, d]));
  if (managed) {
    managedDevices = pool;
    for (const id in pool) delete discoveredDevices[id];
  } else {
    discoveredDevices = pool;
    for (const id in pool) delete managedDevices[id];
  }
}

// One camera, from an action's response; the next snapshot confirms it.
export function updateDevice(device) {
  if (!device?.id) return;
  const [to, from] = inManagedPool(device) ? [managedDevices, discoveredDevices] : [discoveredDevices, managedDevices];
  to[device.id] = device;
  delete from[device.id];
}

export function setPairingInProgress(id, value) {
  if (value) pairingInProgress[id] = true;
  else delete pairingInProgress[id];
}
