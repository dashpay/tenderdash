package mempool

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/types"
)

func committedKey(i int) types.TxKey { return types.Tx(fmt.Sprintf("tx-%d", i)).Key() }

func TestCommittedTxCacheBound(t *testing.T) {
	const size = 3
	cache := newCommittedTxCache(size)

	for h := 1; h <= 10; h++ {
		cache.Add(committedKey(h), int64(h))
		assert.LessOrEqual(t, len(cache.heights), size)

		// The newest entries stay; the oldest heights go first.
		for i := 1; i <= h; i++ {
			height, ok := cache.Height(committedKey(i))
			if i > h-size {
				require.True(t, ok, "tx %d after commit %d", i, h)
				assert.Equal(t, int64(i), height)
			} else {
				assert.False(t, ok, "tx %d after commit %d", i, h)
			}
		}
	}
}

// A transaction committed again keeps its latest height, and the eviction of
// its older entry does not drop it.
func TestCommittedTxCacheRecommitted(t *testing.T) {
	cache := newCommittedTxCache(2)
	key := committedKey(0)

	cache.Add(key, 1)
	cache.Add(key, 1) // the same transaction twice in one block
	cache.Add(key, 2)
	height, ok := cache.Height(key)
	require.True(t, ok)
	assert.Equal(t, int64(2), height)

	cache.Add(committedKey(1), 3) // evicts the entry of height 1
	height, ok = cache.Height(key)
	require.True(t, ok)
	assert.Equal(t, int64(2), height)

	cache.Add(committedKey(2), 4) // evicts the entry of height 2
	_, ok = cache.Height(key)
	assert.False(t, ok)
	assert.Len(t, cache.heights, 2)
}

func TestCommittedTxCacheDisabled(t *testing.T) {
	cache := newCommittedTxCache(0)
	cache.Add(committedKey(0), 1)
	_, ok := cache.Height(committedKey(0))
	assert.False(t, ok)
}
