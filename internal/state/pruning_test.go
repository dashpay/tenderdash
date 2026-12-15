package state

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/orderedcode"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

// pruneFixture holds blocks 1 to last, each with a held, validated sidecar, and
// the state of every height up to last+1 with Block.WitnessRetention in force at
// height h equal to retention(h).
type pruneFixture struct {
	blockStore *store.BlockStore
	stateStore Store
	state      State
}

func newPruneFixture(t *testing.T, last int64, retention func(int64) int64) *pruneFixture {
	t.Helper()
	return newPruneFixtureWithStateDB(t, last, retention, dbm.NewMemDB())
}

func newPruneFixtureWithStateDB(t *testing.T, last int64, retention func(int64) int64, stateDB dbm.DB) *pruneFixture {
	t.Helper()
	f := &pruneFixture{
		blockStore: store.NewBlockStore(dbm.NewMemDB()),
		stateStore: NewStore(stateDB),
	}
	for h := int64(1); h <= last; h++ {
		f.saveBlock(t, h)
	}
	vals, _ := types.RandValidatorSet(1)
	changed := int64(1)
	for h := int64(1); h <= last+1; h++ {
		if h > 1 && retention(h) != retention(h-1) {
			changed = h
		}
		params := *types.DefaultConsensusParams()
		params.Block.WitnessRetention = retention(h)
		f.state = State{
			InitialHeight:                    1,
			LastBlockHeight:                  h - 1,
			ConsensusParams:                  params,
			LastHeightConsensusParamsChanged: changed,
			Validators:                       vals,
			LastValidators:                   vals,
			LastHeightValidatorsChanged:      1,
		}
		require.NoError(t, f.stateStore.Save(f.state))
	}
	return f
}

func (f *pruneFixture) saveBlock(t *testing.T, height int64) {
	t.Helper()
	sidecar := types.WitnessData{[]byte(fmt.Sprintf("witness %d", height))}.Encode()
	witnessParts, err := types.MakeWitnessPartSet(sidecar)
	require.NoError(t, err)
	witnessHeader := witnessParts.Header()
	hash := bytes.Repeat([]byte{0x11}, 32)
	lastBlockID := types.BlockID{Hash: hash, PartSetHeader: types.PartSetHeader{Total: 1, Hash: hash}, StateID: hash}
	block := &types.Block{
		Header: types.Header{
			Version:           version.Consensus{Block: version.BlockProtocol, App: 1},
			ChainID:           "prune-test",
			Height:            height,
			Time:              time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).Add(time.Duration(height) * time.Second),
			LastBlockID:       lastBlockID,
			ValidatorsHash:    hash,
			ConsensusHash:     hash,
			AppHash:           hash,
			ProposerProTxHash: hash,
		},
		Data:                 types.Data{Txs: types.Txs{types.Tx(fmt.Sprintf("tx %d", height))}},
		WitnessPartSetHeader: &witnessHeader,
		LastCommit: &types.Commit{
			Height:                  height - 1,
			BlockID:                 lastBlockID,
			QuorumHash:              hash,
			ThresholdBlockSignature: bytes.Repeat([]byte{0x42}, types.SignatureSize),
		},
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	seen := &types.Commit{
		Height:                  height,
		BlockID:                 block.BlockID(nil),
		QuorumHash:              hash,
		ThresholdBlockSignature: bytes.Repeat([]byte{0x44}, types.SignatureSize),
	}
	require.NoError(t, f.blockStore.SaveBlockWithWitness(block, parts, seen, witnessParts, store.WitnessStatusValidated))
}

func (f *pruneFixture) executor(opts ...func(*BlockExecutor)) *BlockExecutor {
	return NewBlockExecutor(f.stateStore, nil, nil, nil, f.blockStore, nil, opts...)
}

// requireSidecarsFrom checks that the store holds the sidecars from height on,
// and none below.
func (f *pruneFixture) requireSidecarsFrom(t *testing.T, height int64) {
	t.Helper()
	for h := f.blockStore.Base(); h <= f.blockStore.Height(); h++ {
		if h < height {
			require.Nil(t, f.blockStore.LoadWitnessData(h), "sidecar %d", h)
		} else {
			require.NotNil(t, f.blockStore.LoadWitnessData(h), "sidecar %d", h)
		}
		require.Equal(t, store.WitnessStatusValidated, f.blockStore.LoadWitnessStatus(h), "status %d", h)
	}
	base, ok := f.blockStore.WitnessBase()
	require.True(t, ok)
	require.Equal(t, max(height, f.blockStore.Base()), base)
}

func retentionSteps(steps map[int64]int64) func(int64) int64 {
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

// TestPruneBlocksWithoutRetention keeps today's block pruning: without a
// retention window the application's retain height alone decides, and every
// sidecar of a kept block stays while sidecar pruning is off.
func TestPruneBlocksWithoutRetention(t *testing.T) {
	f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 0}))
	f.executor().pruneBlocks(f.state, 6)
	require.EqualValues(t, 6, f.blockStore.Base())
	f.requireSidecarsFrom(t, 6)
	_, err := f.stateStore.LoadConsensusParams(5)
	require.Error(t, err, "states are pruned with the blocks")
}

// TestPruneBlocksBoundedByRetentionWindow checks that block pruning deletes no
// block of the retention window, whatever the sidecar pruning setting.
func TestPruneBlocksBoundedByRetentionWindow(t *testing.T) {
	for name, opts := range map[string][]func(*BlockExecutor){
		"sidecar pruning off":          nil,
		"sidecar pruning on":           {BlockExecWithSidecarPruning(0)},
		"sidecar pruning, retention 1": {BlockExecWithSidecarPruning(1)},
	} {
		t.Run(name, func(t *testing.T) {
			// Retention 3 in force: the window of height 10 is 8 to 10.
			f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 3}))
			f.executor(opts...).pruneBlocks(f.state, 10)
			require.EqualValues(t, 8, f.blockStore.Base())
			f.requireSidecarsFrom(t, 8)
			_, err := f.stateStore.LoadConsensusParams(8)
			require.NoError(t, err, "states of the window are kept")
			_, err = f.stateStore.LoadConsensusParams(7)
			require.Error(t, err, "states are pruned up to the window")
		})
	}

	// A retain height below the window prunes as today.
	f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 3}))
	f.executor().pruneBlocks(f.state, 5)
	require.EqualValues(t, 5, f.blockStore.Base())
	f.requireSidecarsFrom(t, 5)
}

// TestPruneSidecarsOutsideEffectiveWindow checks the S vectors of the
// effective window: sidecar-retention above and below Block.WitnessRetention,
// a decrease to zero and an empty retention window.
func TestPruneSidecarsOutsideEffectiveWindow(t *testing.T) {
	testCases := map[string]struct {
		steps        map[int64]int64
		last         int64
		retention    int64
		sidecarsFrom int64
	}{
		"retention window only":                   {map[int64]int64{1: 3}, 10, 0, 8},
		"sidecar-retention above the window":      {map[int64]int64{1: 3}, 10, 5, 6},
		"sidecar-retention below the window":      {map[int64]int64{1: 3}, 10, 2, 8},
		"sidecar-retention reaches height 1":      {map[int64]int64{1: 3}, 10, 50, 1},
		"decrease to zero keeps the old window":   {map[int64]int64{1: 4, 11: 0}, 12, 0, 9},
		"decrease to zero, local range wider":     {map[int64]int64{1: 4, 11: 0}, 12, 6, 7},
		"empty window, no local range":            {map[int64]int64{1: 0}, 10, 0, 11},
		"empty window, local range alone decides": {map[int64]int64{1: 0}, 10, 2, 9},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			f := newPruneFixture(t, tc.last, retentionSteps(tc.steps))
			f.executor(BlockExecWithSidecarPruning(tc.retention)).pruneBlocks(f.state, 0)
			require.EqualValues(t, 1, f.blockStore.Base(), "no block is pruned")
			f.requireSidecarsFrom(t, tc.sidecarsFrom)
		})
	}
}

// TestPruneSidecarsOffByDefault keeps every sidecar of an executor built
// without the sidecar pruning option.
func TestPruneSidecarsOffByDefault(t *testing.T) {
	f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 0}))
	f.executor().pruneBlocks(f.state, 0)
	f.requireSidecarsFrom(t, 1)
}

// TestPruneWaitsForSavedBlocksToBeApplied checks that nothing is pruned while
// the store holds a block that is saved and not yet applied, also when the
// state store still holds the parameters of a later height, as after a
// rollback.
func TestPruneWaitsForSavedBlocksToBeApplied(t *testing.T) {
	f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 0}))
	f.saveBlock(t, 11)
	f.executor(BlockExecWithSidecarPruning(0)).pruneBlocks(f.state, 6)
	require.EqualValues(t, 1, f.blockStore.Base())
	f.requireSidecarsFrom(t, 1)

	rolledBack := newPruneFixture(t, 11, retentionSteps(map[int64]int64{1: 0}))
	rolledBack.state.LastBlockHeight = 10
	rolledBack.executor(BlockExecWithSidecarPruning(0)).pruneBlocks(rolledBack.state, 6)
	require.EqualValues(t, 1, rolledBack.blockStore.Base())
	rolledBack.requireSidecarsFrom(t, 1)
}

func TestEffectiveWindowStart(t *testing.T) {
	const height, initial = int64(100), int64(10)
	testCases := []struct {
		windowStart, retention, want int64
	}{
		{windowStart: 91, retention: 0, want: 91},  // setting 0: the retention window
		{windowStart: 91, retention: 20, want: 81}, // above the consensus value
		{windowStart: 91, retention: 5, want: 91},  // below the consensus value
		{windowStart: height + 1, retention: 0, want: height + 1},
		{windowStart: height + 1, retention: 1, want: height}, // empty window: the local range
		{windowStart: height + 1, retention: 1000, want: initial},
		{windowStart: 50, retention: 1 << 62, want: initial},
	}
	for _, tc := range testCases {
		require.Equal(t, tc.want, effectiveWindowStart(tc.windowStart, height, initial, tc.retention), "%+v", tc)
	}
}

// TestCopyKeepsSidecarPruning checks that a copied executor prunes sidecars as
// the original does.
func TestCopyKeepsSidecarPruning(t *testing.T) {
	f := newPruneFixture(t, 10, retentionSteps(map[int64]int64{1: 3}))
	f.executor(BlockExecWithSidecarPruning(5)).Copy().pruneBlocks(f.state, 0)
	f.requireSidecarsFrom(t, 6)
}

type failConsensusParamsGetDB struct {
	dbm.DB
	prefix     []byte
	failOnRead int
	reads      int
	err        error
}

func newFailConsensusParamsGetDB(t *testing.T, base dbm.DB) *failConsensusParamsGetDB {
	t.Helper()
	prefix, err := orderedcode.Append(nil, prefixConsensusParams)
	require.NoError(t, err)
	return &failConsensusParamsGetDB{
		DB:     base,
		prefix: prefix,
	}
}

func (db *failConsensusParamsGetDB) Get(key []byte) ([]byte, error) {
	if db.failOnRead > 0 && bytes.HasPrefix(key, db.prefix) {
		db.reads++
		if db.reads == db.failOnRead {
			return nil, db.err
		}
	}
	return db.DB.Get(key)
}

// TestPruneBlocksSkipsOnRetentionWindowDBError checks that a backing DB read
// failure on a historical consensus-params lookup after the newest span
// succeeds propagates from LoadRetentionWindowStart and causes pruneBlocks to
// skip pruning so protected blocks, states, and sidecars remain intact.
func TestPruneBlocksSkipsOnRetentionWindowDBError(t *testing.T) {
	injectedErr := errors.New("injected consensus params read error")

	// Retention drops from 8 to 0 at height 11 (newest span stored directly at
	// 11). The real retention window at height 10 is 3..10; ignoring the older
	// span would look like an empty window and allow pruning through height 10.
	retention := retentionSteps(map[int64]int64{1: 8, 11: 0})

	for name, failOnRead := range map[string]int{
		"second read (older span height)": 2,
		"third read (older span pointer)": 3,
	} {
		t.Run(name, func(t *testing.T) {
			stateDB := newFailConsensusParamsGetDB(t, dbm.NewMemDB())
			f := newPruneFixtureWithStateDB(t, 10, retention, stateDB)

			gotStart, err := f.stateStore.LoadRetentionWindowStart(f.state.LastBlockHeight, 1)
			require.NoError(t, err)
			require.EqualValues(t, 3, gotStart)

			stateDB.failOnRead = failOnRead
			stateDB.err = injectedErr
			stateDB.reads = 0

			_, err = f.stateStore.LoadRetentionWindowStart(f.state.LastBlockHeight, 1)
			require.ErrorIs(t, err, injectedErr)
			require.Equal(t, failOnRead, stateDB.reads)

			stateDB.reads = 0
			f.executor(BlockExecWithSidecarPruning(0)).pruneBlocks(f.state, 10)
			require.Equal(t, failOnRead, stateDB.reads)

			require.EqualValues(t, 1, f.blockStore.Base())
			for h := int64(3); h <= 10; h++ {
				require.NotNil(t, f.blockStore.LoadBlockMeta(h), "protected block meta %d", h)
				require.NotNil(t, f.blockStore.LoadBlockPart(h, 0), "protected block part %d", h)
			}
			f.requireSidecarsFrom(t, 1)

			stateDB.failOnRead = 0
			for h := int64(1); h <= 11; h++ {
				_, err := f.stateStore.LoadConsensusParams(h)
				require.NoError(t, err, "state consensus params at height %d", h)
			}
		})
	}
}
