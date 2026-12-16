package mempool

import (
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/types"
)

// committedTxCache remembers the commit height of the most recently committed
// transactions. It holds at most size transactions and evicts the oldest
// commits first. It is thread-safe and is kept apart from the mempool's
// TxCache, so resetting that cache leaves it intact.
type committedTxCache struct {
	mtx     sync.RWMutex
	size    int
	heights map[types.TxKey]int64
	// order lists commits from oldest to newest, as a ring once it is full.
	order []committedTx
	next  int
}

type committedTx struct {
	key    types.TxKey
	height int64
}

// newCommittedTxCache returns a cache of at most size transactions. A cache
// of size zero remembers nothing.
func newCommittedTxCache(size int) *committedTxCache {
	return &committedTxCache{
		size:    size,
		heights: make(map[types.TxKey]int64),
	}
}

// Add records that the transaction with the given key was committed at height.
func (c *committedTxCache) Add(key types.TxKey, height int64) {
	if c.size <= 0 {
		return
	}
	c.mtx.Lock()
	defer c.mtx.Unlock()

	if h, ok := c.heights[key]; ok && h == height {
		return
	}
	entry := committedTx{key: key, height: height}
	if len(c.order) < c.size {
		c.order = append(c.order, entry)
	} else {
		// A transaction committed again has a newer entry; keep it.
		old := c.order[c.next]
		if h, ok := c.heights[old.key]; ok && h == old.height {
			delete(c.heights, old.key)
		}
		c.order[c.next] = entry
		c.next = (c.next + 1) % c.size
	}
	c.heights[key] = height
}

// Height returns the latest height at which the transaction with the given
// key was committed, if the cache holds it.
func (c *committedTxCache) Height(key types.TxKey) (int64, bool) {
	c.mtx.RLock()
	defer c.mtx.RUnlock()

	h, ok := c.heights[key]
	return h, ok
}
