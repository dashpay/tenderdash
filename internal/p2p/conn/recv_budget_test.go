package conn

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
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
	const limit = 1000
	b := NewRecvBudget(limit)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				if b.Reserve(10) {
					b.Release(10)
				}
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, int64(0), b.Used())
	assert.LessOrEqual(t, b.Used(), int64(limit))
}
