package state

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
)

// literalWindowStart is S "Storage and pruning" read literally, from the
// initial height 1: the lowest h <= height for which height-h is less than the
// largest retention in force from h to height+1, or height+1.
func literalWindowStart(height int64, retention func(int64) int64) int64 {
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

// TestPruneSequenceKeepsRetentionWindow applies blocks one by one, as
// FinalizeBlock does, with an application that asks to prune everything below
// the latest block. Block and state pruning then run every height, so the
// retention window is computed from a state store whose older parameters are
// pruned. After every height, every block and sidecar of the literal retention
// window that was stored before must still be stored, every sidecar of a
// kept block of the literal effective window that was held must still be held,
// and none below it. Blocks deleted before the window grew stay deleted (S "Storage and
// pruning").
func TestPruneSequenceKeepsRetentionWindow(t *testing.T) {
	rng := rand.New(rand.NewSource(1414))
	const last = 60
	for round := 0; round < 30; round++ {
		values := make([]int64, last+2)
		for h := 1; h <= last+1; h++ {
			values[h] = values[h-1]
			if h == 1 || rng.Intn(5) == 0 {
				values[h] = int64(rng.Intn(15))
			}
		}
		retention := func(h int64) int64 { return values[h] }
		sidecarRetention := int64(rng.Intn(6))

		f := &pruneFixture{
			blockStore: store.NewBlockStore(dbm.NewMemDB()),
			stateStore: NewStore(dbm.NewMemDB()),
		}
		vals, _ := types.RandValidatorSet(1)
		changed := int64(1)
		saveState := func(lastBlockHeight int64) {
			next := lastBlockHeight + 1
			if next > 1 && retention(next) != retention(next-1) {
				changed = next
			}
			params := *types.DefaultConsensusParams()
			params.Block.WitnessRetention = retention(next)
			f.state = State{
				InitialHeight:                    1,
				LastBlockHeight:                  lastBlockHeight,
				ConsensusParams:                  params,
				LastHeightConsensusParamsChanged: changed,
				Validators:                       vals,
				LastValidators:                   vals,
				LastHeightValidatorsChanged:      1,
			}
			require.NoError(t, f.stateStore.Save(f.state))
		}
		saveState(0)
		exec := f.executor(BlockExecWithSidecarPruning(sidecarRetention))

		for h := int64(1); h <= last; h++ {
			f.saveBlock(t, h)
			saveState(h)
			baseBefore := f.blockStore.Base()
			held := map[int64]bool{}
			for k := baseBefore; k <= h; k++ {
				held[k] = f.blockStore.LoadWitnessData(k) != nil
			}
			exec.pruneBlocks(f.state, h)

			windowStart := literalWindowStart(h, retention)
			effective := windowStart
			if sidecarRetention > 0 {
				effective = min(windowStart, max(1, h-sidecarRetention+1))
			}
			msg := func(what string, k int64) string {
				return fmt.Sprintf("round %d height %d values %v local %d: %s %d",
					round, h, values, sidecarRetention, what, k)
			}
			// Pruning at h deletes no block of the window of h.
			require.LessOrEqual(t, f.blockStore.Base(), max(baseBefore, windowStart), msg("base", f.blockStore.Base()))
			// Block pruning, bounded by the retention window alone, takes the
			// sidecars of the blocks it deletes, whatever sidecar-retention is.
			for k := max(f.blockStore.Base(), effective); k <= h; k++ {
				if held[k] {
					require.NotNil(t, f.blockStore.LoadWitnessData(k), msg("pruned the sidecar of the effective window at", k))
				}
			}
			for k := f.blockStore.Base(); k < effective; k++ {
				require.Nil(t, f.blockStore.LoadWitnessData(k), msg("kept the sidecar below the effective window at", k))
			}
		}
	}
}

// recordingBlockStore and recordingStateStore wrap the stores of a fixture and
// record the pruning calls.
type recordingBlockStore struct {
	BlockStore
	calls []string
}

func (s *recordingBlockStore) Base() int64 {
	s.calls = append(s.calls, "Base")
	return s.BlockStore.Base()
}

func (s *recordingBlockStore) Height() int64 {
	s.calls = append(s.calls, "Height")
	return s.BlockStore.Height()
}

func (s *recordingBlockStore) PruneBlocks(height int64) (uint64, error) {
	s.calls = append(s.calls, fmt.Sprintf("PruneBlocks(%d)", height))
	return s.BlockStore.PruneBlocks(height)
}

func (s *recordingBlockStore) PruneSidecars(height int64) (uint64, error) {
	s.calls = append(s.calls, fmt.Sprintf("PruneSidecars(%d)", height))
	return s.BlockStore.PruneSidecars(height)
}

type recordingStateStore struct {
	Store
	calls []string
}

func (s *recordingStateStore) LoadRetentionWindowStart(height, floor int64) (int64, error) {
	s.calls = append(s.calls, fmt.Sprintf("LoadRetentionWindowStart(%d,%d)", height, floor))
	return s.Store.LoadRetentionWindowStart(height, floor)
}

func (s *recordingStateStore) PruneStates(height int64) error {
	s.calls = append(s.calls, fmt.Sprintf("PruneStates(%d)", height))
	return s.Store.PruneStates(height)
}

// TestPruneBlocksOffKeepsTodaysCalls pins today's behavior with sidecar
// pruning off and no retention window: no retain height, or one at or below
// the base, returns after the same reads as before; a higher one reaches
// PruneBlocks and PruneStates unchanged, and no sidecar is pruned.
func TestPruneBlocksOffKeepsTodaysCalls(t *testing.T) {
	testCases := []struct {
		retain     int64
		blockCalls []string
		stateCalls []string
	}{
		{retain: 0},
		{retain: -3},
		{retain: 1, blockCalls: []string{"Base"}},
		{
			retain:     7,
			blockCalls: []string{"Base", "Height", "PruneBlocks(7)"},
			stateCalls: []string{"LoadRetentionWindowStart(10,1)", "PruneStates(7)"},
		},
		{
			retain:     10,
			blockCalls: []string{"Base", "Height", "PruneBlocks(10)"},
			stateCalls: []string{"LoadRetentionWindowStart(10,1)", "PruneStates(10)"},
		},
	}
	for _, tc := range testCases {
		f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 0}))
		bs := &recordingBlockStore{BlockStore: f.blockStore}
		ss := &recordingStateStore{Store: f.stateStore}
		NewBlockExecutor(ss, nil, nil, nil, bs, nil).pruneBlocks(f.state, tc.retain)
		require.Equal(t, tc.blockCalls, bs.calls, "retain %d", tc.retain)
		require.Equal(t, tc.stateCalls, ss.calls, "retain %d", tc.retain)
		f.requireSidecarsFrom(t, max(tc.retain, 1))
	}
}
