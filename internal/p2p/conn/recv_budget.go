package conn

import "sync/atomic"

// RecvBudget is a shared, thread-safe accounter for the bytes held in
// per-connection message-assembly buffers on the receive path. A single
// instance is shared by every connection so that aggregate assembly memory is
// bounded regardless of how many peers connect.
type RecvBudget struct {
	limit int64 // maximum accounted bytes; 0 disables the bound
	used  atomic.Int64
}

// NewRecvBudget returns a budget bounded to limit bytes. A limit of 0 disables
// the bound, so every reservation succeeds.
func NewRecvBudget(limit int64) *RecvBudget {
	return &RecvBudget{limit: limit}
}

// Reserve accounts for n additional bytes and returns true on success. It
// returns false without reserving when the reservation would exceed the limit.
// A nil budget or a limit of 0 is unlimited and always succeeds; a non-positive
// n is a no-op that succeeds. A compare-and-swap loop keeps the accounted total
// from ever transiently exceeding the limit under concurrency, so a fragment
// that fits is never spuriously rejected.
func (b *RecvBudget) Reserve(n int64) bool {
	if b == nil || b.limit == 0 || n <= 0 {
		return true
	}
	for {
		used := b.used.Load()
		// b.limit-used is in [0, limit] (used is never above limit), so the
		// comparison cannot overflow.
		if n > b.limit-used {
			return false
		}
		if b.used.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

// Release returns n previously reserved bytes to the budget. A nil budget, a
// limit of 0, or a non-positive n is a no-op.
func (b *RecvBudget) Release(n int64) {
	if b == nil || b.limit == 0 || n <= 0 {
		return
	}
	b.used.Add(-n)
}

// Used reports the bytes currently reserved. A nil budget reports 0.
func (b *RecvBudget) Used() int64 {
	if b == nil {
		return 0
	}
	return b.used.Load()
}
