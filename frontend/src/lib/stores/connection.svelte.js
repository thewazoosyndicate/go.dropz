// Connection state store
let serviceRunning = $state(false);
let streamStatus = $state({});
let bluetoothProblem = $state('');
let backendProblem = $state('');

export function getServiceRunning() { return serviceRunning; }
export function setServiceRunning(value) { serviceRunning = value; }

export function getBluetoothProblem() { return bluetoothProblem; }
export function setBluetoothProblem(text) { bluetoothProblem = text; }

export function getBackendProblem() { return backendProblem; }
export function setBackendProblem(text) { backendProblem = text; }

export function setStreamStatus(key, status) {
  streamStatus = { ...streamStatus, [key]: status };
}

export function isAnyReconnecting() {
  return Object.values(streamStatus).some(s => s === 'reconnecting');
}
