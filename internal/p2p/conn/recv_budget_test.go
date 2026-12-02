package conn

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecvBudgetReserveRelease(t *testing.T) {
	b := NewRecvBudget(100)

	require.True(t, b.Reserve(60))
	require.Equal(t, int64(60), b.Used())

	require.True(t, b.Reserve(40))
	require.Equal(t, int64(100), b.Used())

	// A reservation that would exceed the limit is rejected and leaves the
	// accounted total unchanged.
	require.False(t, b.Reserve(1))
	require.Equal(t, int64(100), b.Used())

	b.Release(100)
	require.Equal(t, int64(0), b.Used())

	// Space is reusable after release.
	require.True(t, b.Reserve(100))
}

func TestRecvBudgetDisabled(t *testing.T) {
	// A limit of 0 disables the bound: every reservation succeeds and nothing
	// is accounted.
	b := NewRecvBudget(0)
	require.True(t, b.Reserve(1<<40))
	require.Equal(t, int64(0), b.Used())
	b.Release(1 << 40)
	require.Equal(t, int64(0), b.Used())

	// A nil budget behaves as unlimited and never panics.
	var nb *RecvBudget
	require.True(t, nb.Reserve(1<<40))
	require.Equal(t, int64(0), nb.Used())
	nb.Release(1 << 40)
}

func TestRecvBudgetConcurrent(t *testing.T) {
	const (
		limit      = 1000
		chunk      = 10
		goroutines = 500 // far more than limit/chunk fit, so most must fail
	)
	b := NewRecvBudget(limit)

	// Reservations are held (not released) until after the assertions, so the
	// limit is genuinely exercised under contention and never transiently
	// overshot: exactly limit/chunk reservations may succeed.
	var success atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Reserve(chunk) {
				success.Add(1)
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(limit/chunk), success.Load(),
		"exactly limit/chunk reservations must fit; none may be spuriously rejected")
	require.Equal(t, int64(limit), b.Used(), "held reservations must sum to the limit")
	require.LessOrEqual(t, b.Used(), int64(limit))

	for i := int64(0); i < success.Load(); i++ {
		b.Release(chunk)
	}
	require.Equal(t, int64(0), b.Used())
}

// TestRecvBudgetNoSpuriousRejectUnderContention asserts that a reservation which
// fits is never rejected because a concurrent over-budget reservation is in
// flight. An add-then-rollback accounter would transiently overshoot the limit
// and spuriously reject the fitting reservation; the compare-and-swap loop must
// not.
func TestRecvBudgetNoSpuriousRejectUnderContention(t *testing.T) {
	const (
		limit  = 100
		small  = 10 // fits exactly in the headroom left below
		big    = 20 // never fits in that headroom
		rounds = 20000
	)

	for i := 0; i < rounds; i++ {
		b := NewRecvBudget(limit)
		require.True(t, b.Reserve(limit-small)) // leave headroom for exactly one small

		var wg sync.WaitGroup
		var smallOK atomic.Bool
		wg.Add(2)
		go func() { defer wg.Done(); b.Reserve(big) }() // must not fit; must not block small
		go func() { defer wg.Done(); smallOK.Store(b.Reserve(small)) }()
		wg.Wait()

		require.True(t, smallOK.Load(),
			"a reservation that fits must never be rejected by a concurrent over-budget one (round %d)", i)
		require.LessOrEqual(t, b.Used(), int64(limit), "the limit must never be exceeded (round %d)", i)
	}
}
