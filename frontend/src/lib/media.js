// One item shape for the library and the camera catalog, so both views
// share the same card, grid, sort, and grouping.
import { formatBytes, formatClock, formatDayLabel, dayKey, plural } from './format.js';

export function fromLibraryVideo(v, cameraName) {
  return {
    key: v.id,
    name: v.name,
    sizeBytes: v.sizeBytes,
    createdAt: v.createdAt,
    thumbnailPath: v.thumbnailPath,
    previewPath: v.previewPath,
    localPath: v.path,
    cameraPath: '',
    isImage: !!v.mimeType?.startsWith('image/'),
    downloaded: true,
    canPreview: !!v.mimeType?.startsWith('video/'),
    cameraId: v.cameraId,
    cameraName,
  };
}

export function fromCatalogItem(i, cameraId, cameraName) {
  return {
    key: i.cameraPath,
    name: i.name,
    sizeBytes: i.sizeBytes,
    createdAt: i.createdAt,
    thumbnailPath: i.thumbnailPath,
    previewPath: i.previewPath,
    localPath: i.localPath,
    cameraPath: i.cameraPath,
    isImage: /\.(jpg|gpr|36p)$/i.test(i.name),
    downloaded: i.downloaded,
    // Only these carry an LRV proxy on the card
    canPreview: /^(G[XH].*\.MP4|GS.*\.360)$/i.test(i.name),
    cameraId,
    cameraName,
  };
}

export function filterKind(items, kind) {
  if (kind === 'video') return items.filter(i => !i.isImage);
  if (kind === 'photo') return items.filter(i => i.isImage);
  return items;
}

export function sortItems(items, sortBy, asc) {
  const list = [...items];
  const dir = asc ? 1 : -1;
  list.sort((a, b) => {
    if (sortBy === 'name') return dir * a.name.localeCompare(b.name);
    if (sortBy === 'size') return dir * (a.sizeBytes - b.sizeBytes);
    return dir * ((a.createdAt?.getTime() || 0) - (b.createdAt?.getTime() || 0));
  });
  return list;
}

// Longer than the pause between two clips of one flight, shorter than
// landing, packing and boarding again.
const JUMP_GAP_MS = 20 * 60 * 1000;

// Takes the whole library: numbering only the shown files would change a
// jump's number with every filter.
export function numberJumps(items) {
  const jumps = new Map();
  let jump = null;
  let previous = null;
  for (const item of sortItems(items.filter(i => i.createdAt), 'date', true)) {
    const time = item.createdAt;
    if (!jump || time - previous > JUMP_GAP_MS) {
      const sameDay = jump && dayKey(jump.start) === dayKey(time);
      jump = { start: time, number: sameDay ? jump.number + 1 : 1 };
    }
    previous = time;
    jumps.set(item.key, jump);
  }
  return jumps;
}

function groupKey(item, jump) {
  return jump ? `jump-${jump.start.getTime()}` : dayKey(item.createdAt);
}

function groupLabel(item, jump) {
  if (!jump) return formatDayLabel(item.createdAt) || 'No date';
  return `${formatDayLabel(jump.start)} · Jump ${jump.number} · ${formatClock(jump.start)}`;
}

// Groups only make sense in time order; other sorts stay flat.
// The header names the camera when every file in the group came from one.
export function groupItems(sorted, sortBy, jumps = new Map()) {
  if (sortBy !== 'date' && sortBy !== 'jump') return [{ key: 'flat', label: '', meta: '', items: sorted }];
  const out = [];
  const byKey = new Map();
  for (const item of sorted) {
    const jump = sortBy === 'jump' ? jumps.get(item.key) : null;
    const key = groupKey(item, jump);
    let g = byKey.get(key);
    if (!g) {
      g = { key, label: groupLabel(item, jump), items: [] };
      byKey.set(key, g);
      out.push(g);
    }
    g.items.push(item);
  }
  for (const g of out) {
    if (sortBy === 'jump') {
      g.items.sort((a, b) => a.cameraName.localeCompare(b.cameraName) || a.createdAt - b.createdAt);
    }
    const bytes = g.items.reduce((n, i) => n + (i.sizeBytes || 0), 0);
    const cams = new Set(g.items.map(i => i.cameraName));
    const from = cams.size === 1 && g.items[0].cameraName ? `from ${g.items[0].cameraName}`
      : sortBy === 'jump' ? plural(cams.size, 'camera') : '';
    g.meta = [plural(g.items.length, 'file'), formatBytes(bytes), from].filter(Boolean).join(' · ');
  }
  return out;
}
