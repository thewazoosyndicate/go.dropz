let videos = $state([]);
let totalCount = $state(0);
let loading = $state(false);
let loadError = $state('');

export function getVideos() { return videos; }
export function getTotalCount() { return totalCount; }
export function getLoading() { return loading; }

export function setVideos(list, total) {
  videos = list;
  totalCount = total;
  loadError = '';
}

export function getVideosError() { return loadError; }
export function setVideosError(text) {
  videos = [];
  totalCount = 0;
  loadError = text;
}

export function setLoading(val) {
  loading = val;
}
