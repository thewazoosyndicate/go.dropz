// A pre-release or an unreadable tag never counts as newer
export function isNewer(tag, current) {
  const parse = (v) => /^v?(\d+)\.(\d+)\.(\d+)$/.exec(v || '')?.slice(1).map(Number);
  const a = parse(tag);
  const b = parse(current);
  if (!a || !b) return false;
  const i = a.findIndex((n, k) => n !== b[k]);
  return i >= 0 && a[i] > b[i];
}
