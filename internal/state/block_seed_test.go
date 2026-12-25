package state_test

import (
	"context"
	"testing"
	"time"

	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

const version4 = int32(tmproto.VersionParams_CONSENSUS_VERSION_4)

// recoverSeed returns the seed of blockID, committed at height by valSet.
func recoverSeed(
	t *testing.T,
	chainID string,
	valSet *types.ValidatorSet,
	privVals map[string]types.PrivValidator,
	height int64,
	blockID types.BlockID,
) *types.BlockSeed {
	t.Helper()
	shares := make([]*types.SeedShare, 0, valSet.Size())
	for i, val := range valSet.Validators {
		pb := &tmproto.SeedShare{Height: height, ValidatorProTxHash: val.ProTxHash, ValidatorIndex: int32(i)}
		require.NoError(t, privVals[val.ProTxHash.String()].SignSeedShare(
			context.Background(), chainID, valSet.QuorumType, valSet.QuorumHash, blockID, pb))
		share, err := types.SeedShareFromProto(pb)
		require.NoError(t, err)
		shares = append(shares, share)
	}
	seed, err := types.RecoverBlockSeed(chainID, blockID, valSet, shares)
	require.NoError(t, err)
	return seed
}

// seedFixture is a chain at height 1 whose block needs its seed in block 2.
type seedFixture struct {
	*witnessExecFixture
	commit *types.Commit
	seed   *types.BlockSeed
}

func newSeedFixture(t *testing.T, consensusVersion int32) *seedFixture {
	t.Helper()
	f := newWitnessExecFixture(t, consensusVersion, 1000)
	state, _, privVals := makeState(t, 4, 1)
	state.ConsensusParams = f.state.ConsensusParams
	state.LastBlockHeight = 1
	state.LastBlockID = factory.MakeBlockID()
	state.LastBlockTime = time.Now().Add(-time.Minute)
	state.LastValidators = state.Validators.Copy()
	state.LastBlockSeedRequired = consensusVersion >= version4
	f.state = state
	commit, _ := makeValidCommit(f.ctx, t, 1, state.LastBlockID, state.Validators, privVals)
	return &seedFixture{
		witnessExecFixture: f,
		commit:             commit,
		seed:               recoverSeed(t, state.ChainID, state.Validators, privVals, 1, state.LastBlockID),
	}
}

// propose has the fixture's executor create block 2 with seed.
func (f *seedFixture) propose(
	t *testing.T,
	seed *types.BlockSeed,
	resp *abci.ResponsePrepareProposal,
) (*types.Block, sm.CurrentRoundState, *abci.RequestPrepareProposal, error) {
	t.Helper()
	f.pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).
		Return(types.Txs{}, types.WitnessData(nil)).Once()
	var request *abci.RequestPrepareProposal
	resp.AppHash, resp.AppVersion = make([]byte, crypto.DefaultAppHashSize), 1
	f.app.On("PrepareProposal", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { request = args.Get(1).(*abci.RequestPrepareProposal) }).
		Return(resp, nil).Once()
	proposer := f.state.GetProposerFromState(2, 0)
	block, _, crs, err := f.blockExec.CreateProposalBlock(f.ctx, 2, 0, f.state, f.commit, seed, proposer.ProTxHash, 1)
	return block, crs, request, err
}

func TestProposalCarriesLastBlockSeed(t *testing.T) {
	f := newSeedFixture(t, version4)
	block, crs, req, err := f.propose(t, f.seed, &abci.ResponsePrepareProposal{SeedRequired: true})
	require.NoError(t, err)
	require.Equal(t, f.seed, block.LastBlockSeed)
	require.Equal(t, []byte(f.seed.Signature), req.LastBlockSeed)
	require.True(t, crs.SeedRequired)
	require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, block, types.VerifiedCommit{}))

	f.app.On("ProcessProposal", mock.Anything, mock.MatchedBy(func(req *abci.RequestProcessProposal) bool {
		return assert.Equal(t, []byte(f.seed.Signature), req.LastBlockSeed)
	})).Return(&abci.ResponseProcessProposal{
		Status:       abci.ResponseProcessProposal_ACCEPT,
		AppHash:      block.AppHash,
		SeedRequired: true,
	}, nil).Once()
	crs, err = f.blockExec.ProcessProposal(f.ctx, block, sm.BlockWitnesses{}, 0, f.state, true, types.VerifiedCommit{})
	require.NoError(t, err)
	require.True(t, crs.SeedRequired)

	next := f.state.Copy()
	require.NoError(t, crs.UpdateState(&next))
	require.True(t, next.LastBlockSeedRequired)
}

// Two blocks that differ in the seed alone have the same header hash, and only
// one of them is valid. Whether a block passed validation is therefore never
// remembered by the hash of its header.
func TestValidateBlockRefusesAnyOtherSeed(t *testing.T) {
	f := newSeedFixture(t, version4)
	block, _, _, err := f.propose(t, f.seed, &abci.ResponsePrepareProposal{})
	require.NoError(t, err)
	notDue := f.state.Copy()
	notDue.LastBlockSeedRequired = false
	require.ErrorIs(t, f.blockExec.ValidateBlock(f.ctx, notDue, block, types.VerifiedCommit{}), types.ErrInvalidLastBlockSeed)
	require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, block, types.VerifiedCommit{}))
	blockID := block.BlockID(nil)

	other := *f.seed
	other.Signature = append([]byte{f.seed.Signature[0] ^ 0x20}, f.seed.Signature[1:]...)
	for name, seed := range map[string]*types.BlockSeed{
		"missing":      nil,
		"empty":        {},
		"wrong":        &other,
		"wrong height": {Height: 2, Signature: f.seed.Signature},
		"too long":     {Height: 1, Signature: append(f.seed.Signature[:96:96], 0)},
	} {
		changed := &types.Block{
			Header: block.Header, Data: block.Data, Evidence: block.Evidence, LastCommit: block.LastCommit,
			CoreChainLock: block.CoreChainLock, WitnessPartSetHeader: block.WitnessPartSetHeader, LastBlockSeed: seed,
		}
		require.Equal(t, block.Hash(), changed.Hash(), name)
		require.NotEqual(t, blockID, changed.BlockID(nil), "the part set covers the seed: %s", name)
		require.False(t, changed.IsIdentifiedBy(nil, blockID), name)
		require.ErrorIs(t, f.blockExec.ValidateBlock(f.ctx, f.state, changed, types.VerifiedCommit{}),
			types.ErrInvalidLastBlockSeed, name)
	}

}

func TestValidateBlockIgnoresSeedBeforeActivation(t *testing.T) {
	f := newSeedFixture(t, version3)
	block, crs, req, err := f.propose(t, nil, &abci.ResponsePrepareProposal{SeedRequired: true})
	require.NoError(t, err)
	require.Nil(t, block.LastBlockSeed)
	require.Empty(t, req.LastBlockSeed)
	require.False(t, crs.SeedRequired, "the application's wish counts from version 4")
	block.LastBlockSeed = &types.BlockSeed{Height: 77, Signature: []byte("junk")}
	require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, block, types.VerifiedCommit{}))
}

func TestSeedRequiredWithNewQuorumIsRefused(t *testing.T) {
	f := newSeedFixture(t, version4)
	newQuorum, _ := types.RandValidatorSet(4)
	update := types.TM2PB.ValidatorUpdates(newQuorum)
	_, _, _, err := f.propose(t, f.seed, &abci.ResponsePrepareProposal{SeedRequired: true, ValidatorSetUpdate: &update})
	require.ErrorContains(t, err, "changes the quorum")

	// The same update without a seed, and another update of the same quorum with
	// one, are both fine.
	_, crs, _, err := f.propose(t, f.seed, &abci.ResponsePrepareProposal{ValidatorSetUpdate: &update})
	require.NoError(t, err)
	require.False(t, crs.SeedRequired)

	members := f.state.Validators.Copy()
	members.Validators[0].NodeAddress = types.RandValidatorAddress()
	update = types.TM2PB.ValidatorUpdates(members)
	_, crs, _, err = f.propose(t, f.seed, &abci.ResponsePrepareProposal{SeedRequired: true, ValidatorSetUpdate: &update})
	require.NoError(t, err)
	require.True(t, crs.SeedRequired)
}

func TestStateKeepsSeedRequired(t *testing.T) {
	for _, required := range []bool{true, false} {
		state, _, _ := makeState(t, 1, 1)
		state.LastBlockSeedRequired = required
		stateStore := sm.NewStore(dbm.NewMemDB())
		require.NoError(t, stateStore.Save(state))
		loaded, err := stateStore.Load()
		require.NoError(t, err)
		require.Equal(t, required, loaded.LastBlockSeedRequired)
		require.Equal(t, required, state.Copy().LastBlockSeedRequired)
	}
}

// Rolling back to a height whose block needs a seed brings the need back, and
// keeps the seed itself, which the removed block held.
func TestRollbackRestoresSeedRequired(t *testing.T) {
	const height = int64(100)
	for name, seed := range map[string]*types.BlockSeed{
		"due":     {Height: height, Signature: make([]byte, types.SignatureSize)},
		"not due": nil,
	} {
		t.Run(name, func(t *testing.T) {
			stateStore := setupStateStore(t, height)
			state100, err := stateStore.Load()
			require.NoError(t, err)
			var threshold uint64
			state100.ConsensusParams.Version.ConsensusVersion = version4
			state100.ConsensusParams.Validator.VotingPowerThreshold = &threshold
			state100.LastBlockSeedRequired = seed != nil
			require.NoError(t, stateStore.Bootstrap(state100))

			header101 := types.Header{
				Version:            version.Consensus{Block: version.BlockProtocol, App: 1},
				Height:             height + 1,
				AppHash:            state100.LastAppHash,
				LastBlockID:        state100.LastBlockID,
				ResultsHash:        state100.LastResultsHash,
				ProposerProTxHash:  state100.Validators.Validators[0].ProTxHash,
				ValidatorsHash:     state100.Validators.Hash(),
				NextValidatorsHash: state100.Validators.Hash(),
			}
			changes, err := state100.NewStateChangeset(t.Context(), sm.RoundParams{AppHash: factory.RandomHash()})
			require.NoError(t, err)
			state101, err := state100.Update(factory.MakeBlockID(), &header101, &changes)
			require.NoError(t, err)
			require.False(t, state101.LastBlockSeedRequired)
			require.NoError(t, stateStore.Save(state101))

			blockStore := &mocks.BlockStore{}
			blockStore.On("Height").Return(height + 1)
			blockStore.On("Base").Return(height)
			blockStore.On("LoadBlockMeta", height).Return(&types.BlockMeta{BlockID: state100.LastBlockID,
				Header: types.Header{
					Height:             height,
					Version:            version.Consensus{App: 1},
					ProposerProTxHash:  header101.ProposerProTxHash,
					ValidatorsHash:     header101.ValidatorsHash,
					NextValidatorsHash: header101.ValidatorsHash,
				}})
			blockStore.On("LoadBlockMeta", height+1).Return(&types.BlockMeta{BlockID: state101.LastBlockID, Header: header101})
			blockStore.On("LoadBlock", height+1).Return(&types.Block{Header: header101, LastBlockSeed: seed})
			if seed != nil {
				blockStore.On("SaveBlockSeed", seed).Return(nil).Once()
			}
			_, _, err = sm.Rollback(blockStore, stateStore)
			require.NoError(t, err)
			rolledBack, err := stateStore.Load()
			require.NoError(t, err)
			require.Equal(t, height, rolledBack.LastBlockHeight)
			require.Equal(t, seed != nil, rolledBack.LastBlockSeedRequired)
			blockStore.AssertExpectations(t)
		})
	}
}

func TestBlockStoreKeepsOneSeed(t *testing.T) {
	blocks := store.NewBlockStore(dbm.NewMemDB())
	require.Nil(t, blocks.LoadBlockSeed(1))
	for height := int64(1); height <= 3; height++ {
		seed := &types.BlockSeed{Height: height, Signature: make([]byte, types.SignatureSize)}
		require.NoError(t, blocks.SaveBlockSeed(seed))
		require.Equal(t, seed, blocks.LoadBlockSeed(height))
		require.Nil(t, blocks.LoadBlockSeed(height-1), "the block after it carries it")
	}
}
