package state_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abciclientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	abci "github.com/dashpay/tenderdash/abci/types"
	abcimocks "github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/crypto/encoding"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/evidence"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/proxy"
	"github.com/dashpay/tenderdash/internal/pubsub"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	sf "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/internal/test/metricspy"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/rand"
	tmstate "github.com/dashpay/tenderdash/proto/tendermint/state"
	tmtypes "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

var (
	testPartSize uint32 = 65536
)

func TestApplyBlock(t *testing.T) {
	app := &testApp{}
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, _ := makeState(t, 1, 1)
	stateStore := sm.NewStore(stateDB)
	// The state is local, so we just take the first proTxHash
	nodeProTxHash := state.Validators.Validators[0].ProTxHash
	ctx = dash.ContextWithProTxHash(ctx, nodeProTxHash)

	app.ValidatorSetUpdate = state.Validators.ABCIEquivalentValidatorUpdates()

	blockStore := store.NewBlockStore(dbm.NewMemDB())
	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything).Return(nil)
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	// Consensus params, version and validators shall be applied in next block.
	consensusParamsBefore := state.ConsensusParams
	validatorsBefore := state.Validators.Hash()

	block, err := sf.MakeBlock(state, 1, new(types.Commit), 2)
	require.NoError(t, err)
	bps, err := block.MakePartSet(testPartSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: bps.Header()}

	state, err = blockExec.ApplyBlock(ctx, state, blockID, block, new(types.Commit), types.VerifiedCommit{})
	require.NoError(t, err)

	// State for next block
	// nextState, err := state.NewStateChangeset(ctx, nil)
	// require.NoError(t, err)
	assert.EqualValues(t, 1, block.Version.App, "App version should not change in current block")
	assert.EqualValues(t, 2, block.ProposedAppVersion, "Block should propose new version")

	assert.Equal(t, consensusParamsBefore.HashConsensusParams(), block.ConsensusHash, "consensus params should change in next block")
	assert.Equal(t, validatorsBefore, block.ValidatorsHash, "validators should change from the next block")

	// TODO check state and mempool
}

// TestFinalizeBlockByzantineValidators ensures we send byzantine validators list.
func TestFinalizeBlockByzantineValidators(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := &testApp{}
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	state, stateDB, privVals := makeState(t, 1, 1)
	stateStore := sm.NewStore(stateDB)
	nodeProTxHash := state.Validators.Validators[0].ProTxHash
	ctx = dash.ContextWithProTxHash(ctx, nodeProTxHash)
	app.ValidatorSetUpdate = state.Validators.ABCIEquivalentValidatorUpdates()

	defaultEvidenceTime := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)
	privVal := privVals[state.Validators.Validators[0].ProTxHash.String()]

	// we don't need to worry about validating the evidence as long as they pass validate basic
	dve, err := types.NewMockDuplicateVoteEvidenceWithValidator(
		ctx,
		3,
		defaultEvidenceTime,
		privVal,
		state.ChainID,
		state.Validators.QuorumType,
		state.Validators.QuorumHash,
	)
	require.NoError(t, err)
	dve.ValidatorPower = types.DefaultDashVotingPower

	ev := []types.Evidence{dve}

	abciMb := []abci.Misbehavior{
		{
			Type:             abci.MisbehaviorType_DUPLICATE_VOTE,
			Height:           3,
			Time:             defaultEvidenceTime,
			Validator:        types.TM2PB.Validator(state.Validators.Validators[0]),
			TotalVotingPower: types.DefaultDashVotingPower,
		},
	}

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.AnythingOfType("int64")).Return(ev, int64(100))
	evpool.On("Update", ctx, mock.AnythingOfType("state.State"), mock.AnythingOfType("types.EvidenceList")).Return()
	evpool.On("CheckEvidence", ctx, mock.AnythingOfType("types.EvidenceList")).Return(nil)
	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything).Return(nil)

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	blockStore := store.NewBlockStore(dbm.NewMemDB())

	blockExec := sm.NewBlockExecutor(stateStore, proxyApp, mp, evpool, blockStore, eventBus)

	block, err := sf.MakeBlock(state, 1, new(types.Commit), 1)
	block.SetDashParams(0, nil, block.ProposedAppVersion, nil)
	require.NoError(t, err)
	block.Evidence = ev
	block.Header.EvidenceHash = block.Evidence.Hash()
	bps, err := block.MakePartSet(testPartSize)
	require.NoError(t, err)

	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: bps.Header()}

	_, err = blockExec.ApplyBlock(ctx, state, blockID, block, new(types.Commit), types.VerifiedCommit{})
	require.NoError(t, err)

	// TODO check state and mempool
	assert.Equal(t, abciMb, app.Misbehavior)
}

func TestProcessProposal(t *testing.T) {
	const (
		height = 1
		// just some arbitrary round, to ensure everything works correctly
		round = int32(12)
	)
	txs := factory.MakeNTxs(height, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := abcimocks.NewApplication(t)
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	state, stateDB, _ := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		new(mpmocks.Mempool),
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	coreChainLockUpdate := types.CoreChainLock{
		CoreBlockHeight: 3000,
		CoreBlockHash:   make([]byte, 32),
		Signature:       make([]byte, bls12381.SignatureSize),
	}

	lastCommit := types.NewCommit(height-1, 0, types.BlockID{}, nil, nil)
	block1, err := sf.MakeBlock(state, height, lastCommit, 1)
	require.NoError(t, err)
	block1.SetCoreChainLock(&coreChainLockUpdate)
	block1.Txs = txs
	txResults := factory.ExecTxResults(txs)
	block1.ResultsHash, err = abci.TxResultsHash(txResults)
	require.NoError(t, err)

	version := block1.Version.ToProto()

	expectedRpp := &abci.RequestProcessProposal{
		Txs:         block1.Txs.ToSliceOfBytes(),
		Hash:        block1.Hash(),
		Height:      block1.Header.Height,
		Round:       round,
		Time:        block1.Header.Time,
		Misbehavior: block1.Evidence.ToABCI(),
		ProposedLastCommit: abci.CommitInfo{
			Round: 0,
			//QuorumHash:
			//BlockSignature:
			//StateSignature:
		},
		CoreChainLockUpdate:   block1.CoreChainLock.ToProto(),
		CoreChainLockedHeight: block1.CoreChainLock.CoreBlockHeight,
		NextValidatorsHash:    block1.NextValidatorsHash,
		ProposerProTxHash:     block1.ProposerProTxHash,
		Version:               &version,
		ProposedAppVersion:    1,
		QuorumHash:            state.Validators.QuorumHash,
	}

	app.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
		AppHash:   block1.AppHash,
		TxResults: txResults,
		Status:    abci.ResponseProcessProposal_ACCEPT,
	}, nil)
	uncommittedState, err := blockExec.ProcessProposal(ctx, block1, sm.BlockWitnesses{}, round, state, true, types.VerifiedCommit{})
	require.NoError(t, err)
	assert.NotZero(t, uncommittedState)
	app.AssertExpectations(t)
	app.AssertCalled(t, "ProcessProposal", ctx, expectedRpp)
}

// TestProcessProposalValidatesBlockBeforeApp checks that a block whose header
// does not follow the committed state is refused as invalid without reaching the
// application, which may fail on it rather than reject it.
func TestProcessProposalValidatesBlockBeforeApp(t *testing.T) {
	state, stateDB, _ := makeState(t, 1, 1)
	// the state after the genesis block, for a proposal that repeats that block
	advanced := state.Copy()
	advanced.LastBlockHeight = state.InitialHeight
	advanced.LastBlockID = factory.MakeBlockID()

	testCases := []struct {
		name   string
		mutate func(*types.Block)
		state  sm.State
		// validate the block against state first, caching its hash
		validateFirst bool
	}{
		{name: "height", mutate: func(b *types.Block) { b.Height++ }, state: state},
		{name: "chain ID", mutate: func(b *types.Block) { b.ChainID = "other-chain" }, state: state},
		{name: "last block ID", mutate: func(b *types.Block) { b.LastBlockID = factory.MakeBlockID() }, state: state},
		{name: "genesis block at the next height", state: advanced, validateFirst: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			app := abcimocks.NewApplication(t)
			app.On("ProcessProposal", mock.Anything, mock.Anything).
				Return(nil, errors.New("application cannot process this block")).Maybe()
			logger := log.NewNopLogger()
			proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
			require.NoError(t, proxyApp.Start(ctx))
			eventBus := eventbus.NewDefault(logger)
			require.NoError(t, eventBus.Start(ctx))
			blockExec := sm.NewBlockExecutor(sm.NewStore(stateDB), proxyApp, new(mpmocks.Mempool),
				sm.EmptyEvidencePool{}, store.NewBlockStore(dbm.NewMemDB()), eventBus)

			block, err := sf.MakeBlock(state, state.InitialHeight, new(types.Commit), 1)
			require.NoError(t, err)
			if tc.validateFirst {
				require.NoError(t, blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{}))
			}
			if tc.mutate != nil {
				tc.mutate(block)
			}

			_, err = blockExec.ProcessProposal(ctx, block, sm.BlockWitnesses{}, 0, tc.state, true, types.VerifiedCommit{})
			require.ErrorAs(t, err, &sm.ErrInvalidBlock{})
			app.AssertNotCalled(t, "ProcessProposal", mock.Anything, mock.Anything)
		})
	}
}

// TestProcessProposalMalformedResponse checks that a malformed response is
// refused with ErrMalformedResponse, which tells it apart from a failed call.
func TestProcessProposalMalformedResponse(t *testing.T) {
	testCases := map[string]func(*abci.ResponseProcessProposal){
		"well-formed":     nil,
		"app hash size":   func(r *abci.ResponseProcessProposal) { r.AppHash = r.AppHash[1:] },
		"tx result count": func(r *abci.ResponseProcessProposal) { r.TxResults = r.TxResults[1:] },
		"unknown status":  func(r *abci.ResponseProcessProposal) { r.Status = abci.ResponseProcessProposal_UNKNOWN },
		"rejected":        func(r *abci.ResponseProcessProposal) { r.Status = abci.ResponseProcessProposal_REJECT },
		"undefined status": func(r *abci.ResponseProcessProposal) {
			r.Status = abci.ResponseProcessProposal_ProposalStatus(7)
		},
		"consensus params update": func(r *abci.ResponseProcessProposal) {
			r.ConsensusParamUpdates = &tmtypes.ConsensusParams{Block: &tmtypes.BlockParams{MaxBytes: -1}}
		},
		"unknown consensus version": func(r *abci.ResponseProcessProposal) {
			r.ConsensusParamUpdates = &tmtypes.ConsensusParams{Version: &tmtypes.VersionParams{
				ConsensusVersion: tmtypes.VersionParams_ConsensusVersion(types.MaxConsensusVersion + 1)}}
		},
		"validator set update": func(r *abci.ResponseProcessProposal) {
			r.ValidatorSetUpdate = &abci.ValidatorSetUpdate{ValidatorUpdates: []abci.ValidatorUpdate{{Power: 100}}}
		},
	}
	// The error keeps the cause reported by the failed check.
	causes := map[string]string{
		"app hash size":             "has wrong size",
		"tx result count":           "tx results when there are",
		"unknown status":            "status UNKNOWN",
		"undefined status":          "status 7",
		"consensus params update":   "block.MaxBytes must be greater than 0",
		"unknown consensus version": "unknown consensus version 4",
		"validator set update":      "without a threshold public key",
	}
	for name, malform := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			state, stateDB, _ := makeState(t, 1, 1)
			block, err := sf.MakeBlock(state, state.InitialHeight, new(types.Commit), 1)
			require.NoError(t, err)
			require.NotEmpty(t, block.Txs)
			resp := &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT,
				AppHash: make([]byte, crypto.DefaultAppHashSize), TxResults: factory.ExecTxResults(block.Txs)}
			if malform != nil {
				malform(resp)
			}
			app := abcimocks.NewApplication(t)
			app.On("ProcessProposal", mock.Anything, mock.Anything).Return(resp, nil).Once()
			logger := log.NewNopLogger()
			proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
			require.NoError(t, proxyApp.Start(ctx))
			eventBus := eventbus.NewDefault(logger)
			require.NoError(t, eventBus.Start(ctx))
			blockExec := sm.NewBlockExecutor(sm.NewStore(stateDB), proxyApp, new(mpmocks.Mempool),
				sm.EmptyEvidencePool{}, store.NewBlockStore(dbm.NewMemDB()), eventBus)

			_, err = blockExec.ProcessProposal(ctx, block, sm.BlockWitnesses{}, 0, state, false, types.VerifiedCommit{})
			if malform == nil {
				require.NoError(t, err)
				return
			}
			if name == "rejected" {
				require.ErrorIs(t, err, sm.ErrBlockRejected)
				require.NotErrorIs(t, err, sm.ErrMalformedResponse)
				return
			}
			require.ErrorIs(t, err, sm.ErrMalformedResponse)
			require.Contains(t, causes, name)
			require.ErrorContains(t, err, causes[name])
		})
	}
}

func TestUpdateConsensusParams(t *testing.T) {
	const (
		height = 1
		round  = int32(12)
	)
	txs := factory.MakeNTxs(height, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := abcimocks.NewApplication(t)
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	state, stateDB, _ := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	pool := new(mpmocks.Mempool)
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		pool,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	lastCommit := types.NewCommit(height-1, 0, types.BlockID{}, nil, nil)
	txResults := factory.ExecTxResults(txs)

	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		TxRecords:             txsToTxRecords(txs),
		AppHash:               rand.Bytes(crypto.DefaultAppHashSize),
		TxResults:             txResults,
		ConsensusParamUpdates: &tmtypes.ConsensusParams{Block: &tmtypes.BlockParams{MaxBytes: 1024 * 1024}},
		AppVersion:            1,
	}, nil).Once()
	prop := state.GetProposerFromState(height, round)
	block1, _, _, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		round,
		state,
		lastCommit,
		prop.ProTxHash,
		1,
	)
	require.NoError(t, err)

	app.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
		AppHash:               block1.AppHash,
		TxResults:             txResults,
		Status:                abci.ResponseProcessProposal_ACCEPT,
		ConsensusParamUpdates: &tmtypes.ConsensusParams{Block: &tmtypes.BlockParams{MaxBytes: 1024 * 1024}},
	}, nil).Once()
	uncommittedState, err := blockExec.ProcessProposal(ctx, block1, sm.BlockWitnesses{}, round, state, true, types.VerifiedCommit{})
	require.NoError(t, err)
	assert.Equal(t, block1.NextConsensusHash, uncommittedState.NextConsensusParams.HashConsensusParams())

	app.AssertExpectations(t)
	app.AssertCalled(t, "ProcessProposal", mock.Anything, mock.Anything)
}

// TestOverrideAppVersion ensures that app_version set in PrepareProposal overrides the one in the block
// and is passed to ProcessProposal.
func TestOverrideAppVersion(t *testing.T) {
	const (
		height     = 1
		round      = int32(12)
		appVersion = uint64(12345)
	)
	txs := factory.MakeNTxs(height, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := abcimocks.NewApplication(t)
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	state, stateDB, _ := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	pool := new(mpmocks.Mempool)
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		pool,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	lastCommit := types.NewCommit(height-1, 0, types.BlockID{}, nil, nil)
	txResults := factory.ExecTxResults(txs)

	// At the initial height there is no previous committed block, so PrepareProposal carries app version 0.
	app.On("PrepareProposal", mock.Anything,
		mock.MatchedBy(func(r *abci.RequestPrepareProposal) bool {
			return r.Version.Block == version.BlockProtocol && r.Version.App == 0
		})).Return(&abci.ResponsePrepareProposal{
		TxRecords:  txsToTxRecords(txs),
		AppHash:    rand.Bytes(crypto.DefaultAppHashSize),
		TxResults:  txResults,
		AppVersion: appVersion,
	}, nil).Once()

	proposer := state.GetProposerFromState(height, round)
	block1, _, _, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		round,
		state,
		lastCommit,
		proposer.ProTxHash,
		1,
	)
	require.NoError(t, err)

	app.On("ProcessProposal", mock.Anything,
		mock.MatchedBy(func(r *abci.RequestProcessProposal) bool {
			return r.Version.App == appVersion
		})).Return(&abci.ResponseProcessProposal{
		AppHash:   block1.AppHash,
		TxResults: txResults,
		Status:    abci.ResponseProcessProposal_ACCEPT,
	}, nil).Once()

	_, err = blockExec.ProcessProposal(ctx, block1, sm.BlockWitnesses{}, round, state, true, types.VerifiedCommit{})
	require.NoError(t, err)
	assert.EqualValues(t, appVersion, block1.Version.App, "App version should be overridden by PrepareProposal")

	// The header takes its app version only from the response, so zero is rejected.
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		TxRecords: txsToTxRecords(txs),
		AppHash:   rand.Bytes(crypto.DefaultAppHashSize),
		TxResults: txResults,
	}, nil).Once()
	_, _, _, err = blockExec.CreateProposalBlock(ctx, height, round, state, lastCommit, proposer.ProTxHash, 1)
	require.ErrorContains(t, err, "app version cannot be 0")

	app.AssertExpectations(t)
}

func TestPrepareProposalVersionApp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		round              int32  = 0
		staleLegacyAppVer  uint64 = 99
		handshakeInfoVer   uint64 = 11
		block1AppVer       uint64 = 5
		block2AppVer       uint64 = 8
		legacyCommittedVer uint64 = 7
	)

	logger := log.NewNopLogger()
	app := abcimocks.NewApplication(t)
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	genesisState, stateDB, _ := makeState(t, 1, 1)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	txs := factory.MakeNTxs(1, 2)
	txResults := factory.ExecTxResults(txs)
	pool := new(mpmocks.Mempool)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		pool,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	// Load a legacy pre-first-block state (LastBlockHeight == 0) that carried a
	// stale nonzero Info app version from an older release.
	legacyPreFirstPB, err := genesisState.ToProto()
	require.NoError(t, err)
	legacyPreFirstPB.Version.Consensus.App = staleLegacyAppVer
	legacyPreFirstBytes, err := legacyPreFirstPB.Marshal()
	require.NoError(t, err)

	var decodedPreFirst tmstate.State
	require.NoError(t, decodedPreFirst.Unmarshal(legacyPreFirstBytes))
	state, err := sm.FromProto(&decodedPreFirst)
	require.NoError(t, err)
	require.EqualValues(t, 0, state.LastBlockHeight)

	// Height 1: no previous committed block -> RequestPrepareProposal.Version.App must be 0.
	var capturedReq1 *abci.RequestPrepareProposal
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()
	app.On("PrepareProposal", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(1).(*abci.RequestPrepareProposal)
		reqCopy := *req
		if req.Version != nil {
			v := *req.Version
			reqCopy.Version = &v
		}
		capturedReq1 = &reqCopy
	}).Return(&abci.ResponsePrepareProposal{
		TxRecords:  txsToTxRecords(txs),
		AppHash:    rand.Bytes(crypto.DefaultAppHashSize),
		TxResults:  txResults,
		AppVersion: block1AppVer,
	}, nil).Once()

	proposer1 := state.GetProposerFromState(1, round)
	block1, _, roundState1, err := blockExec.CreateProposalBlock(
		ctx, 1, round, *state, types.NewCommit(0, 0, types.BlockID{}, nil, nil), proposer1.ProTxHash, handshakeInfoVer,
	)
	require.NoError(t, err)
	require.NotNil(t, capturedReq1)
	require.NotNil(t, capturedReq1.Version)
	assert.Equal(t, version.BlockProtocol, capturedReq1.Version.Block)
	assert.Zero(t, capturedReq1.Version.App, "initial height must convey 0 even after loading stale height-0 state")
	assert.Equal(t, handshakeInfoVer, capturedReq1.ProposedAppVersion)
	assert.Equal(t, block1AppVer, block1.Version.App)

	// Commit block 1 and reload state from persistence.
	updated1, err := state.Update(block1.BlockID(nil), &block1.Header, &roundState1)
	require.NoError(t, err)
	require.NoError(t, stateStore.Save(updated1))
	reloaded1, err := stateStore.Load()
	require.NoError(t, err)

	// Height 2: must convey block 1's committed Header.Version.App (not 0 and not handshakeInfoVer).
	var capturedReq2 *abci.RequestPrepareProposal
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()
	app.On("PrepareProposal", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(1).(*abci.RequestPrepareProposal)
		reqCopy := *req
		if req.Version != nil {
			v := *req.Version
			reqCopy.Version = &v
		}
		capturedReq2 = &reqCopy
	}).Return(&abci.ResponsePrepareProposal{
		TxRecords:  txsToTxRecords(txs),
		AppHash:    rand.Bytes(crypto.DefaultAppHashSize),
		TxResults:  txResults,
		AppVersion: block2AppVer,
	}, nil).Once()

	proposer2 := reloaded1.GetProposerFromState(2, round)
	lastCommit1 := types.NewCommit(1, 0, block1.BlockID(nil), nil, nil)
	block2, _, roundState2, err := blockExec.CreateProposalBlock(
		ctx, 2, round, reloaded1, lastCommit1, proposer2.ProTxHash, handshakeInfoVer,
	)
	require.NoError(t, err)
	require.NotNil(t, capturedReq2)
	require.NotNil(t, capturedReq2.Version)
	assert.Equal(t, version.BlockProtocol, capturedReq2.Version.Block)
	assert.Equal(t, block1AppVer, capturedReq2.Version.App, "height 2 must convey block 1 committed Header.Version.App")
	assert.Equal(t, handshakeInfoVer, capturedReq2.ProposedAppVersion)
	assert.Equal(t, block2AppVer, block2.Version.App)

	// Existing ABCI validation still rejects a zero ResponsePrepareProposal.AppVersion
	// even when RequestPrepareProposal.Version.App is nonzero.
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		TxRecords: txsToTxRecords(txs),
		AppHash:   rand.Bytes(crypto.DefaultAppHashSize),
		TxResults: txResults,
	}, nil).Once()
	_, _, _, err = blockExec.CreateProposalBlock(
		ctx, 2, round, reloaded1, lastCommit1, proposer2.ProTxHash, handshakeInfoVer,
	)
	require.ErrorContains(t, err, "app version cannot be 0")

	// Commit block 2 with bumped app version and confirm height 3 sees block 2's version.
	updated2, err := reloaded1.Update(block2.BlockID(nil), &block2.Header, &roundState2)
	require.NoError(t, err)

	var capturedReq3 *abci.RequestPrepareProposal
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()
	app.On("PrepareProposal", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(1).(*abci.RequestPrepareProposal)
		reqCopy := *req
		if req.Version != nil {
			v := *req.Version
			reqCopy.Version = &v
		}
		capturedReq3 = &reqCopy
	}).Return(&abci.ResponsePrepareProposal{
		TxRecords:  txsToTxRecords(txs),
		AppHash:    rand.Bytes(crypto.DefaultAppHashSize),
		TxResults:  txResults,
		AppVersion: block2AppVer,
	}, nil).Once()

	proposer3 := updated2.GetProposerFromState(3, round)
	_, _, _, err = blockExec.CreateProposalBlock(
		ctx, 3, round, updated2, types.NewCommit(2, 0, block2.BlockID(nil), nil, nil), proposer3.ProTxHash, handshakeInfoVer,
	)
	require.NoError(t, err)
	require.NotNil(t, capturedReq3)
	require.NotNil(t, capturedReq3.Version)
	assert.Equal(t, block2AppVer, capturedReq3.Version.App, "height 3 must convey block 2 committed Header.Version.App")

	// Legacy state persisted after the first commit preserves its stored committed app version.
	legacyPostCommitPB, err := updated1.ToProto()
	require.NoError(t, err)
	legacyPostCommitPB.Version.Consensus.App = legacyCommittedVer
	legacyPostCommitBytes, err := legacyPostCommitPB.Marshal()
	require.NoError(t, err)

	var decodedPostCommit tmstate.State
	require.NoError(t, decodedPostCommit.Unmarshal(legacyPostCommitBytes))
	legacyLoaded, err := sm.FromProto(&decodedPostCommit)
	require.NoError(t, err)

	var capturedLegacyReq *abci.RequestPrepareProposal
	pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil)).Once()
	app.On("PrepareProposal", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		req := args.Get(1).(*abci.RequestPrepareProposal)
		reqCopy := *req
		if req.Version != nil {
			v := *req.Version
			reqCopy.Version = &v
		}
		capturedLegacyReq = &reqCopy
	}).Return(&abci.ResponsePrepareProposal{
		TxRecords:  txsToTxRecords(txs),
		AppHash:    rand.Bytes(crypto.DefaultAppHashSize),
		TxResults:  txResults,
		AppVersion: legacyCommittedVer,
	}, nil).Once()

	_, _, _, err = blockExec.CreateProposalBlock(
		ctx, 2, round, *legacyLoaded, lastCommit1, proposer2.ProTxHash, handshakeInfoVer,
	)
	require.NoError(t, err)
	require.NotNil(t, capturedLegacyReq)
	require.NotNil(t, capturedLegacyReq.Version)
	assert.Equal(t, legacyCommittedVer, capturedLegacyReq.Version.App, "legacy post-commit state must convey its committed app version")

	app.AssertExpectations(t)
}

func TestValidateValidatorUpdates(t *testing.T) {
	pubkey1 := bls12381.GenPrivKey().PubKey()
	pubkey2 := bls12381.GenPrivKey().PubKey()
	pk1, err := encoding.PubKeyToProto(pubkey1)
	assert.NoError(t, err)
	pk2, err := encoding.PubKeyToProto(pubkey2)
	assert.NoError(t, err)

	proTxHash1 := crypto.RandProTxHash()
	proTxHash2 := crypto.RandProTxHash()

	defaultValidatorParams := types.ValidatorParams{
		PubKeyTypes: []string{types.ABCIPubKeyTypeBLS12381},
	}

	addr := types.RandValidatorAddress()

	testCases := []struct {
		name string

		abciUpdates     []abci.ValidatorUpdate
		validatorParams types.ValidatorParams

		shouldErr bool
	}{
		{
			"adding a validator is OK",
			[]abci.ValidatorUpdate{{PubKey: &pk2, Power: 100, ProTxHash: proTxHash2, NodeAddress: addr.String()}},
			defaultValidatorParams,
			false,
		},
		{"adding a validator without address is OK",
			[]abci.ValidatorUpdate{{PubKey: &pk2, Power: 100, ProTxHash: proTxHash2}},
			defaultValidatorParams,
			false,
		},
		{
			"updating a validator is OK",
			[]abci.ValidatorUpdate{{PubKey: &pk1, Power: 100, ProTxHash: proTxHash1, NodeAddress: addr.String()}},
			defaultValidatorParams,
			false,
		},
		{
			"removing a validator is OK",
			[]abci.ValidatorUpdate{{Power: 0, ProTxHash: proTxHash2, NodeAddress: addr.String()}},
			defaultValidatorParams,
			false,
		},
		{
			"adding a validator with negative power results in error",
			[]abci.ValidatorUpdate{{PubKey: &pk2, Power: -100, ProTxHash: proTxHash2, NodeAddress: addr.String()}},
			defaultValidatorParams,
			true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			err := sm.ValidateValidatorUpdates(tc.abciUpdates, tc.validatorParams)
			if tc.shouldErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpdateValidators(t *testing.T) {
	validatorSet, _ := types.RandValidatorSet(4)
	originalProTxHashes := validatorSet.GetProTxHashes()
	addedProTxHashes := crypto.RandProTxHashes(4)
	combinedProTxHashes := append(originalProTxHashes, addedProTxHashes...) //nolint:gocritic
	combinedValidatorSet, _ := types.GenerateValidatorSet(types.NewValSetParam(combinedProTxHashes))
	regeneratedValidatorSet, _ := types.GenerateValidatorSet(types.NewValSetParam(combinedProTxHashes))
	abciRegeneratedValidatorUpdates := regeneratedValidatorSet.ABCIEquivalentValidatorUpdates()
	removedProTxHashes := combinedValidatorSet.GetProTxHashes()[0 : len(combinedProTxHashes)-2] // these are sorted
	removedValidatorSet, _ := types.GenerateValidatorSet(types.NewValSetParam(
		removedProTxHashes,
	)) // size 6
	abciRemovalValidatorUpdates := removedValidatorSet.ABCIEquivalentValidatorUpdates()
	abciRemovalValidatorUpdates.ValidatorUpdates = append(
		abciRemovalValidatorUpdates.ValidatorUpdates,
		abciRegeneratedValidatorUpdates.ValidatorUpdates[6:]...)
	abciRemovalValidatorUpdates.ValidatorUpdates[6].Power = 0
	abciRemovalValidatorUpdates.ValidatorUpdates[7].Power = 0

	pubkeyRemoval := bls12381.GenPrivKey().PubKey()
	pk, err := encoding.PubKeyToProto(pubkeyRemoval)
	require.NoError(t, err)

	testCases := []struct {
		name string

		currentSet               *types.ValidatorSet
		abciUpdates              *abci.ValidatorSetUpdate
		thresholdPublicKeyUpdate crypto.PubKey

		resultingSet *types.ValidatorSet
		shouldErr    bool
	}{
		{
			"adding a validator set is OK",
			validatorSet,
			combinedValidatorSet.ABCIEquivalentValidatorUpdates(),
			combinedValidatorSet.ThresholdPublicKey,
			combinedValidatorSet,
			false,
		},
		{
			"updating a validator set is OK",
			combinedValidatorSet,
			regeneratedValidatorSet.ABCIEquivalentValidatorUpdates(),
			regeneratedValidatorSet.ThresholdPublicKey,
			regeneratedValidatorSet,
			false,
		},
		{
			"removing a validator is OK",
			regeneratedValidatorSet,
			abciRemovalValidatorUpdates,
			removedValidatorSet.ThresholdPublicKey,
			removedValidatorSet,
			false,
		},
		{
			"removing a non-existing validator results in error",
			removedValidatorSet,
			&abci.ValidatorSetUpdate{
				ValidatorUpdates: []abci.ValidatorUpdate{
					{ProTxHash: crypto.RandProTxHash(), Power: 0},
				},
				ThresholdPublicKey: pk,
				QuorumHash:         removedValidatorSet.QuorumHash,
			},
			removedValidatorSet.ThresholdPublicKey,
			removedValidatorSet,
			true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			updates, _, _, err := types.PB2TM.ValidatorUpdatesFromValidatorSet(tc.abciUpdates)
			assert.NoError(t, err)
			err = tc.currentSet.UpdateWithChangeSet(
				updates,
				tc.thresholdPublicKeyUpdate,
				crypto.RandQuorumHash(),
			)
			if tc.shouldErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				require.Equal(t, tc.resultingSet.Size(), tc.currentSet.Size())

				assert.Equal(t, tc.resultingSet.TotalVotingPower(), tc.currentSet.TotalVotingPower())

				assert.Equal(t, tc.resultingSet.Validators[0].ProTxHash, tc.currentSet.Validators[0].ProTxHash)
				if tc.resultingSet.Size() > 1 {
					assert.Equal(t, tc.resultingSet.Validators[1].ProTxHash, tc.currentSet.Validators[1].ProTxHash)
				}
			}
		})
	}
}

// TestFinalizeBlockReturnsProposeNextBlockImmediately ensures the application's
// propose_next_block_immediately hint is handed back to the caller of FinalizeBlock.
func TestFinalizeBlockReturnsProposeNextBlockImmediately(t *testing.T) {
	for _, hint := range []bool{false, true} {
		t.Run(fmt.Sprintf("hint=%v", hint), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			app := &testApp{ProposeNextBlockImmediately: hint}
			logger := log.NewNopLogger()
			cc := abciclient.NewLocalClient(logger, app)
			proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
			require.NoError(t, proxyApp.Start(ctx))

			state, stateDB, _ := makeState(t, 1, 1)
			stateStore := sm.NewStore(stateDB)
			blockStore := store.NewBlockStore(dbm.NewMemDB())
			nodeProTxHash := state.Validators.Validators[0].ProTxHash
			ctx = dash.ContextWithProTxHash(ctx, nodeProTxHash)

			mp := &mpmocks.Mempool{}
			mp.On("Lock").Return()
			mp.On("Unlock").Return()
			mp.On("FlushAppConn", mock.Anything).Return(nil)
			mp.On("Update",
				mock.Anything,
				mock.Anything,
				mock.Anything,
				mock.Anything,
				mock.Anything,
				mock.Anything,
				mock.Anything,
				mock.Anything).Return(nil)
			mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs{}, types.WitnessData(nil))

			eventBus := eventbus.NewDefault(logger)
			require.NoError(t, eventBus.Start(ctx))

			blockExec := sm.NewBlockExecutor(
				stateStore,
				proxyApp,
				mp,
				sm.EmptyEvidencePool{},
				blockStore,
				eventBus,
			)

			block, _, uncommittedState, err := blockExec.CreateProposalBlock(
				ctx,
				1,
				0,
				state,
				types.NewCommit(state.LastBlockHeight, 0, state.LastBlockID, nil, nil),
				nodeProTxHash,
				1,
			)
			require.NoError(t, err)

			_, resp, err := blockExec.FinalizeBlock(ctx, state, uncommittedState, block.BlockID(nil), block, new(types.Commit), types.VerifiedCommit{})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, hint, resp.ProposeNextBlockImmediately)
		})
	}
}

// TestFinalizeBlockValidatorUpdates ensures we update validator set and send an event.
func TestFinalizeBlockValidatorUpdates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := &testApp{}
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	state, stateDB, _ := makeState(t, 1, 1)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	nodeProTxHash := state.Validators.Validators[0].ProTxHash
	ctx = dash.ContextWithProTxHash(ctx, nodeProTxHash)

	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything).Return(nil)
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs{}, types.WitnessData(nil))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	updatesSub, err := eventBus.SubscribeWithArgs(ctx, pubsub.SubscribeArgs{
		ClientID: "TestFinalizeBlockValidatorUpdates",
		Query:    types.EventQueryValidatorSetUpdates,
	})
	require.NoError(t, err)

	vals := state.Validators
	proTxHashes := vals.GetProTxHashes()

	addProTxHash := crypto.RandProTxHash()

	fmt.Printf("old: %x, new: %x\n", proTxHashes[0], addProTxHash)

	proTxHashes = append(proTxHashes, addProTxHash)
	newVals, _ := types.GenerateValidatorSet(types.NewValSetParam(proTxHashes))
	var pos int
	for i, proTxHash := range newVals.GetProTxHashes() {
		if bytes.Equal(proTxHash.Bytes(), addProTxHash.Bytes()) {
			pos = i
		}
	}

	// Ensure new validators have some node addresses set
	for _, validator := range newVals.Validators {
		if validator.NodeAddress.Zero() {
			validator.NodeAddress = types.RandValidatorAddress()
		}
	}

	app.ValidatorSetUpdate = newVals.ABCIEquivalentValidatorUpdates()

	const round = 0

	block, _, uncommittedState, err := blockExec.CreateProposalBlock(
		ctx,
		1,
		round,
		state,
		types.NewCommit(state.LastBlockHeight, 0, state.LastBlockID, nil, nil),
		proTxHashes[0],
		1,
	)
	require.NoError(t, err)
	blockID := block.BlockID(nil)
	require.NoError(t, err)
	state, _, err = blockExec.FinalizeBlock(ctx, state, uncommittedState, blockID, block, new(types.Commit), types.VerifiedCommit{})
	require.NoError(t, err)

	require.Nil(t, err)
	// test new validator was added to NextValidators
	if assert.Equal(t, state.LastValidators.Size()+1, state.Validators.Size()) {
		idx, _ := state.Validators.GetByProTxHash(addProTxHash)
		if idx < 0 {
			t.Fatalf("can't find proTxHash %v in the set %v", addProTxHash, state.Validators)
		}
	}

	// test we threw an event
	ctx, cancel = context.WithTimeout(ctx, 1*time.Second)
	defer cancel()
	msg, err := updatesSub.Next(ctx)
	require.NoError(t, err)
	event, ok := msg.Data().(types.EventDataValidatorSetUpdate)
	require.True(t, ok, "Expected event of type EventDataValidatorSetUpdate, got %T", msg.Data())
	assert.Len(t, event.QuorumHash, crypto.QuorumHashSize)
	if assert.NotEmpty(t, event.ValidatorSetUpdates) {
		assert.Equal(t, addProTxHash, event.ValidatorSetUpdates[pos].ProTxHash)
		assert.EqualValues(
			t,
			types.DefaultDashVotingPower,
			event.ValidatorSetUpdates[pos].VotingPower,
		)
	}
}

// TestFinalizeBlockValidatorUpdatesResultingInEmptySet checks that processing validator updates that
// would result in empty set causes no panic, an error is raised and NextValidators is not updated
func TestFinalizeBlockValidatorUpdatesResultingInEmptySet(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := &testApp{}
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, _ := makeState(t, 1, 1)
	nodeProTxHash := state.Validators.Validators[0].ProTxHash
	ctx = dash.ContextWithProTxHash(ctx, nodeProTxHash)
	stateStore := sm.NewStore(stateDB)
	proTxHash := state.Validators.Validators[0].ProTxHash
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		new(mpmocks.Mempool),
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	block, err := sf.MakeBlock(state, 1, new(types.Commit), 1)
	require.NoError(t, err)
	bps, err := block.MakePartSet(testPartSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: bps.Header()}

	publicKey, err := encoding.PubKeyToProto(bls12381.GenPrivKey().PubKey())
	require.NoError(t, err)
	// Remove the only validator
	validatorUpdates := []abci.ValidatorUpdate{
		{ProTxHash: proTxHash, Power: 0},
	}
	// the quorum hash needs to be the same
	// because we are providing an update removing a member from a known quorum, not changing the quorum
	app.ValidatorSetUpdate = &abci.ValidatorSetUpdate{
		ValidatorUpdates:   validatorUpdates,
		ThresholdPublicKey: publicKey,
		QuorumHash:         state.Validators.QuorumHash,
	}

	assert.NotPanics(t, func() {
		state, err = blockExec.ApplyBlock(ctx, state, blockID, block, new(types.Commit), types.VerifiedCommit{})
	})
	assert.NotNil(t, err)
	assert.NotEmpty(t, state.Validators.Validators)
}

func TestEmptyPrepareProposal(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
	state, stateDB, privVals := makeState(t, 1, height)
	app := abcimocks.NewApplication(t)

	reqPrepProposalMatch := mock.MatchedBy(func(req *abci.RequestPrepareProposal) bool {
		return len(req.QuorumHash) > 0 &&
			bytes.Equal(req.QuorumHash, state.Validators.QuorumHash) &&
			req.Height == height
	})

	app.On("PrepareProposal", mock.Anything, reqPrepProposalMatch).Return(&abci.ResponsePrepareProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
	}, nil)
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	stateStore := sm.NewStore(stateDB)
	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything).Return(nil)
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs{}, types.WitnessData(nil))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		nil,
		eventBus,
	)
	proposer := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)
	_, _, _, err = blockExec.CreateProposalBlock(ctx, height, 0, state, commit, proposer.ProTxHash, 0)
	require.NoError(t, err)
}

// TestPrepareProposalErrorOnNonExistingRemoved tests that the block creation logic returns
// an error if the ResponsePrepareProposal returned from the application marks
//
//	a transaction as REMOVED that was not present in the original proposal.
func TestPrepareProposalErrorOnNonExistingRemoved(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs{}, types.WitnessData(nil))

	app := abcimocks.NewApplication(t)

	// create an invalid ResponsePrepareProposal
	rpp := &abci.ResponsePrepareProposal{
		TxRecords: []*abci.TxRecord{
			{
				Action: abci.TxRecord_REMOVED,
				Tx:     []byte("new tx"),
			},
		},
		TxResults:  []*abci.ExecTxResult{{}},
		AppHash:    make([]byte, crypto.DefaultAppHashSize),
		AppVersion: 1,
	}
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(rpp, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	proposer := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)
	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, proposer.ProTxHash, 0)
	require.ErrorContains(t, err, "new transaction incorrectly marked as removed")
	require.Nil(t, block)

	mp.AssertExpectations(t)
}

// TestPrepareProposalRemoveTxs tests that any transactions marked as REMOVED
// are not included in the block produced by CreateProposalBlock. The test also
// ensures that any transactions removed are also removed from the mempool.
func TestPrepareProposalRemoveTxs(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	txs := factory.MakeNTxs(height, 10)
	// 2 first transactions will be removed, so results only contain info about 8 txs
	txResults := factory.ExecTxResults(txs[2:])
	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil))

	trs := txsToTxRecords(txs)
	trs[0].Action = abci.TxRecord_REMOVED
	trs[1].Action = abci.TxRecord_REMOVED
	mp.On("RemoveTxByKey", mock.Anything).Return(nil).Twice()

	app := abcimocks.NewApplication(t)
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		TxRecords:  trs,
		TxResults:  txResults,
		AppHash:    make([]byte, crypto.DefaultAppHashSize),
		AppVersion: 1,
	}, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	val := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)
	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, val.ProTxHash, 0)
	require.NoError(t, err)
	require.Len(t, block.Data.Txs.ToSliceOfBytes(), len(trs)-2)

	require.Equal(t, -1, block.Data.Txs.Index(types.Tx(trs[0].Tx)))
	require.Equal(t, -1, block.Data.Txs.Index(types.Tx(trs[1].Tx)))

	mp.AssertCalled(t, "RemoveTxByKey", types.Tx(trs[0].Tx).Key())
	mp.AssertCalled(t, "RemoveTxByKey", types.Tx(trs[1].Tx).Key())
	mp.AssertExpectations(t)
}

// TestPrepareProposalDelayedTxs tests that any transactions marked as DELAYED
// are not included in the block produced by CreateProposalBlock. The test also
// ensures that delayed transactions are NOT removed from the mempool.
func TestPrepareProposalDelayedTxs(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	txs := factory.MakeNTxs(height, 10)
	// 2 first transactions will be removed, so results only contain info about 8 txs
	txResults := factory.ExecTxResults(txs[2:])
	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil))

	trs := txsToTxRecords(txs)
	trs[0].Action = abci.TxRecord_DELAYED
	trs[1].Action = abci.TxRecord_DELAYED

	app := abcimocks.NewApplication(t)
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		TxRecords:  trs,
		TxResults:  txResults,
		AppHash:    make([]byte, crypto.DefaultAppHashSize),
		AppVersion: 1,
	}, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	val := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)
	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, val.ProTxHash, 0)
	require.NoError(t, err)
	require.Len(t, block.Data.Txs.ToSliceOfBytes(), len(trs)-2)

	require.Equal(t, -1, block.Data.Txs.Index(types.Tx(trs[0].Tx)))
	require.Equal(t, -1, block.Data.Txs.Index(types.Tx(trs[1].Tx)))

	mp.AssertExpectations(t)
}

// TestPrepareProposalAddedTxsIncluded tests that any transactions marked as ADDED
// in the prepare proposal response are included in the block.
func TestPrepareProposalAddedTxsIncluded(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	txs := factory.MakeNTxs(height, 10)
	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs[2:], types.WitnessData(nil))

	trs := txsToTxRecords(txs)
	trs[0].Action = abci.TxRecord_ADDED
	trs[1].Action = abci.TxRecord_ADDED

	txres := factory.ExecTxResults(txs)

	app := abcimocks.NewApplication(t)
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		AppHash:    make([]byte, crypto.DefaultAppHashSize),
		TxRecords:  trs,
		TxResults:  txres,
		AppVersion: 1,
	}, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	proposer := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)
	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, proposer.ProTxHash, 0)
	require.NoError(t, err)

	require.Equal(t, txs[0], block.Data.Txs[0])
	require.Equal(t, txs[1], block.Data.Txs[1])

	mp.AssertExpectations(t)
}

// TestPrepareProposalReorderTxs tests that CreateBlock produces a block with transactions
// in the order matching the order they are returned from PrepareProposal.
func TestPrepareProposalReorderTxs(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	txs := factory.MakeNTxs(height, 10)
	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil))

	trs := txsToTxRecords(txs)
	trs = trs[2:]
	trs = append(trs[len(trs)/2:], trs[:len(trs)/2]...)

	txresults := factory.ExecTxResults(txs)
	txresults = txresults[2:]
	txresults = append(txresults[len(txresults)/2:], txresults[:len(txresults)/2]...)

	app := abcimocks.NewApplication(t)
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		AppHash:    make([]byte, crypto.DefaultAppHashSize),
		TxRecords:  trs,
		TxResults:  txresults,
		AppVersion: 1,
	}, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	proposer := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)
	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, proposer.ProTxHash, 0)
	require.NoError(t, err)
	for i, tx := range block.Data.Txs {
		require.Equal(t, types.Tx(trs[i].Tx), tx)
	}

	mp.AssertExpectations(t)

}

// TestPrepareProposalErrorOnTooManyTxs tests that the block creation logic returns
// an error if the ResponsePrepareProposal returned from the application is invalid.
func TestPrepareProposalErrorOnTooManyTxs(t *testing.T) {
	const (
		height           = 2
		bytesPerTx int64 = 3
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	// limit max block size
	state.ConsensusParams.Block.MaxBytes = 60 * 1024
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)

	maxDataBytes, err := types.MaxDataBytes(state.ConsensusParams.Block.MaxBytes, commit, 0, 0)
	require.NoError(t, err)
	txs := factory.MakeNTxs(height, maxDataBytes/bytesPerTx+2) // +2 so that tx don't fit
	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil))

	trs := txsToTxRecords(txs)

	app := abcimocks.NewApplication(t)
	app.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		TxRecords:  trs,
		TxResults:  factory.ExecTxResults(txs),
		AppHash:    make([]byte, crypto.DefaultAppHashSize),
		AppVersion: 1,
	}, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err = proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	proposer := state.Validators.GetByIndex(0)

	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, proposer.ProTxHash, 0)
	require.ErrorContains(t, err, "transaction data size exceeds maximum")
	require.Nil(t, block, "")

	mp.AssertExpectations(t)
}

// TestPrepareProposalErrorOnPrepareProposalError tests when the client returns an error
// upon calling PrepareProposal on it.
func TestPrepareProposalErrorOnPrepareProposalError(t *testing.T) {
	const height = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, height)
	stateStore := sm.NewStore(stateDB)

	evpool := &mocks.EvidencePool{}
	evpool.On("PendingEvidence", mock.Anything).Return([]types.Evidence{}, int64(0))

	txs := factory.MakeNTxs(height, 10)
	mp := &mpmocks.Mempool{}
	mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(txs, types.WitnessData(nil))

	cm := &abciclientmocks.Client{}
	cm.On("IsRunning").Return(true)
	cm.On("Error").Return(nil)
	cm.On("Start", mock.Anything).Return(nil).Once()
	cm.On("Wait").Return(nil).Once()
	cm.On("PrepareProposal", mock.Anything, mock.Anything).Return(nil, errors.New("an injected error")).Once()

	proxyApp := proxy.New(cm, logger, proxy.NopMetrics())
	err := proxyApp.Start(ctx)
	require.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		nil,
		eventBus,
	)
	val := state.Validators.GetByIndex(0)
	commit, _ := makeValidCommit(ctx, t, height, types.BlockID{}, state.Validators, privVals)

	block, _, _, err := blockExec.CreateProposalBlock(ctx, height, 0, state, commit, val.ProTxHash, 0)
	require.Nil(t, block)
	require.ErrorContains(t, err, "an injected error")

	mp.AssertExpectations(t)
}

// ExtendVote panics on an undefined vote-extension type, and that is deliberate:
// the response comes from our own ABCI application, not from a peer, so a type
// outside the enum is a local app/tenderdash mismatch rather than a network
// fault. Panicking gives the strongest possible signal instead of letting the
// mismatch silently degrade consensus. This test pins that contract so the
// behavior cannot be softened by accident.
func TestExtendVotePanicsOnUnknownExtensionType(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const height = int64(1)
	logger := log.NewNopLogger()
	state, stateDB, _ := makeState(t, 1, int(height))
	stateStore := sm.NewStore(stateDB)

	app := abcimocks.NewApplication(t)
	app.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
		VoteExtensions: []*abci.ExtendVoteExtension{{
			Type:      tmtypes.VoteExtensionType(42),
			Extension: []byte("extension"),
		}},
	}, nil)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		&mpmocks.Mempool{},
		sm.EmptyEvidencePool{},
		nil,
		eventBus,
	)

	vote := &types.Vote{
		Type:               tmtypes.PrecommitType,
		Height:             height,
		Round:              0,
		ValidatorProTxHash: state.Validators.Validators[0].ProTxHash,
		ValidatorIndex:     0,
		BlockID:            types.BlockID{Hash: crypto.Checksum([]byte("block"))},
	}

	require.Panics(t, func() {
		blockExec.ExtendVote(ctx, vote)
	}, "an undefined extension type from our own application must fail loudly, not be accepted")
}

func txsToTxRecords(txs []types.Tx) []*abci.TxRecord {
	trs := make([]*abci.TxRecord, len(txs))
	for i, tx := range txs {
		trs[i] = &abci.TxRecord{
			Action: abci.TxRecord_UNMODIFIED,
			Tx:     tx,
		}
	}
	return trs
}

// TestApplyBlockValidatesBlock pins the invariant that ApplyBlock rejects an
// invalid block.
//
// ApplyBlock calls ProcessProposal with verify=false and relies solely on the
// ValidateBlockWithRoundState inside FinalizeBlock. That coupling is invisible
// from either function on its own, so removing FinalizeBlock's validation as
// "redundant" would silently leave the block sync apply path with no validation
// at all. This test fails if that happens.
func TestApplyBlockValidatesBlock(t *testing.T) {
	app := &testApp{}
	logger := log.NewNopLogger()
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, _ := makeState(t, 1, 1)
	stateStore := sm.NewStore(stateDB)
	nodeProTxHash := state.Validators.Validators[0].ProTxHash
	ctx = dash.ContextWithProTxHash(ctx, nodeProTxHash)
	app.ValidatorSetUpdate = state.Validators.ABCIEquivalentValidatorUpdates()

	blockStore := store.NewBlockStore(dbm.NewMemDB())
	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	blockExec := sm.NewBlockExecutor(stateStore, proxyApp, mp, sm.EmptyEvidencePool{}, blockStore, eventBus)

	block, err := sf.MakeBlock(state, 1, new(types.Commit), 2)
	require.NoError(t, err)
	// corrupt a header field that ValidateBlockWithRoundState checks against the
	// round state, so only that validation can catch it
	block.AppHash = rand.Bytes(crypto.DefaultAppHashSize)
	bps, err := block.MakePartSet(testPartSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: block.Hash(), PartSetHeader: bps.Header()}

	_, err = blockExec.ApplyBlock(ctx, state, blockID, block, new(types.Commit), types.VerifiedCommit{})
	require.Error(t, err, "ApplyBlock must reject a block that fails validation")
	require.ErrorAs(t, err, &sm.ErrInvalidBlock{})

	// and it must be rejected before the state store is advanced
	loaded, err := stateStore.Load()
	require.NoError(t, err)
	require.Equal(t, state.LastBlockHeight, loaded.LastBlockHeight,
		"an invalid block must not advance the state store")
}

// badCommitSignature is what ValidatorSet.VerifyCommit reports for a forged threshold
// signature. ErrInvalidBlock does not unwrap, so tests match it by message.
const badCommitSignature = "invalid commit signatures for quorum"

// verifiedCommitFixture drives a real BlockExecutor through height 1 so height 2
// carries a genuine BLS LastCommit, then returns everything a test of the
// commit verification flow needs.
type verifiedCommitFixture struct {
	ctx       context.Context
	app       *testApp
	blockExec *sm.BlockExecutor
	// skipped counts the LastCommit verifications the executor skipped
	skipped *metricspy.Counter
	// state after height 1 is applied; the state height 2 validates against
	state sm.State
	// block ID and commit for height 1, as block sync would hand to the applier
	blockID types.BlockID
	commit  *types.Commit
	// height 2 block whose LastCommit is commit
	block *types.Block
	// state height 1 was verified against (Validators is the signing set)
	verifiedAgainst sm.State
	privVals        map[string]types.PrivValidator
}

func newVerifiedCommitFixture(t *testing.T) verifiedCommitFixture {
	t.Helper()
	app := &testApp{}
	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 2, 1)
	stateStore := sm.NewStore(stateDB)
	ctx = dash.ContextWithProTxHash(ctx, state.Validators.Validators[0].ProTxHash)
	app.ValidatorSetUpdate = state.Validators.ABCIEquivalentValidatorUpdates()

	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	skipped := metricspy.NewCounter()
	execMetrics := sm.NopMetrics()
	execMetrics.LastCommitVerificationSkipped = skipped
	blockExec := sm.NewBlockExecutor(stateStore, proxyApp, mp, sm.EmptyEvidencePool{},
		store.NewBlockStore(dbm.NewMemDB()), eventBus, sm.BockExecWithMetrics(execMetrics))

	genesis := state
	proposer := state.GetProposerFromState(1, 0).ProTxHash
	// makeAndCommitGoodBlock validates through this executor and populates its
	// per-height cache; FinalizeBlock resets it, so height 2 validates for real.
	state, blockID, commit := makeAndCommitGoodBlock(ctx, t, state, 1, new(types.Commit), proposer, blockExec, privVals, nil, 0)

	f := verifiedCommitFixture{
		ctx:             ctx,
		app:             app,
		blockExec:       blockExec,
		skipped:         skipped,
		state:           state,
		blockID:         blockID,
		commit:          commit,
		verifiedAgainst: genesis,
		privVals:        privVals,
	}
	f.block = f.blockWith(commit)
	return f
}

// verify runs commit through the executor as block sync does when it applies
// the height 1 block, and returns the verification the executor hands back.
func (f verifiedCommitFixture) verify(commit *types.Commit) (types.VerifiedCommit, error) {
	return f.blockExec.VerifyCommit(f.verifiedAgainst, f.blockID, 1, commit)
}

// blockWith builds the height 2 block carrying lastCommit, ready for ApplyBlock.
func (f verifiedCommitFixture) blockWith(lastCommit *types.Commit) *types.Block {
	proposer := f.state.GetProposerFromState(2, 0).ProTxHash
	block := f.state.MakeBlock(2, factory.MakeNTxs(2, 10), lastCommit, nil, proposer, 0)
	block.ResultsHash, _ = abci.TxResultsHash(factory.ExecTxResults(block.Txs))
	return block
}

// applyNext runs the height 2 block carrying lastCommit through ApplyBlock,
// offering lastCommitVerified as the verification of that LastCommit, and
// returns the resulting error.
func (f verifiedCommitFixture) applyNext(
	t *testing.T,
	lastCommit *types.Commit,
	lastCommitVerified types.VerifiedCommit,
) error {
	t.Helper()
	block := f.blockWith(lastCommit)
	bps, err := block.MakePartSet(testPartSize)
	require.NoError(t, err)
	_, err = f.blockExec.ApplyBlock(f.ctx, f.state, block.BlockID(bps), block, new(types.Commit), lastCommitVerified)
	return err
}

// genuineCommit signs a commit for an unrelated block at height with the
// fixture's validators: one that passes verification but is not the commit
// under test.
func (f verifiedCommitFixture) genuineCommit(t *testing.T, height int64) (types.BlockID, *types.Commit) {
	t.Helper()
	blockID := factory.MakeBlockID()
	commit, _ := makeValidCommit(f.ctx, t, height, blockID, f.verifiedAgainst.Validators, f.privVals)
	return blockID, commit
}

// cloneCommit returns a commit with the same fields and no cached hash, so a
// test can mutate it without touching the fixture's copy.
func cloneCommit(c *types.Commit) *types.Commit {
	return &types.Commit{
		Height:                  c.Height,
		Round:                   c.Round,
		BlockID:                 c.BlockID.Copy(),
		QuorumHash:              bytes.Clone(c.QuorumHash),
		ThresholdBlockSignature: bytes.Clone(c.ThresholdBlockSignature),
		ThresholdVoteExtensions: slices.Clone(c.ThresholdVoteExtensions),
	}
}

// forgedCommit returns a copy of commit with a corrupted threshold signature.
func forgedCommit(commit *types.Commit) *types.Commit {
	c := cloneCommit(commit)
	c.ThresholdBlockSignature[0] ^= 0xff
	return c
}

// TestVerifyCommitReturnsVerification checks that the executor hands back a
// verification only for a commit it accepted, and that validating the next
// block skips the LastCommit threshold verification only when the verification
// it is offered covers that exact commit. What "exactly" means input by input
// is pinned in the types package; this checks the executor honors it.
func TestVerifyCommitReturnsVerification(t *testing.T) {
	t.Run("state without validators cannot verify", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		noVals := f.verifiedAgainst.Copy()
		noVals.Validators = nil
		verified, err := f.blockExec.VerifyCommit(noVals, f.blockID, 1, f.commit)
		require.Error(t, err)
		require.Equal(t, types.VerifiedCommit{}, verified)
	})

	t.Run("rejected commit yields no verification", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		verified, err := f.verify(forgedCommit(f.commit))
		require.ErrorContains(t, err, badCommitSignature)
		require.Equal(t, types.VerifiedCommit{}, verified)
	})

	t.Run("covering verification skips the LastCommit check", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		verified, err := f.verify(f.commit)
		require.NoError(t, err)
		// verified against height 1's Validators, validated against height 2's
		// LastValidators: the same quorum held by a different object
		require.NotSame(t, f.verifiedAgainst.Validators, f.state.LastValidators)
		require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, f.block, verified))
		require.Equal(t, 1.0, f.skipped.Value())
	})

	t.Run("zero verification verifies in full", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, f.block, types.VerifiedCommit{}))
		require.Equal(t, 0.0, f.skipped.Value(), "nothing was verified, so nothing may be skipped")
	})

	t.Run("verification of another commit verifies in full", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		otherBlockID, otherCommit := f.genuineCommit(t, 1)
		other, err := f.blockExec.VerifyCommit(f.verifiedAgainst, otherBlockID, 1, otherCommit)
		require.NoError(t, err)
		require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, f.block, other))
		require.Equal(t, 0.0, f.skipped.Value())
	})

	t.Run("verification does not cover a forged LastCommit", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		verified, err := f.verify(f.commit)
		require.NoError(t, err)
		err = f.blockExec.ValidateBlock(f.ctx, f.state, f.blockWith(forgedCommit(f.commit)), verified)
		require.ErrorContains(t, err, badCommitSignature)
		require.Equal(t, 0.0, f.skipped.Value())
	})
}

// TestApplyBlockSkipsVerifiedLastCommit checks the ApplyBlock flow: with the
// verification of the commit it just verified, ApplyBlock for the next block
// does not threshold-verify that commit again, while a LastCommit the
// verification does not cover is verified — and rejected when forged. Block
// sync does not call ApplyBlock; TestBlockApplierSkipsTheLastCommitItVerified
// pins its flow.
func TestApplyBlockSkipsVerifiedLastCommit(t *testing.T) {
	t.Run("verified commit is not re-verified", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		verified, err := f.verify(f.commit)
		require.NoError(t, err)
		require.NoError(t, f.applyNext(t, f.commit, verified))
		// once in validateBlock and once in ValidateBlockWithRoundState: the two
		// threshold verifications ApplyBlock would otherwise run on LastCommit
		require.Equal(t, 2.0, f.skipped.Value(),
			"a commit the verification covers must not be verified again")
	})

	t.Run("genuine commit passes without a verification", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		require.NoError(t, f.applyNext(t, f.commit, types.VerifiedCommit{}))
		require.Equal(t, 0.0, f.skipped.Value(), "nothing was verified, so nothing may be skipped")
	})

	t.Run("unverified forged commit is rejected", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		err := f.applyNext(t, forgedCommit(f.commit), types.VerifiedCommit{})
		require.ErrorAs(t, err, &sm.ErrInvalidBlock{})
		require.ErrorContains(t, err, badCommitSignature)
		require.Equal(t, 0.0, f.skipped.Value())
	})

	t.Run("verification of the genuine commit does not cover a forged one", func(t *testing.T) {
		f := newVerifiedCommitFixture(t)
		verified, err := f.verify(f.commit)
		require.NoError(t, err)
		require.ErrorContains(t, f.applyNext(t, forgedCommit(f.commit), verified), badCommitSignature)
		require.Equal(t, 0.0, f.skipped.Value())
	})
}
func TestEvidenceModeChangesOnlyOnCommit(t *testing.T) {
	for _, limits := range [][2]int64{{0, 1000}, {1000, 0}} {
		t.Run(fmt.Sprintf("%d_to_%d", limits[0], limits[1]), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			logger := log.NewNopLogger()
			app := abcimocks.NewApplication(t)
			client := abciclient.NewLocalClient(logger, app)
			proxyApp := proxy.New(client, logger, proxy.NopMetrics())
			require.NoError(t, proxyApp.Start(ctx))
			state, db, _ := makeState(t, 1, 1)
			state.ConsensusParams.Evidence.MaxBytes = limits[0]
			stateStore := sm.NewStore(db)
			blocks := store.NewBlockStore(dbm.NewMemDB())
			evpool := evidence.NewPool(
				logger,
				dbm.NewMemDB(),
				stateStore,
				blocks,
				evidence.NopMetrics(),
				nil,
			)
			require.NoError(t, evpool.Start(state))
			defer evpool.Close()
			mp := &mpmocks.Mempool{}
			mp.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs{}, types.WitnessData(nil))
			mp.On("Lock").Return()
			mp.On("Unlock").Return()
			mp.On("FlushAppConn", mock.Anything).Return(nil)
			mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(nil)
			events := eventbus.NewDefault(logger)
			require.NoError(t, events.Start(ctx))
			executor := sm.NewBlockExecutor(stateStore, proxyApp, mp, evpool, blocks, events)
			params := state.ConsensusParams.ToProto()
			params.Evidence.MaxBytes = limits[1]
			updates := &tmtypes.ConsensusParams{Evidence: params.Evidence}
			app.On("PrepareProposal", mock.Anything, mock.Anything).
				Return(&abci.ResponsePrepareProposal{
					AppHash: make(
						[]byte,
						crypto.DefaultAppHashSize,
					), ConsensusParamUpdates: updates, AppVersion: 1,
				}, nil).
				Once()
			proposer := state.Validators.Validators[0].ProTxHash
			ctx = dash.ContextWithProTxHash(ctx, proposer)
			block, _, _, err := executor.CreateProposalBlock(
				ctx,
				1,
				0,
				state,
				types.NewCommit(0, 0, types.BlockID{}, nil, nil),
				proposer,
				1,
			)
			require.NoError(t, err)
			require.Equal(t, limits[0], evpool.State().ConsensusParams.Evidence.MaxBytes)
			app.On("ProcessProposal", mock.Anything, mock.Anything).
				Return(&abci.ResponseProcessProposal{
					AppHash: block.AppHash, Status: abci.ResponseProcessProposal_ACCEPT, ConsensusParamUpdates: updates,
				}, nil).
				Once()
			candidate, err := executor.ProcessProposal(
				ctx,
				block, sm.BlockWitnesses{},
				0,
				state,
				true,
				types.VerifiedCommit{},
			)
			require.NoError(t, err)
			require.Equal(
				t,
				limits[0],
				evpool.State().ConsensusParams.Evidence.MaxBytes,
				"speculative updates cannot change admission",
			)
			require.Equal(t, int64(2), candidate.LastHeightConsensusParamsChanged)
			app.On("FinalizeBlock", mock.Anything, mock.Anything).
				Return(&abci.ResponseFinalizeBlock{}, nil).
				Once()
			next, _, err := executor.FinalizeBlock(
				ctx,
				state,
				candidate,
				block.BlockID(nil),
				block,
				new(types.Commit),
				types.VerifiedCommit{},
			)
			require.NoError(t, err)
			require.Equal(t, limits[1], next.ConsensusParams.Evidence.MaxBytes)
			require.Equal(t, next.LastBlockHeight, evpool.State().LastBlockHeight)
			require.Equal(t, limits[1] > 0, evpool.Enabled())
		})
	}
}

// A proposer heartbeat says the node could propose, so readiness probes the
// application backends that build a block. A routed ABCI client may send
// PrepareProposal to other backends than the one that answers Echo.
func TestAppReadyProbesTheProposalBackends(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	logger := log.NewNopLogger()
	backend := func(stalled bool) abciclient.Client {
		c := abciclientmocks.NewClient(t)
		c.On("Echo", mock.Anything, mock.Anything).Return(
			func(ctx context.Context, msg string) (*abci.ResponseEcho, error) {
				if stalled {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &abci.ResponseEcho{Message: msg}, nil
			}).Maybe()
		return c
	}
	ready := func(defaultBackend, proposalBackend abciclient.Client) error {
		routed, err := abciclient.NewRoutedClient(logger, defaultBackend, abciclient.Routing{
			"PrepareProposal": {{Client: proposalBackend, ClientID: "proposal"}},
		})
		require.NoError(t, err)
		blockExec := sm.NewBlockExecutor(nil, proxy.New(routed, logger, proxy.NopMetrics()), nil, nil, nil, nil)
		ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		return blockExec.AppReady(ctx)
	}

	assert.ErrorIs(t, ready(backend(false), backend(true)), context.DeadlineExceeded,
		"a healthy default backend does not stand in for a stalled proposal backend")
	assert.NoError(t, ready(backend(true), backend(false)),
		"a stalled default backend does not hold back a healthy proposal backend")
}

// TestProcessProposalValidatesChainLockHeightBeforeApp checks that a block whose
// header core chain locked height does not follow the committed state, a check
// that needs nothing from the application, is refused as invalid without
// reaching the application. Consensus checks this before prevoting
// (ValidateBlockChainLock); the other callers that verify rely on
// ProcessProposal.
func TestProcessProposalValidatesChainLockHeightBeforeApp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	state, stateDB, _ := makeState(t, 1, 1)
	app := abcimocks.NewApplication(t)
	app.On("ProcessProposal", mock.Anything, mock.Anything).
		Return(nil, errors.New("application cannot process this block")).Maybe()
	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
	blockExec := sm.NewBlockExecutor(sm.NewStore(stateDB), proxyApp, new(mpmocks.Mempool),
		sm.EmptyEvidencePool{}, store.NewBlockStore(dbm.NewMemDB()), eventBus)

	block, err := sf.MakeBlock(state, state.InitialHeight, new(types.Commit), 1)
	require.NoError(t, err)
	// no chain lock in the block, yet the header moves the locked height
	require.Nil(t, block.CoreChainLock)
	block.CoreChainLockedHeight = state.LastCoreChainLockedBlockHeight + 1000

	_, err = blockExec.ProcessProposal(ctx, block, sm.BlockWitnesses{}, 0, state, true, types.VerifiedCommit{})
	require.ErrorAs(t, err, &sm.ErrInvalidBlock{})
	app.AssertNotCalled(t, "ProcessProposal", mock.Anything, mock.Anything)
}

// TestProcessProposalRevalidatesUncoveredPartsOfCachedBlock checks that a block
// whose header was validated before, but whose LastCommit or chain lock
// differs where the header hash does not cover it, is refused as invalid
// without reaching the application.
func TestProcessProposalRevalidatesUncoveredPartsOfCachedBlock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*types.Block)
	}{
		{"last commit quorum hash", func(b *types.Block) { b.LastCommit.QuorumHash = crypto.RandQuorumHash() }},
		{"last commit round", func(b *types.Block) { b.LastCommit.Round++ }},
		{"last commit vote extensions", func(b *types.Block) {
			b.LastCommit.ThresholdVoteExtensions = append(b.LastCommit.ThresholdVoteExtensions,
				&tmtypes.VoteExtension{Type: tmtypes.VoteExtensionType_THRESHOLD_RECOVER, Signature: []byte{1}})
		}},
		{"chain lock", func(b *types.Block) {
			b.CoreChainLock = &types.CoreChainLock{CoreBlockHeight: b.CoreChainLockedHeight}
		}},
		{"header chain locked height", func(b *types.Block) { b.CoreChainLockedHeight++ }},
		{"malformed chain lock agreeing with the header", func(b *types.Block) {
			b.CoreChainLockedHeight++
			b.CoreChainLock = &types.CoreChainLock{CoreBlockHeight: b.CoreChainLockedHeight}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifiedCommitFixture(t)
			require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, f.block, types.VerifiedCommit{}))

			pb, err := f.block.ToProto()
			require.NoError(t, err)
			altered, err := types.BlockFromProto(pb)
			require.NoError(t, err)
			tc.mutate(altered)
			require.Equal(t, f.block.Hash(), altered.Hash(), "the header must not change")

			calls := f.app.ProcessProposalCalls.Load()
			_, err = f.blockExec.ProcessProposal(f.ctx, altered, sm.BlockWitnesses{}, 0, f.state, true, types.VerifiedCommit{})
			require.ErrorAs(t, err, &sm.ErrInvalidBlock{})
			assert.Equal(t, calls, f.app.ProcessProposalCalls.Load(), "the application was asked")
		})
	}
}

// TestValidateBlockWithRoundStateErrorPrecedence pins which error
// ValidateBlockWithRoundState reports for a block that fails a header check
// and the verification of its LastCommit: the app and results hashes come
// before LastCommit, the next validators and consensus hashes after it.
func TestValidateBlockWithRoundStateErrorPrecedence(t *testing.T) {
	const lastCommitFails = "error validating block"
	wrong := crypto.Checksum([]byte("wrong"))
	for _, tc := range []struct {
		name       string
		mutate     func(*sm.CurrentRoundState)
		badCommit  bool
		wantErrMsg string
	}{
		{"valid", func(*sm.CurrentRoundState) {}, false, ""},
		{"last commit", func(*sm.CurrentRoundState) {}, true, lastCommitFails},
		{"app hash", func(c *sm.CurrentRoundState) { c.AppHash = wrong }, true, "wrong Block.Header.AppHash"},
		{"results hash", func(c *sm.CurrentRoundState) { c.ResultsHash = wrong }, true, "wrong Block.Header.ResultsHash"},
		{"next validators", func(c *sm.CurrentRoundState) { c.NextValidators = types.NewEmptyValidatorSet() },
			true, lastCommitFails},
		{"next validators alone", func(c *sm.CurrentRoundState) { c.NextValidators = types.NewEmptyValidatorSet() },
			false, "wrong Block.Header.NextValidatorsHash"},
		{"next consensus params", func(c *sm.CurrentRoundState) { c.NextConsensusParams.Block.MaxBytes++ },
			true, lastCommitFails},
		{"next consensus params alone", func(c *sm.CurrentRoundState) { c.NextConsensusParams.Block.MaxBytes++ },
			false, "wrong Block.Header.NextConsensusHash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifiedCommitFixture(t)
			// A cached block re-checks LastCommit only in ValidateBlockWithRoundState.
			require.NoError(t, f.blockExec.ValidateBlock(f.ctx, f.state, f.block, types.VerifiedCommit{}))
			state := f.state
			if tc.badCommit {
				state.LastValidators = f.state.LastValidators.Copy()
				state.LastValidators.QuorumHash = crypto.RandQuorumHash()
			}
			changes := sm.CurrentRoundState{
				AppHash:             f.block.AppHash,
				ResultsHash:         f.block.ResultsHash,
				NextValidators:      f.state.Validators,
				NextConsensusParams: f.state.ConsensusParams,
			}
			tc.mutate(&changes)
			err := f.blockExec.ValidateBlockWithRoundState(f.ctx, state, changes, f.block, types.VerifiedCommit{})
			if tc.wantErrMsg == "" {
				require.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErrMsg)
		})
	}
}
