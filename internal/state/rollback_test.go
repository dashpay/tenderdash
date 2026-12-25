package state_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	abcimocks "github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/eventbus"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/proxy"
	"github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/rand"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

func TestRollback(t *testing.T) {
	var (
		height     int64 = 100
		nextHeight int64 = 101
	)

	blockStore := &mocks.BlockStore{}
	stateStore := setupStateStore(t, height)
	initialState, err := stateStore.Load()
	require.NoError(t, err)

	// perform the rollback over a version bump
	newParams := types.DefaultConsensusParams()
	newParams.Block.MaxBytes = 1000
	nextState := initialState.Copy()
	nextState.LastBlockHeight = nextHeight
	nextState.LastBlockAppVersion = 11
	nextState.LastBlockID = factory.MakeBlockID()
	nextState.LastAppHash = factory.RandomHash()
	nextState.LastValidators = initialState.Validators
	nextState.ConsensusParams = *newParams
	nextState.LastHeightConsensusParamsChanged = nextHeight + 1
	nextState.LastHeightValidatorsChanged = nextHeight + 1

	// update the state
	require.NoError(t, stateStore.Save(nextState))

	block := &types.BlockMeta{
		BlockID: initialState.LastBlockID,
		Header: types.Header{
			Version:            version.Consensus{Block: version.BlockProtocol, App: initialState.LastBlockAppVersion},
			Height:             initialState.LastBlockHeight,
			AppHash:            factory.RandomHash(),
			LastBlockID:        factory.MakeBlockID(),
			ResultsHash:        initialState.LastResultsHash,
			ProposerProTxHash:  initialState.Validators.Validators[0].ProTxHash,
			ValidatorsHash:     initialState.Validators.Hash(),
			NextValidatorsHash: nextState.Validators.Hash(),
		},
	}
	nextBlock := &types.BlockMeta{
		BlockID: initialState.LastBlockID,
		Header: types.Header{
			Height:            nextState.LastBlockHeight,
			AppHash:           initialState.LastAppHash,
			LastBlockID:       block.BlockID,
			ResultsHash:       nextState.LastResultsHash,
			ProposerProTxHash: nextState.Validators.Validators[1].ProTxHash,
			ValidatorsHash:    nextState.Validators.Hash(),
		},
	}
	blockStore.On("LoadBlockMeta", height).Return(block)
	blockStore.On("LoadBlockMeta", nextHeight).Return(nextBlock)
	blockStore.On("Height").Return(nextHeight)
	blockStore.On("Base").Return(height)

	// rollback the state
	rollbackHeight, rollbackHash, err := state.Rollback(blockStore, stateStore)
	require.NoError(t, err)
	require.EqualValues(t, height, rollbackHeight)
	require.EqualValues(t, initialState.LastAppHash, rollbackHash)
	blockStore.AssertExpectations(t)

	// assert that we've recovered the prior state
	loadedState, err := stateStore.Load()
	require.NoError(t, err)
	require.EqualValues(t, initialState, loadedState)
}

func TestRollbackRestoresLastCommittedAppVersion(t *testing.T) {
	const (
		height     int64  = 100
		nextHeight int64  = 101
		appVer100  uint64 = 7
		appVer101  uint64 = 11
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	blockStore := &mocks.BlockStore{}
	stateStore := setupStateStore(t, height-1)
	state99, err := stateStore.Load()
	require.NoError(t, err)

	// Advance height 99 -> 100 (appVer100) -> 101 (appVer101) via State.Update.
	blockID100 := factory.MakeBlockID()
	header100 := types.Header{
		Version:            version.Consensus{Block: version.BlockProtocol, App: appVer100},
		Height:             height,
		AppHash:            factory.RandomHash(),
		LastBlockID:        state99.LastBlockID,
		ResultsHash:        factory.RandomHash(),
		ProposerProTxHash:  state99.Validators.Validators[0].ProTxHash,
		ValidatorsHash:     state99.Validators.Hash(),
		NextValidatorsHash: state99.Validators.Hash(),
	}
	changes100, err := state99.NewStateChangeset(ctx, state.RoundParams{
		AppHash: factory.RandomHash(),
	})
	require.NoError(t, err)
	state100, err := state99.Update(blockID100, &header100, &changes100)
	require.NoError(t, err)
	require.NoError(t, stateStore.Save(state100))

	blockID101 := factory.MakeBlockID()
	header101 := types.Header{
		Version:            version.Consensus{Block: version.BlockProtocol, App: appVer101},
		Height:             nextHeight,
		AppHash:            state100.LastAppHash,
		LastBlockID:        blockID100,
		ResultsHash:        state100.LastResultsHash,
		ProposerProTxHash:  state100.Validators.Validators[1].ProTxHash,
		ValidatorsHash:     state100.Validators.Hash(),
		NextValidatorsHash: state100.Validators.Hash(),
	}
	changes101, err := state100.NewStateChangeset(ctx, state.RoundParams{
		AppHash: factory.RandomHash(),
	})
	require.NoError(t, err)
	state101, err := state100.Update(blockID101, &header101, &changes101)
	require.NoError(t, err)
	require.NoError(t, stateStore.Save(state101))

	block100 := &types.BlockMeta{BlockID: blockID100, Header: header100}
	block101 := &types.BlockMeta{BlockID: blockID101, Header: header101}
	blockStore.On("LoadBlockMeta", height).Return(block100)
	blockStore.On("LoadBlockMeta", nextHeight).Return(block101)
	blockStore.On("Height").Return(nextHeight)
	blockStore.On("Base").Return(height)

	rollbackHeight, _, err := state.Rollback(blockStore, stateStore)
	require.NoError(t, err)
	require.EqualValues(t, height, rollbackHeight)

	rolledBack, err := stateStore.Load()
	require.NoError(t, err)
	pb, err := rolledBack.ToProto()
	require.NoError(t, err)
	require.EqualValues(t, appVer100, pb.Version.Consensus.App, "rolled-back state must carry block 100's app version")

	// Confirm the next RequestPrepareProposal receives block 100's app version.
	logger := log.NewNopLogger()
	app := abcimocks.NewApplication(t)
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	pool := new(mpmocks.Mempool)
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs(nil), types.WitnessData(nil)).Once()

	var capturedReq *abci.RequestPrepareProposal
	app.On("PrepareProposal", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(1).(*abci.RequestPrepareProposal)
		reqCopy := *req
		if req.Version != nil {
			v := *req.Version
			reqCopy.Version = &v
		}
		capturedReq = &reqCopy
	}).Return(&abci.ResponsePrepareProposal{
		AppHash:    rand.Bytes(crypto.DefaultAppHashSize),
		AppVersion: appVer101,
	}, nil).Once()

	blockExec := state.NewBlockExecutor(
		stateStore,
		proxyApp,
		pool,
		state.EmptyEvidencePool{},
		store.NewBlockStore(dbm.NewMemDB()),
		eventBus,
	)
	proposer := rolledBack.GetProposerFromState(nextHeight, 0)
	_, _, _, err = blockExec.CreateProposalBlock(
		ctx, nextHeight, 0, rolledBack, types.NewCommit(height, 0, blockID100, nil, nil), nil, proposer.ProTxHash, appVer101,
	)
	require.NoError(t, err)
	require.NotNil(t, capturedReq)
	require.NotNil(t, capturedReq.Version)
	require.Equal(t, version.BlockProtocol, capturedReq.Version.Block)
	require.Equal(t, appVer100, capturedReq.Version.App, "RequestPrepareProposal after rollback must convey rolled-back header.Version.App")
}

func TestRollbackNoState(t *testing.T) {
	stateStore := state.NewStore(dbm.NewMemDB())
	blockStore := &mocks.BlockStore{}

	_, _, err := state.Rollback(blockStore, stateStore)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no state found")
}

func TestRollbackNoBlocks(t *testing.T) {
	const height = int64(100)

	stateStore := setupStateStore(t, height)
	blockStore := &mocks.BlockStore{}
	blockStore.On("Height").Return(height)
	blockStore.On("LoadBlockMeta", height).Return(nil)
	blockStore.On("LoadBlockCommit", height-1).Return(&types.Commit{})
	blockStore.On("LoadBlockMeta", height-1).Return(nil)

	_, _, err := state.Rollback(blockStore, stateStore)
	require.Error(t, err)
	require.Contains(t, err.Error(), "block at height 99 not found")
}

func TestRollbackDifferentStateHeight(t *testing.T) {
	const height = int64(100)
	stateStore := setupStateStore(t, height)
	blockStore := &mocks.BlockStore{}
	blockStore.On("Height").Return(height + 2)

	_, _, err := state.Rollback(blockStore, stateStore)
	require.Error(t, err)
	require.Equal(t, err.Error(), "statestore height (100) is not one below or equal to blockstore height (102)")
}

func setupStateStore(t *testing.T, height int64) state.Store {
	stateStore := state.NewStore(dbm.NewMemDB())
	valSet, _ := types.RandValidatorSet(5)

	params := types.DefaultConsensusParams()

	initialState := state.State{
		Version: state.Version{
			Consensus: state.ConsensusVersion{Block: version.BlockProtocol},
			Software:  version.TMCoreSemVer,
		},
		ChainID:                          factory.DefaultTestChainID,
		InitialHeight:                    10,
		LastBlockID:                      factory.MakeBlockID(),
		LastAppHash:                      factory.RandomHash(),
		LastResultsHash:                  factory.RandomHash(),
		LastBlockHeight:                  height,
		LastBlockAppVersion:              7,
		LastValidators:                   valSet,
		Validators:                       valSet.Copy(),
		LastHeightValidatorsChanged:      height + 1,
		ConsensusParams:                  *params,
		LastHeightConsensusParamsChanged: height + 1,
	}
	require.NoError(t, stateStore.Bootstrap(initialState))
	return stateStore
}
