package restapi

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// layoutWithStops returns a one-shift layout holding stopCount stops.
func layoutWithStops(stopCount int) *blockLayout {
	return &blockLayout{shifts: []shiftLayout{{stops: make([]blockStopMetric, stopCount)}}}
}

func layoutKey(blockID string) blockLayoutKey {
	return blockLayoutKey{blockID: blockID, serviceIDs: "weekday"}
}

func TestBlockLayoutCacheHit(t *testing.T) {
	var cache blockLayoutCache
	layout := layoutWithStops(3)
	cache.add(1, layoutKey("A"), layout)

	got, ok := cache.get(1, layoutKey("A"))

	require.True(t, ok)
	assert.Same(t, layout, got)
	assert.Equal(t, blockLayoutCacheStats{hits: 1, stopsHeld: 3}, cache.stats())
}

func TestBlockLayoutCacheMiss(t *testing.T) {
	var cache blockLayoutCache
	cache.add(1, layoutKey("A"), layoutWithStops(3))

	_, ok := cache.get(1, blockLayoutKey{blockID: "A", serviceIDs: "weekend"})

	assert.False(t, ok, "the same block on other service IDs is another layout")
	assert.Equal(t, 1, cache.stats().misses)
}

func TestBlockLayoutCacheDropsEntriesOnNewGeneration(t *testing.T) {
	var cache blockLayoutCache
	cache.add(1, layoutKey("A"), layoutWithStops(3))

	_, ok := cache.get(2, layoutKey("A"))

	assert.False(t, ok)
	assert.Zero(t, cache.stats().stopsHeld)
}

func TestBlockLayoutCacheDiscardsStaleGeneration(t *testing.T) {
	var cache blockLayoutCache
	cache.add(2, layoutKey("A"), layoutWithStops(3))

	cache.add(1, layoutKey("B"), layoutWithStops(4))
	_, staleHit := cache.get(1, layoutKey("A"))
	_, currentHit := cache.get(2, layoutKey("A"))
	_, staleStored := cache.get(2, layoutKey("B"))

	assert.False(t, staleHit, "a reader that began before the import must not see its layouts")
	assert.True(t, currentHit, "a stale reader must not drop the current generation")
	assert.False(t, staleStored, "a layout built from the retired import must not be kept")
}

func TestBlockLayoutCacheEvictsLeastRecentlyUsed(t *testing.T) {
	tests := []struct {
		name        string
		touch       string
		wantEvicted string
		wantKept    []string
	}{
		{name: "oldest first", wantEvicted: "A", wantKept: []string{"B", "C"}},
		{name: "get refreshes", touch: "A", wantEvicted: "B", wantKept: []string{"A", "C"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := blockLayoutCache{maxStops: 100}
			cache.add(1, layoutKey("A"), layoutWithStops(40))
			cache.add(1, layoutKey("B"), layoutWithStops(40))
			if tt.touch != "" {
				cache.get(1, layoutKey(tt.touch))
			}

			cache.add(1, layoutKey("C"), layoutWithStops(40))

			_, ok := cache.get(1, layoutKey(tt.wantEvicted))
			assert.False(t, ok)
			for _, blockID := range tt.wantKept {
				_, ok := cache.get(1, layoutKey(blockID))
				assert.True(t, ok, blockID)
			}
			assert.Equal(t, 80, cache.stats().stopsHeld)
		})
	}
}

func TestBlockLayoutCacheKeepsOversizedLayoutAlone(t *testing.T) {
	cache := blockLayoutCache{maxStops: 100}
	cache.add(1, layoutKey("A"), layoutWithStops(10))

	cache.add(1, layoutKey("B"), layoutWithStops(150))

	_, ok := cache.get(1, layoutKey("B"))
	assert.True(t, ok)
	_, ok = cache.get(1, layoutKey("A"))
	assert.False(t, ok)
	assert.Equal(t, 150, cache.stats().stopsHeld)
}

func TestBlockLayoutCacheReplacesSameKey(t *testing.T) {
	var cache blockLayoutCache
	cache.add(1, layoutKey("A"), layoutWithStops(3))
	replacement := layoutWithStops(5)

	cache.add(1, layoutKey("A"), replacement)

	got, ok := cache.get(1, layoutKey("A"))
	require.True(t, ok)
	assert.Same(t, replacement, got)
	assert.Equal(t, 5, cache.stats().stopsHeld)
}

func TestBlockLayoutCacheReset(t *testing.T) {
	var cache blockLayoutCache
	cache.add(1, layoutKey("A"), layoutWithStops(3))

	cache.reset()

	_, ok := cache.get(1, layoutKey("A"))
	assert.False(t, ok)
	assert.Equal(t, blockLayoutCacheStats{misses: 1}, cache.stats())
}

func TestBlockLayoutCacheConcurrentUse(t *testing.T) {
	cache := blockLayoutCache{maxStops: 50}
	const workers, blocks = 32, 20
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := range blocks {
				key := layoutKey(fmt.Sprint((worker + i) % blocks))
				if _, ok := cache.get(1, key); !ok {
					cache.add(1, key, layoutWithStops(5))
				}
			}
		})
	}
	wg.Wait()

	stats := cache.stats()
	assert.Equal(t, workers*blocks, stats.hits+stats.misses)
	assert.LessOrEqual(t, stats.stopsHeld, 50)
}
