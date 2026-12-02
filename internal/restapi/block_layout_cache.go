package restapi

import (
	"container/list"
	"slices"
	"strings"
	"sync"
)

// defaultBlockLayoutStopBudget is how many block stops the layout cache holds
// when its budget is not set. Every block running on a Puget Sound weekday
// lays out to about 700k stops, at roughly 200 bytes of live heap each, so
// this budget keeps a whole day of a large feed for about 200 MB at most.
const defaultBlockLayoutStopBudget = 1_000_000

// blockLayoutKey identifies a block's layout: the block and which of its
// service IDs are active. Every date with the same active service IDs runs the
// same trips of the block, so they share one layout.
type blockLayoutKey struct {
	blockID    string
	serviceIDs string // sorted and joined
}

// blockLayoutKeySeparator joins service IDs; GTFS IDs are printable text.
const blockLayoutKeySeparator = "\x1f"

func newBlockLayoutKey(blockID string, serviceIDs []string) blockLayoutKey {
	slices.Sort(serviceIDs)
	return blockLayoutKey{
		blockID:    blockID,
		serviceIDs: strings.Join(slices.Compact(serviceIDs), blockLayoutKeySeparator),
	}
}

// blockLayoutCache keeps the most recently used block layouts of the current
// import, up to a total number of stops. The budget counts stops rather than
// blocks, because block sizes vary by orders of magnitude between feeds. A
// zero blockLayoutCache is ready to use.
//
// Cached layouts are shared by every request and must never be written.
type blockLayoutCache struct {
	mu         sync.Mutex
	maxStops   int // 0 means defaultBlockLayoutStopBudget
	generation uint64
	order      *list.List // front is most recently used
	entries    map[blockLayoutKey]*list.Element
	stopsHeld  int
	hits       int
	misses     int
}

// blockLayoutCacheStats counts a cache's lookups and the stops it holds.
type blockLayoutCacheStats struct {
	hits      int
	misses    int
	stopsHeld int
}

type cachedBlockLayout struct {
	key    blockLayoutKey
	layout *blockLayout
	stops  int
}

// get returns the layout cached for key, read at importGeneration.
func (c *blockLayoutCache) get(importGeneration uint64, key blockLayoutKey) (*blockLayout, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isCurrentLocked(importGeneration) {
		c.misses++
		return nil, false
	}
	element, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, false
	}
	c.hits++
	c.order.MoveToFront(element)
	return element.Value.(cachedBlockLayout).layout, true
}

// add stores a layout built from importGeneration's rows and evicts the least
// recently used layouts until the total fits the budget. A layout built from
// a retired import is dropped. A layout larger than the whole budget is kept
// on its own.
func (c *blockLayoutCache) add(importGeneration uint64, key blockLayoutKey, layout *blockLayout) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isCurrentLocked(importGeneration) {
		return
	}
	entry := cachedBlockLayout{key: key, layout: layout, stops: layout.stopCount()}
	if element, ok := c.entries[key]; ok {
		c.stopsHeld -= element.Value.(cachedBlockLayout).stops
		element.Value = entry
		c.order.MoveToFront(element)
	} else {
		c.entries[key] = c.order.PushFront(entry)
	}
	c.stopsHeld += entry.stops
	c.evictOverBudgetLocked()
}

// isCurrentLocked reports whether importGeneration is the cache's generation.
// A newer one retires every cached layout; an older one comes from a request
// that began before the last import and must neither read nor store layouts.
func (c *blockLayoutCache) isCurrentLocked(importGeneration uint64) bool {
	isFirstUse := c.entries == nil
	if !isFirstUse && importGeneration < c.generation {
		return false
	}
	if isFirstUse || importGeneration > c.generation {
		c.clearLocked()
		c.generation = importGeneration
	}
	return true
}

func (c *blockLayoutCache) evictOverBudgetLocked() {
	maxStops := c.maxStops
	if maxStops == 0 {
		maxStops = defaultBlockLayoutStopBudget
	}
	for c.stopsHeld > maxStops && c.order.Len() > 1 {
		oldest := c.order.Remove(c.order.Back()).(cachedBlockLayout)
		delete(c.entries, oldest.key)
		c.stopsHeld -= oldest.stops
	}
}

func (c *blockLayoutCache) clearLocked() {
	c.order = list.New()
	c.entries = map[blockLayoutKey]*list.Element{}
	c.stopsHeld = 0
}

// reset empties the cache and its counts, for tests that count queries.
func (c *blockLayoutCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearLocked()
	c.generation = 0
	c.hits = 0
	c.misses = 0
}

// stats returns the lookup counts so far and the stops held.
func (c *blockLayoutCache) stats() blockLayoutCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return blockLayoutCacheStats{hits: c.hits, misses: c.misses, stopsHeld: c.stopsHeld}
}
