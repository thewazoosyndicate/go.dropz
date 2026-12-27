import { isNewer } from '../version.js';

const LATEST = 'https://api.github.com/repos/thewazoosyndicate/go.dropz/releases/latest';
const DAY = 24 * 3600 * 1000;
// On a camera's WiFi there is no internet: a failed check is normal
const RETRY = 30 * 60 * 1000;

const path = window.require('path');
const { version: current } = window.require(path.join(window.__appRoot, 'package.json'));

let enabled = $state(loadEnabled());
let latest = $state('');
let timer = null;

export function getCurrentVersion() { return current; }
export function getUpdateCheckEnabled() { return enabled; }
export function getNewVersion() {
  return enabled && isNewer(latest, current) ? latest.replace(/^v/, '') : '';
}

function loadEnabled() {
  try { return localStorage.getItem('checkForUpdates') !== 'false'; } catch (_) { return true; }
}

export function setUpdateCheckEnabled(value) {
  enabled = value;
  try { localStorage.setItem('checkForUpdates', String(value)); } catch (_) {}
  startUpdateChecks();
}

export function startUpdateChecks() {
  clearTimeout(timer);
  if (enabled) check();
}

async function check() {
  let next = DAY;
  try {
    const response = await fetch(LATEST, { signal: AbortSignal.timeout(15000) });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    latest = (await response.json()).tag_name || '';
  } catch (_) {
    next = RETRY;
  }
  clearTimeout(timer);
  if (enabled) timer = setTimeout(check, next);
}
