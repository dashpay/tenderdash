package state_test

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
)

// saveRetentionHistory saves the state of every height from 1 to last, so that
// Block.WitnessRetention in force at height h is retention(h). Parameters change
// where retention changes, as an application update changes them.
func saveRetentionHistory(t *testing.T, stateStore sm.Store, last int64, retention func(int64) int64) {
	t.Helper()
	vals, _ := types.RandValidatorSet(1)
	changed := int64(1)
	for h := int64(1); h <= last; h++ {
		if h > 1 && retention(h) != retention(h-1) {
			changed = h
		}
		params := *types.DefaultConsensusParams()
		params.Block.WitnessRetention = retention(h)
		state := sm.State{
			InitialHeight:                    1,
			LastBlockHeight:                  h - 1,
			ConsensusParams:                  params,
			LastHeightConsensusParamsChanged: changed,
			Validators:                       vals,
			LastValidators:                   vals,
			LastHeightValidatorsChanged:      1,
		}
		require.NoError(t, stateStore.Save(state))
	}
}

// referenceWindowStart is S "Storage and pruning" read literally: the lowest
// height h <= height, from height 1, for which height-h is less than the
// largest retention in force from h to height+1, or height+1.
func referenceWindowStart(height int64, retention func(int64) int64) int64 {
	for h := int64(1); h <= height; h++ {
		largest := int64(0)
		for k := h; k <= height+1; k++ {
			largest = max(largest, retention(k))
		}
		if height-h < largest {
			return h
		}
	}
	return height + 1
}

func stepRetention(steps map[int64]int64) func(int64) int64 {
	return func(h int64) int64 {
		value, from := int64(0), int64(0)
		for start, v := range steps {
			if start <= h && start >= from {
				value, from = v, start
			}
		}
		return value
	}
}

// TestRetentionWindowStart checks the S test vectors of the retention window.
func TestRetentionWindowStart(t *testing.T) {
	testCases := map[string]struct {
		steps  map[int64]int64 // retention from each height on
		height int64
		want   int64
	}{
		"no retention: empty window":        {map[int64]int64{1: 0}, 20, 21},
		"constant: heights above H-R":       {map[int64]int64{1: 5}, 20, 16},
		"constant, window reaches height 1": {map[int64]int64{1: 50}, 20, 1},
		// A decrease releases no block early and the window stays contiguous.
		"decrease from 8 to 3": {map[int64]int64{1: 8, 11: 3}, 12, 5},
		// Retention drops to zero at 11; block 10 carries the last sidecar.
		"decrease to zero, at the last sidecar":     {map[int64]int64{1: 4, 11: 0}, 10, 7},
		"decrease to zero, two blocks later":        {map[int64]int64{1: 4, 11: 0}, 12, 9},
		"decrease to zero, last sidecar kept alone": {map[int64]int64{1: 4, 11: 0}, 13, 10},
		"decrease to zero, window empty":            {map[int64]int64{1: 4, 11: 0}, 14, 15},
		// The value in force at H+1 counts.
		"increase at the next height": {map[int64]int64{1: 2, 11: 6}, 10, 5},
		"old large value still in force": {
			map[int64]int64{1: 0, 3: 30, 4: 0, 9: 2}, 20, 1,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			retention := stepRetention(tc.steps)
			require.Equal(t, tc.want, referenceWindowStart(tc.height, retention), "reference")
			stateStore := sm.NewStore(dbm.NewMemDB())
			saveRetentionHistory(t, stateStore, tc.height+1, retention)
			got, err := stateStore.LoadRetentionWindowStart(tc.height, 1)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestRetentionWindowStartMatchesSpec compares the window with the literal
// rule over random retention histories, at every height and floor.
func TestRetentionWindowStartMatchesSpec(t *testing.T) {
	rng := rand.New(rand.NewSource(14))
	for round := 0; round < 40; round++ {
		const last = 40
		values := make([]int64, last+1)
		for h := 1; h <= last; h++ {
			values[h] = values[h-1]
			if h == 1 || rng.Intn(4) == 0 {
				values[h] = int64(rng.Intn(12))
			}
		}
		retention := func(h int64) int64 { return values[h] }
		stateStore := sm.NewStore(dbm.NewMemDB())
		saveRetentionHistory(t, stateStore, last, retention)
		for height := int64(1); height < last; height++ {
			for floor := int64(1); floor <= height+1; floor++ {
				got, err := stateStore.LoadRetentionWindowStart(height, floor)
				require.NoError(t, err)
				require.Equal(t, max(referenceWindowStart(height, retention), floor), got,
					"round %d height %d floor %d values %v", round, height, floor, values)
			}
		}
	}
}

func TestRetentionWindowStartNeedsNextParams(t *testing.T) {
	stateStore := sm.NewStore(dbm.NewMemDB())
	saveRetentionHistory(t, stateStore, 10, func(int64) int64 { return 3 })
	got, err := stateStore.LoadRetentionWindowStart(9, 1)
	require.NoError(t, err)
	require.EqualValues(t, 7, got)
	_, err = stateStore.LoadRetentionWindowStart(10, 1)
	require.Error(t, err, "the parameters of height 11 are not stored")
}

// TestRetentionWindowStartAfterStatePruning checks that the walk stops at the
// oldest stored parameters: values pruned below them count as zero.
func TestRetentionWindowStartAfterStatePruning(t *testing.T) {
	stateStore := sm.NewStore(dbm.NewMemDB())
	retention := stepRetention(map[int64]int64{1: 4, 6: 2, 9: 3})
	saveRetentionHistory(t, stateStore, 21, retention)
	require.NoError(t, stateStore.PruneStates(10))
	got, err := stateStore.LoadRetentionWindowStart(20, 10)
	require.NoError(t, err)
	require.EqualValues(t, 18, got)
	got, err = stateStore.LoadRetentionWindowStart(20, 1)
	require.NoError(t, err)
	require.EqualValues(t, 18, got)
}

// TestRetentionWindowStartAfterStateSync checks that the walk stops cleanly
// below a state-synced height where older consensus parameters were never stored.
func TestRetentionWindowStartAfterStateSync(t *testing.T) {
	stateStore := sm.NewStore(dbm.NewMemDB())
	vals, _ := types.RandValidatorSet(1)

	params10 := *types.DefaultConsensusParams()
	params10.Block.WitnessRetention = 2
	bootstrapped := sm.State{
		InitialHeight:                    1,
		LastBlockHeight:                  9,
		ConsensusParams:                  params10,
		LastHeightConsensusParamsChanged: 10,
		Validators:                       vals,
		LastValidators:                   vals,
		LastHeightValidatorsChanged:      10,
	}
	require.NoError(t, stateStore.Bootstrap(bootstrapped))

	got, err := stateStore.LoadRetentionWindowStart(9, 1)
	require.NoError(t, err)
	require.EqualValues(t, 8, got)

	// After a subsequent parameter change, the walk crosses the bootstrapped
	// span and stops when it hits the missing pre-sync height.
	params11 := *types.DefaultConsensusParams()
	params11.Block.WitnessRetention = 0
	nextState := bootstrapped
	nextState.LastBlockHeight = 10
	nextState.ConsensusParams = params11
	nextState.LastHeightConsensusParamsChanged = 11
	require.NoError(t, stateStore.Save(nextState))

	got, err = stateStore.LoadRetentionWindowStart(10, 1)
	require.NoError(t, err)
	require.EqualValues(t, 9, got)
}
