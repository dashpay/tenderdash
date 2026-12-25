package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

// The next block carries the seed of a block, and the store holds that of the
// latest. Neither counts below the version that has seeds.
func TestBlockSeed(t *testing.T) {
	v3, v4 := int32(tmproto.VersionParams_CONSENSUS_VERSION_3), int32(tmproto.VersionParams_CONSENSUS_VERSION_4)
	carried := &types.BlockSeed{Height: 1, Signature: make([]byte, types.SignatureSize)}
	stored := &types.BlockSeed{Height: 2, Signature: make([]byte, types.SignatureSize)}
	carried.Signature[0], stored.Signature[0] = 1, 2

	newEnv := func(t *testing.T, version int32) (*Environment, *types.Block) {
		t.Helper()
		states, blocks := sm.NewStore(dbm.NewMemDB()), store.NewBlockStore(dbm.NewMemDB())
		require.NoError(t, states.Save(makeRPCState(t, 1, 0, 1, version)))
		state := makeRPCState(t, 1, 2, 1, version)
		require.NoError(t, states.Save(state))
		require.NoError(t, states.SaveValidatorSets(1, 2, state.Validators))
		first, parts, seen := rpcTestBlock(t, 1, func(*types.Block) {})
		blocks.SaveBlock(first, parts, seen)
		second, parts, seen := rpcTestBlock(t, 2, func(b *types.Block) {
			b.LastBlockSeed = carried
			b.ProposerProTxHash = state.Validators.Validators[0].ProTxHash
			b.ValidatorsHash = state.Validators.Hash()
		})
		blocks.SaveBlock(second, parts, seen)
		return newActivationRPCEnv(t, states, blocks, nil), second
	}
	ask := func(env *Environment, height int64) (*coretypes.ResultBlockSeed, error) {
		return env.BlockSeed(t.Context(), &coretypes.RequestBlockInfo{Height: (*coretypes.Int64)(&height)})
	}

	env, second := newEnv(t, v4)
	res, err := ask(env, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Height)
	require.EqualValues(t, carried.Signature, res.Signature)
	_, err = ask(env, 2)
	require.ErrorIs(t, err, coretypes.ErrBlockSeedNotAvailable, "not known yet")
	_, err = ask(env, 3)
	require.ErrorIs(t, err, coretypes.ErrBlockSeedNotAvailable, "no such block yet")
	require.NoError(t, env.BlockStore.(*store.BlockStore).SaveBlockSeed(stored))
	res, err = env.BlockSeed(t.Context(), &coretypes.RequestBlockInfo{})
	require.NoError(t, err)
	require.EqualValues(t, stored.Signature, res.Signature)
	commit := env.BlockStore.LoadSeenCommitAt(2)
	blockID := commit.BlockID.ToProto()
	want, err := blockID.ToCanonicalBlockID().Checksum()
	require.NoError(t, err)
	require.EqualValues(t, want, res.BlockIDHash)
	require.Equal(t, commit.QuorumHash, res.QuorumHash)
	require.NotNil(t, env.blockView(second).LastBlockSeed)

	env, second = newEnv(t, v3)
	_, err = ask(env, 1)
	require.ErrorIs(t, err, coretypes.ErrBlockSeedNotAvailable)
	require.Nil(t, env.blockView(second).LastBlockSeed)
}
