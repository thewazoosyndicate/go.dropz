<script>
  // Grouped grid shared by the library and the camera catalog.
  import MediaCard from './MediaCard.svelte';
  import { groupItems } from '../lib/media.js';

  let {
    items = [],          // already filtered and sorted
    sortBy = 'date',
    jumps = undefined,   // from numberJumps, for sortBy 'jump'
    newKeys = new Set(), // item keys to badge as new
    selectedKeys = new Set(),
    pendingKey = null,   // item whose preview is being fetched
    onToggle,
    onPlay,
    emptyText = 'Nothing matches this filter.',
  } = $props();

  // Cards are added while scrolling: thousands at once take seconds
  const PAGE = 200;
  let limit = $state(PAGE);

  let groups = $derived(groupItems(items, sortBy, jumps));
  let rendered = $derived.by(() => {
    const out = [];
    let left = limit;
    for (const g of groups) {
      if (left <= 0) break;
      out.push(g.items.length > left ? { ...g, items: g.items.slice(0, left) } : g);
      left -= g.items.length;
    }
    return out;
  });

  function moreWhenVisible(node) {
    const observer = new IntersectionObserver(
      (entries) => { if (entries.some(e => e.isIntersecting)) limit += PAGE; },
      { rootMargin: '600px' });
    observer.observe(node);
    return () => observer.disconnect();
  }
</script>

{#if items.length === 0}
  <div class="empty-state"><p>{emptyText}</p></div>
{:else}
  <div class="groups">
    {#each rendered as group (group.key)}
      <div class="group">
        {#if group.label}
          <div class="group-head">
            <span class="group-label">{group.label}</span>
            <span class="group-meta">{group.meta}</span>
          </div>
        {/if}
        <div class="media-grid">
          {#each group.items as item (item.key)}
            <MediaCard {item} isNew={newKeys.has(item.key)} selected={selectedKeys.has(item.key)}
                       pending={pendingKey === item.key} {onToggle} {onPlay} />
          {/each}
        </div>
      </div>
    {/each}
    <!-- Keyed: an observer only reports changes, and the end can stay in view -->
    {#key limit}
      {#if limit < items.length}<div {@attach moreWhenVisible}></div>{/if}
    {/key}
  </div>
{/if}

<style>
  .groups { display: flex; flex-direction: column; gap: 14px; }
  .group { display: flex; flex-direction: column; gap: 8px; }
  .group-head { display: flex; align-items: baseline; gap: 10px; }
  .group-label { font-size: 0.85rem; font-weight: 600; }
  .group-meta { font-size: 0.75rem; color: var(--text-muted); }

  .media-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
    gap: 10px;
  }

  .empty-state {
    display: flex;
    align-items: center;
    justify-content: center;
    min-height: 120px;
    color: var(--text-muted);
    text-align: center;
  }
</style>
