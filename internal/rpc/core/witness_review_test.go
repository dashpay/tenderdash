package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

// prunedWitnessChain returns a chain whose every height runs CONSENSUS_VERSION_3,
// with an envelope held at height 2, backed by a real state store, after the
// node pruned blocks and states below retainHeight, as
// BlockExecutor.pruneBlocks does for the application's retain_height.
func prunedWitnessChain(t *testing.T, retainHeight int64) *witnessChain {
	t.Helper()
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)
	chain := []chainBlock{
		{version: consensusVersion3, plain: []string{"plain-1"}},
		{version: consensusVersion3, held: validatedHeld},
		{version: consensusVersion3, plain: []string{"plain-3"}},
		{version: consensusVersion3, plain: []string{"plain-4"}},
		{version: consensusVersion3, plain: []string{"plain-5"}},
	}
	c := newWitnessChain(t, chain)

	stateStore := sm.NewStore(dbm.NewMemDB())
	vals, _ := types.RandValidatorSet(1)
	params := *types.DefaultConsensusParams()
	params.Version.ConsensusVersion = consensusVersion3
	params.Block.MaxWitnessBytes = 1 << 20
	state := sm.State{
		ChainID:                          "rpc-vector",
		InitialHeight:                    1,
		Validators:                       vals,
		LastValidators:                   vals,
		LastHeightValidatorsChanged:      1,
		ConsensusParams:                  params,
		LastHeightConsensusParamsChanged: 1,
	}
	for h := int64(0); h <= int64(len(chain)); h++ {
		state.LastBlockHeight = h
		require.NoError(t, stateStore.Save(state))
	}
	for h := int64(1); h <= int64(len(chain)); h++ {
		got, err := stateStore.LoadConsensusParams(h)
		require.NoError(t, err, "height %d", h)
		require.True(t, got.Version.SegregatedWitnessEnabled(), "height %d", h)
	}
	c.env.StateStore = stateStore

	_, err := c.store.PruneBlocks(retainHeight)
	require.NoError(t, err)
	require.NoError(t, stateStore.PruneStates(retainHeight))
	return c
}

// Spec "RPC" row `tx`, plan acceptance "pruned sidecar answered as not held",
// and the PR's own docs ("deleted with its block" → witness_not_held): an
// envelope committed under CONSENSUS_VERSION_3 whose block (and so sidecar) the
// node pruned through retain_height must be answered as not held. Block
// pruning also prunes the consensus params of those heights
// (BlockExecutor.pruneBlocks → PruneStates), so this exercises production
// pruning, unlike TestTxWitnessOfPrunedBlock, whose fake state store keeps
// the params of pruned heights.
func TestReviewTxWitnessOfBlockPrunedWithState(t *testing.T) {
	c := prunedWitnessChain(t, 4)

	res, err := c.env.Tx(t.Context(), &coretypes.RequestTx{Hash: c.envelopes[2].Hash()})
	require.NoError(t, err)
	assert.Nil(t, res.Witness)
	assert.True(t, res.WitnessNotHeld,
		"an envelope whose block was pruned must be marked witness_not_held, not look like a transaction without a witness")
	_, hasNotHeld := jsonKeys(t, res)["witness_not_held"]
	assert.True(t, hasNotHeld)
}

// The PR's docs (openapi /block_witness, spec/rpc BlockWitness,
// coretypes.ErrWitnessNotHeld) promise error -32009 for a sidecar "deleted
// with its block". A height below the block store's base is refused earlier
// by getHeight.
func TestReviewBlockWitnessOfPrunedBlock(t *testing.T) {
	c := prunedWitnessChain(t, 4)

	h := coretypes.Int64(2)
	_, err := c.env.BlockWitness(t.Context(), &coretypes.RequestBlockInfo{Height: &h})
	require.Error(t, err)
	assert.ErrorIs(t, err, coretypes.ErrWitnessNotHeld,
		"docs promise -32009 for a sidecar deleted with its block; got %v", err)
}
