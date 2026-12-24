package consensus

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	"github.com/dashpay/dashd-go/btcjson"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	tmtypes "github.com/dashpay/tenderdash/types"
)

func TestBlockReplayerReplay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		chainSize     = 6
		nVals         = 1
		lastHeightIDx = chainSize - 1
	)

	logger := log.NewNopLogger()

	eventBus := eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, eventBus.Start(ctx))

	gen := NewChainGenerator(t, nVals, chainSize)
	chain := gen.Generate(ctx, t)

	lastAppHash := tmbytes.MustHexDecode("434BB5713255371561623E144D06F3056A65FD66AF40207FBA4451DA5A6A4025")

	testCases := []struct {
		state       sm.State
		stateStore  sm.Store
		blockStore  sm.BlockStore
		appAppHash  []byte
		appHeight   int64
		wantAppHash []byte
		wantNBlocks int
		appOpts     []kvstore.OptFunc
	}{
		{
			// state-height is equal to block-height and app-height is less block-height
			// state-height = H, block-height == H, app-height == 0
			state:       chain.States[lastHeightIDx],
			stateStore:  chain.StateStore,
			blockStore:  chain.BlockStore,
			appHeight:   0,
			appAppHash:  make([]byte, crypto.DefaultAppHashSize),
			wantAppHash: lastAppHash,
			wantNBlocks: chainSize, // sync the whole chain
		},
		{
			// state-height is equal to block-height and app-height is equal to block-height
			// state-height == H, block-height == H, app-height == H
			state:       chain.States[lastHeightIDx],
			stateStore:  chain.StateStore,
			blockStore:  chain.BlockStore,
			appHeight:   chainSize,
			appAppHash:  lastAppHash,
			wantAppHash: lastAppHash,
			wantNBlocks: 0, // the chain is already synced
		},
		{
			// state-height is one behind of block-height and app-height is less state-height
			// state-height == H-1, block-height == H, app-height == 0
			state:       chain.States[lastHeightIDx-1],
			stateStore:  updateStateStoreWithState(chain.States[lastHeightIDx-1], chain.StateStore),
			blockStore:  chain.BlockStore,
			appHeight:   0,
			appAppHash:  make([]byte, crypto.DefaultAppHashSize),
			wantAppHash: lastAppHash,
			wantNBlocks: chainSize, // sync the whole chain
		},
		{
			// state-height is one behind of block-height and app-height is equal to state-height
			// state-height == H-1, block-height == H, app-height == H-1
			state:       chain.States[lastHeightIDx-1],
			stateStore:  updateStateStoreWithState(chain.States[lastHeightIDx-1], chain.StateStore),
			blockStore:  chain.BlockStore,
			appHeight:   chainSize - 1,
			appAppHash:  chain.States[lastHeightIDx-1].LastAppHash,
			wantAppHash: lastAppHash,
			wantNBlocks: 1, // sync only last block
			appOpts: []kvstore.OptFunc{
				kvstore.WithState(chainSize-1, chain.States[lastHeightIDx-1].LastAppHash),
				kvstore.WithValidatorSetUpdates(map[int64]abci.ValidatorSetUpdate{
					0: tmtypes.TM2PB.ValidatorUpdates(chain.GenesisState.Validators),
				}),
			},
		},
		{
			// state-height is one behind of block-height and app-height is equal to block-height
			// state-height == H-1, block-height == H, app-height == H
			state:       chain.States[lastHeightIDx-1],
			stateStore:  updateStateStoreWithState(chain.States[lastHeightIDx-1], chain.StateStore),
			blockStore:  chain.BlockStore,
			appHeight:   chainSize,
			appAppHash:  chain.States[lastHeightIDx].LastAppHash,
			wantAppHash: lastAppHash,
			wantNBlocks: 1,
		},
		{
			// tenderdash state at the initial height, replayer does InitChain call to get initial-state form the app
			// state-height == 0, block-height == 0, app-height == 0
			state:       chain.GenesisState,
			stateStore:  sm.NewStore(dbm.NewMemDB()),
			blockStore:  store.NewBlockStore(dbm.NewMemDB()),
			appHeight:   0,
			appAppHash:  make([]byte, crypto.DefaultAppHashSize),
			wantAppHash: make([]byte, crypto.DefaultAppHashSize),
			wantNBlocks: 0,
		},
	}

	for i, tc := range testCases {
		t.Run(fmt.Sprintf("test-case-%d", i+1), func(t *testing.T) {
			app, err := kvstore.NewMemoryApp(tc.appOpts...)
			require.NoError(t, err)
			client := abciclient.NewLocalClient(logger, app)
			proxyApp := proxy.New(client, logger, proxy.NopMetrics())
			replayer := newBlockReplayer(tc.stateStore, tc.blockStore, chain.GenesisDoc, eventBus, proxyApp, chain.ProTxHash)
			appHash, err := replayer.Replay(ctx, tc.state, tc.appAppHash, tc.appHeight)
			require.NoError(t, err)
			require.Equal(t, tc.wantAppHash, appHash)
			require.Equal(t, tc.wantNBlocks, replayer.nBlocks)
		})
	}
}

// TestInitChainGenesisTime checks if genesis time provided to InitChain is correctly included in first block.
//
// Given some hardcoded genesis time,
// When I return it in response to InitChain,
// Then the first block should have that genesis time.
func TestInitChainGenesisTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewTestingLogger(t)

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	genesisAppHash := make([]byte, crypto.DefaultAppHashSize)

	genesisTime := time.Date(2001, 12, 31, 12, 34, 56, 78, time.UTC)

	// configure mock app to return expected genesis time
	app := mocks.NewApplication(t)
	defer app.AssertExpectations(t)
	app.On("InitChain", mock.Anything, mock.Anything).Return(&abci.ResponseInitChain{
		AppHash: genesisAppHash,
		XGenesisTime: &abci.ResponseInitChain_GenesisTime{
			GenesisTime: &genesisTime,
		},
	}, nil)

	client := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(client, logger, proxy.NopMetrics())

	// Prepare genesis document with another genesis time
	vset, _ := factory.MockValidatorSet()
	recoveredThresholdPublicKey, err := bls12381.RecoverThresholdPublicKeyFromPublicKeys(
		vset.GetPublicKeys(),
		vset.GetProTxHashesAsByteArrays(),
	)
	require.NoError(t, err)
	vset.ThresholdPublicKey = recoveredThresholdPublicKey

	genDoc := tmtypes.GenesisDoc{
		ChainID:            "test-chain",
		QuorumType:         btcjson.LLMQType_100_67,
		Validators:         tmtypes.MakeGenesisValsFromValidatorSet(vset),
		ConsensusParams:    tmtypes.DefaultConsensusParams(),
		ThresholdPublicKey: recoveredThresholdPublicKey,
		QuorumHash:         make([]byte, 32),
		GenesisTime:        time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	// We must synchronize genesis validator set voting threshold with the one from the validator set.
	// In normal cicrumstances, the threshold is set in genesis or in ResponseInitChain.
	genDoc.ConsensusParams.Validator.VotingPowerThreshold = &vset.VotingPowerThreshold

	err = genDoc.ValidateAndComplete()
	require.NoError(t, err)

	// initialize state and stores
	smState, err := sm.MakeGenesisState(&genDoc)
	require.NoError(t, err)
	stateStore := sm.NewStore(dbm.NewMemDB())
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	proposer := smState.GetProposerFromState(1, 0)
	proposerProTxHash := proposer.ProTxHash
	replayer := newBlockReplayer(stateStore, blockStore, &genDoc, eventBus, proxyApp, proposerProTxHash)

	// use replayer to call initChain
	appHash, err := replayer.Replay(ctx, smState, bytes.Clone(genesisAppHash), 0)
	require.NoError(t, err)
	require.NotEmpty(t, appHash)

	// reload smState, as replayer does not modify it
	smState, err = stateStore.Load()
	require.NoError(t, err)

	// ensure the block contains expected genesis time
	block := smState.MakeBlock(1, []tmtypes.Tx{}, nil, nil, proposerProTxHash, 1)
	assert.Equal(t, genesisTime, block.Header.Time, "block: %+v\n\nsm.State: %+v", block, smState)

}

func updateStateStoreWithState(state sm.State, store sm.Store) sm.Store {
	err := store.Save(state)
	if err != nil {
		panic(err)
	}
	return store
}

// chainNode holds one node's stores and state while building a chain.
type chainNode struct {
	exec       *sm.BlockExecutor
	stateStore sm.Store
	blockStore *store.BlockStore
	state      sm.State
}

// newChainNode starts a node at genesis whose application is a kvstore
// configured with opts.
func newChainNode(t *testing.T, genesis sm.State, opts ...kvstore.OptFunc) *chainNode {
	t.Helper()
	ctx := t.Context()
	app, err := kvstore.NewMemoryApp(opts...)
	require.NoError(t, err)
	vals := tmtypes.TM2PB.ValidatorUpdates(genesis.Validators)
	_, err = app.InitChain(ctx, &abci.RequestInitChain{ValidatorSet: &vals})
	require.NoError(t, err)
	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	n := &chainNode{
		stateStore: sm.NewStore(dbm.NewMemDB()),
		blockStore: store.NewBlockStore(dbm.NewMemDB()),
		state:      genesis,
	}
	require.NoError(t, n.stateStore.Save(genesis))
	n.exec = sm.NewBlockExecutor(n.stateStore, proxyApp, emptyMempool{}, sm.EmptyEvidencePool{}, n.blockStore, eventBus)
	return n
}

// buildChain commits size blocks of a single-validator chain with params at
// genesis through a proposer and a validator node, whose applications are
// kvstores configured with opts. The proposer and the validator must derive the
// same next params at every height. It returns the genesis document, the genesis
// state, the validator node and the state after each height.
func buildChain(t *testing.T, params *tmtypes.ConsensusParams, size int64, opts ...kvstore.OptFunc,
) (*tmtypes.GenesisDoc, sm.State, *chainNode, []sm.State) {
	t.Helper()
	ctx := t.Context()
	genDoc, privVals := factory.RandGenesisDoc(1, params)
	genesis, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	proposer, validator := newChainNode(t, genesis, opts...), newChainNode(t, genesis, opts...)

	states := make([]sm.State, 0, size)
	lastCommit := tmtypes.NewCommit(0, 0, tmtypes.BlockID{}, nil, nil)
	for height := int64(1); height <= size; height++ {
		proTxHash := proposer.state.GetProposerFromState(height, 0).ProTxHash
		block, _, proposed, err := proposer.exec.CreateProposalBlock(ctx, height, 0, proposer.state, lastCommit, nil,
			proTxHash, kvstore.ProtocolVersion)
		require.NoError(t, err)
		parts, err := block.MakePartSet(tmtypes.BlockPartSizeBytes)
		require.NoError(t, err)
		blockID := block.BlockID(parts)
		processed, err := validator.exec.ProcessProposal(ctx, block, sm.BlockWitnesses{}, 0, validator.state, true, tmtypes.VerifiedCommit{})
		require.NoError(t, err, "height %d", height)
		require.Equal(t, proposed.NextConsensusParams, processed.NextConsensusParams, "height %d", height)

		vals := proposer.state.Validators
		commit, err := factory.MakeCommit(ctx, blockID, height, 0,
			tmtypes.NewVoteSet(genDoc.ChainID, height, 0, tmproto.PrecommitType, vals), vals, privVals)
		require.NoError(t, err)
		for _, step := range []struct {
			node    *chainNode
			changes sm.CurrentRoundState
		}{{proposer, proposed}, {validator, processed}} {
			step.node.blockStore.SaveBlock(block, parts, commit)
			step.node.state, _, err = step.node.exec.FinalizeBlock(ctx, step.node.state, step.changes, blockID, block,
				commit, tmtypes.VerifiedCommit{})
			require.NoError(t, err, "height %d", height)
		}
		states = append(states, validator.state)
		lastCommit = commit
	}
	return genDoc, genesis, validator, states
}

// Replay applies the application's parameter update at each height to the
// params in force at that height, not to the persisted state's: a chain whose
// history raised the consensus version replays from before the raise.
func TestBlockReplayerReplayAcrossConsensusVersionRaise(t *testing.T) {
	ctx := t.Context()
	const (
		chainSize   = 5
		raiseHeight = 3 // returns version 2, used from height 4
	)
	params := factory.ConsensusParams()
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_1)
	withUpdates := func(app *kvstore.Application) error {
		app.AddConsensusParamsUpdate(tmproto.ConsensusParams{
			Version: &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_1},
		}, 1)
		app.AddConsensusParamsUpdate(tmproto.ConsensusParams{
			Version: &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_2},
		}, raiseHeight)
		return nil
	}
	genDoc, genesis, node, states := buildChain(t, params, chainSize, withUpdates)
	final := states[chainSize-1]
	require.EqualValues(t, 2, final.ConsensusParams.Version.ConsensusVersion)

	replay := func(t *testing.T, state sm.State, appHeight int64, wantBlocks int) {
		t.Helper()
		opts := []kvstore.OptFunc{withUpdates}
		appHash := make([]byte, crypto.DefaultAppHashSize)
		if appHeight > 0 {
			appHash = states[appHeight-1].LastAppHash
			opts = append(opts,
				kvstore.WithState(appHeight, appHash),
				kvstore.WithValidatorSetUpdates(map[int64]abci.ValidatorSetUpdate{
					0: tmtypes.TM2PB.ValidatorUpdates(genesis.Validators),
				}))
		}
		app, err := kvstore.NewMemoryApp(opts...)
		require.NoError(t, err)
		proxyApp := proxy.New(abciclient.NewLocalClient(log.NewNopLogger(), app), log.NewNopLogger(), proxy.NopMetrics())
		eventBus := eventbus.NewDefault(log.NewNopLogger())
		require.NoError(t, eventBus.Start(ctx))
		replayer := newBlockReplayer(node.stateStore, node.blockStore, genDoc, eventBus, proxyApp,
			genesis.Validators.GetByIndex(0).ProTxHash)
		got, err := replayer.Replay(ctx, state, appHash, appHeight)
		require.NoError(t, err)
		assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
		assert.Equal(t, wantBlocks, replayer.nBlocks)
	}

	t.Run("state after the raise, application from genesis", func(t *testing.T) {
		replay(t, final, 0, chainSize)
	})
	t.Run("state one block behind, application before the raise", func(t *testing.T) {
		const appHeight = raiseHeight - 2
		updateStateStoreWithState(states[chainSize-2], node.stateStore)
		replay(t, states[chainSize-2], appHeight, chainSize-appHeight)
		restarted, err := node.stateStore.Load()
		require.NoError(t, err)
		assert.Equal(t, final.ConsensusParams, restarted.ConsensusParams)
		assert.Equal(t, final.LastBlockID, restarted.LastBlockID)
	})
	// The blocks replayed before the final one include the height-1 update,
	// which lowers the version relative to the persisted state's params.
	t.Run("state one block behind, application from genesis", func(t *testing.T) {
		updateStateStoreWithState(states[chainSize-2], node.stateStore)
		replay(t, states[chainSize-2], 0, chainSize)
		restarted, err := node.stateStore.Load()
		require.NoError(t, err)
		assert.Equal(t, final.ConsensusParams, restarted.ConsensusParams)
		assert.Equal(t, final.LastBlockID, restarted.LastBlockID)
	})
}

// Replay restores the validator set in force at each replayed height alongside
// its consensus parameters, even when the quorum hash did not change: a chain
// that shrank the validator set and lowered VotingPowerThreshold on the same
// quorum hash still replays from before the shrink.
func TestBlockReplayerReplayAcrossSameQuorumValsetShrink(t *testing.T) {
	ctx := t.Context()
	const (
		nVals        = 4
		chainSize    = 5
		shrinkHeight = 3
	)
	initialThreshold := uint64(350)
	loweredThreshold := uint64(250)

	params := factory.ConsensusParams()
	params.Validator.VotingPowerThreshold = &initialThreshold

	genDoc, privVals := factory.RandGenesisDoc(nVals, params)
	genesis, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)

	removed := genesis.Validators.Validators[nVals-1]
	tpkProto := tmtypes.TM2PB.ValidatorUpdates(genesis.Validators).ThresholdPublicKey
	withUpdates := func(app *kvstore.Application) error {
		app.AddValidatorSetUpdate(abci.ValidatorSetUpdate{
			ValidatorUpdates: []abci.ValidatorUpdate{
				{
					ProTxHash: removed.ProTxHash,
					Power:     0,
				},
			},
			ThresholdPublicKey: tpkProto,
			QuorumHash:         genesis.Validators.QuorumHash,
		}, shrinkHeight)
		app.AddConsensusParamsUpdate(tmproto.ConsensusParams{
			Validator: &tmproto.ValidatorParams{
				PubKeyTypes: params.Validator.PubKeyTypes,
				XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{
					VotingPowerThreshold: loweredThreshold,
				},
			},
		}, shrinkHeight)
		return nil
	}

	proposer, validator := newChainNode(t, genesis, withUpdates), newChainNode(t, genesis, withUpdates)

	privByHash := make(map[string]tmtypes.PrivValidator, len(privVals))
	for _, pv := range privVals {
		hash, err := pv.GetProTxHash(ctx)
		require.NoError(t, err)
		privByHash[string(hash)] = pv
	}

	states := make([]sm.State, 0, chainSize)
	lastCommit := tmtypes.NewCommit(0, 0, tmtypes.BlockID{}, nil, nil)
	for height := int64(1); height <= chainSize; height++ {
		proTxHash := proposer.state.GetProposerFromState(height, 0).ProTxHash
		block, _, proposed, err := proposer.exec.CreateProposalBlock(ctx, height, 0, proposer.state, lastCommit, nil,
			proTxHash, kvstore.ProtocolVersion)
		require.NoError(t, err, "height %d", height)
		parts, err := block.MakePartSet(tmtypes.BlockPartSizeBytes)
		require.NoError(t, err)
		blockID := block.BlockID(parts)
		processed, err := validator.exec.ProcessProposal(ctx, block, sm.BlockWitnesses{}, 0, validator.state, true, tmtypes.VerifiedCommit{})
		require.NoError(t, err, "height %d", height)
		require.Equal(t, proposed.NextConsensusParams, processed.NextConsensusParams, "height %d", height)

		vals := proposer.state.Validators
		activePrivVals := make([]tmtypes.PrivValidator, 0, len(vals.Validators))
		for _, v := range vals.Validators {
			activePrivVals = append(activePrivVals, privByHash[string(v.ProTxHash)])
		}
		commit, err := factory.MakeCommit(ctx, blockID, height, 0,
			tmtypes.NewVoteSet(genDoc.ChainID, height, 0, tmproto.PrecommitType, vals), vals, activePrivVals)
		require.NoError(t, err, "height %d", height)
		for _, step := range []struct {
			node    *chainNode
			changes sm.CurrentRoundState
		}{{proposer, proposed}, {validator, processed}} {
			step.node.blockStore.SaveBlock(block, parts, commit)
			step.node.state, _, err = step.node.exec.FinalizeBlock(ctx, step.node.state, step.changes, blockID, block,
				commit, tmtypes.VerifiedCommit{})
			require.NoError(t, err, "height %d", height)
		}
		states = append(states, validator.state)
		lastCommit = commit
	}

	final := states[chainSize-1]
	require.Equal(t, nVals-1, final.Validators.Size())
	require.Equal(t, genesis.Validators.QuorumHash, final.Validators.QuorumHash)
	require.NotNil(t, final.ConsensusParams.Validator.VotingPowerThreshold)
	require.Equal(t, loweredThreshold, *final.ConsensusParams.Validator.VotingPowerThreshold)

	app, err := kvstore.NewMemoryApp(withUpdates)
	require.NoError(t, err)
	proxyApp := proxy.New(abciclient.NewLocalClient(log.NewNopLogger(), app), log.NewNopLogger(), proxy.NopMetrics())
	eventBus := eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, eventBus.Start(ctx))
	replayer := newBlockReplayer(validator.stateStore, validator.blockStore, genDoc, eventBus, proxyApp,
		genesis.Validators.GetByIndex(0).ProTxHash)

	got, err := replayer.Replay(ctx, final, make([]byte, crypto.DefaultAppHashSize), 0)
	require.NoError(t, err)
	assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
	assert.Equal(t, chainSize, replayer.nBlocks)
}

// Any non-nil InitChain consensus_params (including an explicit empty object)
// whose resulting consensus version is 3 must set validator.threshold
// explicitly (0 for quorum default, positive for an override) and cannot
// inherit the genesis threshold when the validator group or field is omitted,
// including when genesis is already at version 3. Leaving InitChain
// consensus_params nil retains the threshold from a valid version 3 genesis.
func TestBlockReplayerInitChainVersion3ValidatorThreshold(t *testing.T) {
	ctx := t.Context()
	const v2 = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	const v3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)

	ptr := func(v uint64) *uint64 { return &v }
	pbThreshold := func(v uint64) *tmproto.ValidatorParams_VotingPowerThreshold {
		return &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: v}
	}
	keys := []string{tmtypes.ABCIPubKeyTypeBLS12381}
	activateV3 := func(validator *tmproto.ValidatorParams) *tmproto.ConsensusParams {
		p := *tmtypes.DefaultConsensusParams()
		p.Version.ConsensusVersion = v3
		p.Timeout.ProposerHeartbeat, p.Timeout.ProposerSilence = time.Second, 5*time.Second
		p.Block.MaxWitnessBytes, p.Block.WitnessRetention = 1<<20, 100
		u := p.ToProto()
		u.Validator = validator
		return &u
	}

	for _, tc := range []struct {
		name             string
		genesisVersion   int32
		genesisThreshold *uint64
		initChainParams  *tmproto.ConsensusParams
		wantParam        *uint64
		wantVals         uint64
		wantErr          string
	}{
		{
			name:             "v2 genesis activating v3 without validator group cannot inherit",
			genesisVersion:   v2,
			genesisThreshold: ptr(200),
			initChainParams:  activateV3(nil),
			wantErr:          "missing: validator",
		},
		{
			name:             "v2 genesis activating v3 without threshold field cannot inherit",
			genesisVersion:   v2,
			genesisThreshold: ptr(200),
			initChainParams:  activateV3(&tmproto.ValidatorParams{PubKeyTypes: keys}),
			wantErr:          "missing: validator.voting_power_threshold",
		},
		{
			name:             "v2 genesis activating v3 with explicit 0 resets override to quorum default",
			genesisVersion:   v2,
			genesisThreshold: ptr(200),
			initChainParams: activateV3(&tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: pbThreshold(0),
			}),
			wantParam: ptr(0),
			wantVals:  0,
		},
		{
			name:             "v2 genesis activating v3 with explicit positive override",
			genesisVersion:   v2,
			genesisThreshold: nil,
			initChainParams: activateV3(&tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: pbThreshold(150),
			}),
			wantParam: ptr(150),
			wantVals:  150,
		},
		{
			name:             "v3 genesis with nil InitChain params keeps genesis threshold 0",
			genesisVersion:   v3,
			genesisThreshold: ptr(0),
			initChainParams:  nil,
			wantParam:        ptr(0),
			wantVals:         0,
		},
		{
			name:             "v3 genesis with nil InitChain params keeps positive genesis threshold",
			genesisVersion:   v3,
			genesisThreshold: ptr(200),
			initChainParams:  nil,
			wantParam:        ptr(200),
			wantVals:         200,
		},
		{
			name:             "v3 genesis with explicit empty InitChain params object cannot inherit 0",
			genesisVersion:   v3,
			genesisThreshold: ptr(0),
			initChainParams:  &tmproto.ConsensusParams{},
			wantErr:          "validator.threshold",
		},
		{
			name:             "v3 genesis with explicit empty InitChain params object cannot inherit positive threshold",
			genesisVersion:   v3,
			genesisThreshold: ptr(200),
			initChainParams:  &tmproto.ConsensusParams{},
			wantErr:          "validator.threshold",
		},
		{
			name:             "v3 genesis with partial InitChain update omitting validator group cannot inherit",
			genesisVersion:   v3,
			genesisThreshold: ptr(200),
			initChainParams:  &tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{RecheckTx: false}},
			wantErr:          "validator.threshold",
		},
		{
			name:             "v3 genesis with partial InitChain update omitting threshold field cannot inherit",
			genesisVersion:   v3,
			genesisThreshold: ptr(200),
			initChainParams:  &tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}},
			wantErr:          "validator.threshold",
		},
		{
			name:             "v3 genesis with InitChain update setting explicit 0 resets override to quorum default",
			genesisVersion:   v3,
			genesisThreshold: ptr(200),
			initChainParams: &tmproto.ConsensusParams{
				Abci: &tmproto.ABCIParams{RecheckTx: true},
				Validator: &tmproto.ValidatorParams{
					PubKeyTypes:           keys,
					XVotingPowerThreshold: pbThreshold(0),
				},
			},
			wantParam: ptr(0),
			wantVals:  0,
		},
		{
			name:             "v3 genesis with InitChain update setting explicit positive override",
			genesisVersion:   v3,
			genesisThreshold: ptr(200),
			initChainParams: &tmproto.ConsensusParams{
				Validator: &tmproto.ValidatorParams{
					PubKeyTypes:           keys,
					XVotingPowerThreshold: pbThreshold(150),
				},
			},
			wantParam: ptr(150),
			wantVals:  150,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewNopLogger()
			eventBus := eventbus.NewDefault(logger)
			require.NoError(t, eventBus.Start(ctx))

			genesisAppHash := bytes.Repeat([]byte{1}, crypto.DefaultAppHashSize)
			app := mocks.NewApplication(t)
			defer app.AssertExpectations(t)
			app.On("InitChain", mock.Anything, mock.Anything).Return(&abci.ResponseInitChain{
				AppHash:         genesisAppHash,
				ConsensusParams: tc.initChainParams,
			}, nil)

			proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())

			params := tmtypes.DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.genesisVersion
			params.Validator.VotingPowerThreshold = tc.genesisThreshold
			params.Timeout.ProposerHeartbeat = time.Second
			params.Timeout.ProposerSilence = 5 * time.Second
			if params.Version.SegregatedWitnessEnabled() {
				params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
			}

			genDoc, _ := factory.RandGenesisDoc(5, params)
			smState, err := sm.MakeGenesisState(genDoc)
			require.NoError(t, err)

			stateStore := sm.NewStore(dbm.NewMemDB())
			blockStore := store.NewBlockStore(dbm.NewMemDB())
			proposerProTxHash := smState.GetProposerFromState(1, 0).ProTxHash
			replayer := newBlockReplayer(stateStore, blockStore, genDoc, eventBus, proxyApp, proposerProTxHash)

			_, err = replayer.Replay(ctx, smState, bytes.Clone(genesisAppHash), 0)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			loaded, err := stateStore.Load()
			require.NoError(t, err)
			assert.Equal(t, v3, loaded.ConsensusParams.Version.ConsensusVersion)
			assert.Equal(t, tc.wantParam, loaded.ConsensusParams.Validator.VotingPowerThreshold)
			assert.Equal(t, tc.wantVals, loaded.Validators.VotingPowerThreshold)

			storedParams, err := stateStore.LoadConsensusParams(1)
			require.NoError(t, err)
			assert.Equal(t, tc.wantParam, storedParams.Validator.VotingPowerThreshold)
		})
	}
}

func TestHandshakerKVStoreVersion3Genesis(t *testing.T) {
	ctx := t.Context()
	const (
		v3               = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
		maxWitnessBytes  = int64(1 << 20)
		witnessRetention = int64(100)
	)
	ptr := func(v uint64) *uint64 { return &v }
	keys := []string{tmtypes.ABCIPubKeyTypeBLS12381}

	testCases := []struct {
		name             string
		genesisThreshold uint64
		scheduled        *tmproto.ConsensusParams
		wantThreshold    uint64
		wantErr          string
	}{
		{
			name:             "fresh startup without scheduled update retains genesis threshold and witness limits",
			genesisThreshold: 200,
			wantThreshold:    200,
		},
		{
			name:             "explicitly scheduled empty update at initial height is preserved and rejected",
			genesisThreshold: 200,
			scheduled:        &tmproto.ConsensusParams{},
			wantErr:          "validator.threshold",
		},
		{
			name:             "explicitly scheduled update at initial height is applied",
			genesisThreshold: 200,
			scheduled: &tmproto.ConsensusParams{
				Validator: &tmproto.ValidatorParams{
					PubKeyTypes: keys,
					XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{
						VotingPowerThreshold: 150,
					},
				},
			},
			wantThreshold: 150,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewNopLogger()
			eventBus := eventbus.NewDefault(logger)
			require.NoError(t, eventBus.Start(ctx))

			app, err := kvstore.NewMemoryApp(kvstore.WithLogger(logger))
			require.NoError(t, err)
			t.Cleanup(func() { _ = app.Close() })

			params := tmtypes.DefaultConsensusParams()
			params.Version.ConsensusVersion = v3
			params.Validator.VotingPowerThreshold = ptr(tc.genesisThreshold)
			params.Timeout.ProposerHeartbeat = time.Second
			params.Timeout.ProposerSilence = 5 * time.Second
			params.Block.MaxWitnessBytes = maxWitnessBytes
			params.Block.WitnessRetention = witnessRetention

			genDoc, _ := factory.RandGenesisDoc(5, params)
			require.NoError(t, genDoc.ValidateAndComplete())

			if tc.scheduled != nil {
				app.AddConsensusParamsUpdate(*tc.scheduled, genDoc.InitialHeight)
			}

			smState, err := sm.MakeGenesisState(genDoc)
			require.NoError(t, err)

			proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
			require.NoError(t, proxyApp.Start(ctx))

			stateStore := sm.NewStore(dbm.NewMemDB())
			blockStore := store.NewBlockStore(dbm.NewMemDB())
			proposerProTxHash := smState.GetProposerFromState(genDoc.InitialHeight, 0).ProTxHash
			replayer := newBlockReplayer(stateStore, blockStore, genDoc, eventBus, proxyApp, proposerProTxHash)
			handshaker := NewHandshaker(replayer, logger, smState)

			_, err = handshaker.Handshake(ctx, proxyApp)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			loaded, err := stateStore.Load()
			require.NoError(t, err)
			assert.Equal(t, v3, loaded.ConsensusParams.Version.ConsensusVersion)
			assert.Equal(t, ptr(tc.wantThreshold), loaded.ConsensusParams.Validator.VotingPowerThreshold)
			assert.Equal(t, tc.wantThreshold, loaded.Validators.VotingPowerThreshold)
			assert.Equal(t, maxWitnessBytes, loaded.ConsensusParams.Block.MaxWitnessBytes)
			assert.Equal(t, witnessRetention, loaded.ConsensusParams.Block.WitnessRetention)

			storedParams, err := stateStore.LoadConsensusParams(genDoc.InitialHeight)
			require.NoError(t, err)
			assert.Equal(t, ptr(tc.wantThreshold), storedParams.Validator.VotingPowerThreshold)
			assert.Equal(t, maxWitnessBytes, storedParams.Block.MaxWitnessBytes)
			assert.Equal(t, witnessRetention, storedParams.Block.WitnessRetention)
		})
	}
}

// initChainState runs InitChain through the block replayer for a genesis of
// factory.MockValidatorSet with params, the application answering with update,
// and returns the stored state and the error of the replay.
func initChainState(t *testing.T, params tmtypes.ConsensusParams, update *tmproto.ConsensusParams) (sm.State, error) {
	t.Helper()
	ctx := t.Context()
	logger := log.NewNopLogger()
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	app := mocks.NewApplication(t)
	app.On("InitChain", mock.Anything, mock.Anything).Return(&abci.ResponseInitChain{
		AppHash:         make([]byte, crypto.DefaultAppHashSize),
		ConsensusParams: update,
	}, nil)
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())

	vset, _ := factory.MockValidatorSet()
	genDoc := tmtypes.GenesisDoc{
		ChainID:            "init-chain-params",
		QuorumType:         vset.QuorumType,
		QuorumHash:         vset.QuorumHash,
		ThresholdPublicKey: vset.ThresholdPublicKey,
		Validators:         tmtypes.MakeGenesisValsFromValidatorSet(vset),
		ConsensusParams:    &params,
	}
	require.NoError(t, genDoc.ValidateAndComplete())
	genesisState, err := sm.MakeGenesisState(&genDoc)
	require.NoError(t, err)

	stateStore := sm.NewStore(dbm.NewMemDB())
	replayer := newBlockReplayer(stateStore, store.NewBlockStore(dbm.NewMemDB()), &genDoc, eventBus, proxyApp,
		vset.GetByIndex(0).ProTxHash)
	_, replayErr := replayer.Replay(ctx, genesisState, make([]byte, crypto.DefaultAppHashSize), 0)
	stored, err := stateStore.Load()
	require.NoError(t, err)
	return stored, replayErr
}

// The InitChain response is merged into the genesis params like any update: it
// never lowers the genesis consensus version, whatever that version is, a
// response raising it from below 3 to 3 or later names every group, duration
// and validator.voting_power_threshold itself, and any non-nil InitChain
// consensus_params resulting in version 3 must set validator.threshold
// explicitly (0 for quorum default, positive for an override). A complete
// genesis at version 3 starts a chain committed by the full hash; a response to
// it with an explicit threshold may still be partial, and any InitChain
// response resulting in version 3 or later must leave both block witness limits
// positive.
func TestInitChainConsensusParams(t *testing.T) {
	const (
		decrease   = "consensus version must not decrease"
		incomplete = "must name every parameter group, duration and validator.voting_power_threshold"
		// Positive witness limits kept from a version-3 genesis.
		witnessNeedsV3 = "require consensus version >= 3"
		initialWitness = "must set block witness limits above 0"
	)
	version := func(v int32) *tmproto.ConsensusParams {
		return &tmproto.ConsensusParams{Version: &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_ConsensusVersion(v)}}
	}
	withThreshold := func(v uint64) *tmproto.ValidatorParams {
		return &tmproto.ValidatorParams{
			PubKeyTypes:           tmtypes.DefaultValidatorParams().PubKeyTypes,
			XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: v},
		}
	}
	vset, _ := factory.MockValidatorSet()
	threshold := vset.VotingPowerThreshold
	complete := func(mutate func(*tmproto.ConsensusParams)) *tmproto.ConsensusParams {
		params := *tmtypes.DefaultConsensusParams()
		params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
		params.Block.MaxBytes++
		params.Validator.VotingPowerThreshold = &threshold
		params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = 2*time.Second, 7*time.Second
		params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
		update := params.ToProto()
		mutate(&update)
		return &update
	}
	keep := func(*tmproto.ConsensusParams) {}

	for _, tc := range []struct {
		name          string
		genesis       int32
		update        *tmproto.ConsensusParams
		wantThreshold uint64
		wantErr       string
	}{
		{"1, present version group with 0", 1, version(0), 0, decrease},
		{"2 to 1", 2, version(1), 0, decrease},
		// A version-3 genesis has positive witness limits, which version 2 refuses first.
		{"3 to 2", 3, version(2), 0, witnessNeedsV3},
		{"3, present version group with 0", 3, version(0), 0, witnessNeedsV3},
		{"3 to 0 in a complete update", 3, complete(func(u *tmproto.ConsensusParams) {
			u.Version.ConsensusVersion = 0
			u.Block.MaxWitnessBytes, u.Block.WitnessRetention = 0, 0 // positive limits need version 3
		}), 0, decrease},
		{"0 keeps 0", 0, version(0), threshold, ""},
		{"2 keeps 2", 2, version(2), threshold, ""},
		{"2, partial block update omits witness limits", 2, &tmproto.ConsensusParams{
			Block: &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1},
		}, threshold, ""},
		{"1 to 2", 1, version(2), threshold, ""},
		{"2 to 3, complete", 2, complete(keep), threshold, ""},
		{"2 to 3, complete with zero threshold", 2, complete(func(u *tmproto.ConsensusParams) {
			u.Validator.XVotingPowerThreshold = &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 0}
		}), 0, ""},
		{"0 to 3, complete", 0, complete(keep), threshold, ""},
		{"2 to 3, version group only", 2, version(3), 0, incomplete},
		{"2 to 3, version and validator only", 2, &tmproto.ConsensusParams{
			Version:   version(3).Version,
			Validator: withThreshold(threshold),
		}, 0, incomplete},
		{"2 to 3, missing group", 2, complete(func(u *tmproto.ConsensusParams) { u.Abci = nil }), 0, "missing: abci"},
		{"2 to 3, missing duration", 2, complete(func(u *tmproto.ConsensusParams) { u.Timeout.ProposerHeartbeat = nil }),
			0, "missing: timeout.proposer_heartbeat"},
		{"2 to 3, no witness limits", 2, complete(func(u *tmproto.ConsensusParams) {
			u.Block.MaxWitnessBytes, u.Block.WitnessRetention = 0, 0
		}), 0, "missing: block.max_witness_bytes, block.witness_retention"},
		{"2 to 3, zero max_witness_bytes", 2, complete(func(u *tmproto.ConsensusParams) {
			u.Block.MaxWitnessBytes = 0
		}), 0, "missing: block.max_witness_bytes"},
		{"2 to 3, zero witness_retention", 2, complete(func(u *tmproto.ConsensusParams) {
			u.Block.WitnessRetention = 0
		}), 0, "missing: block.witness_retention"},
		{"2 to 3, missing threshold", 2, complete(func(u *tmproto.ConsensusParams) { u.Validator.XVotingPowerThreshold = nil }),
			0, "missing: validator.voting_power_threshold"},
		{"3, no update", 3, nil, threshold, ""},
		{"3, empty update without threshold", 3, &tmproto.ConsensusParams{}, 0, "validator.threshold"},
		{"3 keeps 3", 3, &tmproto.ConsensusParams{
			Version:   version(3).Version,
			Validator: withThreshold(threshold),
		}, threshold, ""},
		{"3 keeps 3 without threshold", 3, version(3), 0, "validator.threshold"},
		{"3, partial update without block group", 3, &tmproto.ConsensusParams{
			Abci:      &tmproto.ABCIParams{RecheckTx: false},
			Validator: withThreshold(threshold),
		}, threshold, ""},
		{"3, partial block update with positive witness limits", 3, &tmproto.ConsensusParams{
			Block:     &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 2 << 20, WitnessRetention: 200},
			Validator: withThreshold(threshold),
		}, threshold, ""},
		{"3, partial block update omits witness limits", 3, &tmproto.ConsensusParams{
			Block:     &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1},
			Validator: withThreshold(threshold),
		}, 0, initialWitness + "; missing: block.max_witness_bytes, block.witness_retention"},
		{"3, partial block update zeroes max_witness_bytes", 3, &tmproto.ConsensusParams{
			Block:     &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 0, WitnessRetention: 100},
			Validator: withThreshold(threshold),
		}, 0, initialWitness + "; missing: block.max_witness_bytes"},
		{"3, partial block update zeroes witness_retention", 3, &tmproto.ConsensusParams{
			Block:     &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 1 << 20, WitnessRetention: 0},
			Validator: withThreshold(threshold),
		}, 0, "block.WitnessRetention"},
		{"3, partial update without threshold", 3, &tmproto.ConsensusParams{
			Block: &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1},
		}, 0, "validator.threshold"},
		{"3, partial validator update without threshold", 3, &tmproto.ConsensusParams{
			Validator: &tmproto.ValidatorParams{PubKeyTypes: tmtypes.DefaultValidatorParams().PubKeyTypes},
		}, 0, "validator.threshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genesis := *tmtypes.DefaultConsensusParams()
			genesis.Version.ConsensusVersion = tc.genesis
			genesis.Timeout.ProposerHeartbeat, genesis.Timeout.ProposerSilence = time.Second, 5*time.Second
			if genesis.Version.SegregatedWitnessEnabled() {
				genesis.Block.MaxWitnessBytes, genesis.Block.WitnessRetention = 1<<20, 100
			}
			genesis.Validator.VotingPowerThreshold = &threshold

			state, err := initChainState(t, genesis, tc.update)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.True(t, state.IsEmpty(), "a refused InitChain response stores no state")
				return
			}
			require.NoError(t, err)

			want := genesis.UpdateConsensusParams(tc.update)
			assert.Equal(t, want, state.ConsensusParams)
			if state.ConsensusParams.Version.SegregatedWitnessEnabled() {
				assert.Positive(t, state.ConsensusParams.Block.MaxWitnessBytes)
				assert.Positive(t, state.ConsensusParams.Block.WitnessRetention)
			}
			require.NotNil(t, state.ConsensusParams.Validator.VotingPowerThreshold)
			assert.Equal(t, tc.wantThreshold, *state.ConsensusParams.Validator.VotingPowerThreshold)
			wantHash, err := want.Hash()
			require.NoError(t, err)
			block := state.MakeBlock(state.InitialHeight, nil, nil, nil, state.Validators.GetByIndex(0).ProTxHash, 1)
			assert.Equal(t, wantHash, block.ConsensusHash)
		})
	}
}

// A chain raising its consensus version to 3 at height H commits each height's
// params by their own version. The proposer and a validator derive the same
// next params at every height (see buildChain); block H-1 carries the legacy current hash and the
// full next hash, and the stored per-height params reproduce every header hash.
// Replay into a fresh application, starting before, at or after H, reproduces
// the original state, though blocks before H returned version groups below 3.
func TestBlockReplayerReplayAcrossVersion3Activation(t *testing.T) {
	ctx := t.Context()
	const (
		chainSize   = 6
		raiseHeight = 2 // returns version 2, used from height 3
		activation  = 5 // H: the update returned at H-1 raises the version to 3
	)

	zeroThreshold := uint64(0)
	params := factory.ConsensusParams()
	full := *params
	full.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	full.Validator.VotingPowerThreshold = &zeroThreshold
	full.Timeout.ProposerHeartbeat, full.Timeout.ProposerSilence = 2*time.Second, 9*time.Second
	full.Block.MaxWitnessBytes, full.Block.WitnessRetention = 1<<20, 100
	updates := map[int64]tmproto.ConsensusParams{
		raiseHeight:    {Version: &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_2}},
		activation - 1: full.ToProto(),
		activation:     {Block: &tmproto.BlockParams{MaxBytes: params.Block.MaxBytes - 1, MaxGas: -1}},
	}
	withUpdates := func(app *kvstore.Application) error {
		for height, update := range updates {
			app.AddConsensusParamsUpdate(update, height)
		}
		return nil
	}

	genDoc, genesis, validator, states := buildChain(t, params, chainSize, withUpdates)

	for height := int64(1); height <= chainSize; height++ {
		block := validator.blockStore.LoadBlock(height)
		require.NotNil(t, block)
		current, err := validator.stateStore.LoadConsensusParams(height)
		require.NoError(t, err)
		next, err := validator.stateStore.LoadConsensusParams(height + 1)
		require.NoError(t, err)
		assert.Equal(t, current.HashConsensusParams(), block.ConsensusHash, "height %d", height)
		assert.Equal(t, next.HashConsensusParams(), block.NextConsensusHash, "height %d", height)

		wantVersion := int32(0)
		switch {
		case height >= activation:
			wantVersion = 3
		case height > raiseHeight:
			wantVersion = 2
		}
		assert.Equal(t, wantVersion, current.Version.ConsensusVersion, "height %d", height)
	}
	// The legacy rule, computed here rather than through the hash dispatch.
	legacyRule := func(params tmtypes.ConsensusParams) tmbytes.HexBytes {
		timeouts := params.Timeout.TimeoutParamsOrDefaults()
		bz, err := (&tmproto.HashedParams{
			BlockMaxBytes:       params.Block.MaxBytes,
			BlockMaxGas:         params.Block.MaxGas,
			ConsensusVersion:    params.Version.ConsensusVersion,
			ProposerHeartbeatNs: timeouts.ProposerHeartbeat.Nanoseconds(),
			ProposerSilenceNs:   timeouts.ProposerSilence.Nanoseconds(),
		}).Marshal()
		require.NoError(t, err)
		return crypto.Checksum(bz)
	}
	beforeH, err := validator.stateStore.LoadConsensusParams(activation - 1)
	require.NoError(t, err)
	atH, err := validator.stateStore.LoadConsensusParams(activation)
	require.NoError(t, err)
	blockBeforeH := validator.blockStore.LoadBlock(activation - 1)
	assert.Equal(t, legacyRule(beforeH), blockBeforeH.ConsensusHash, "block H-1 commits its params by the legacy rule")
	assert.NotEqual(t, legacyRule(atH), blockBeforeH.NextConsensusHash, "block H-1 commits the next params by the full hash")

	final := states[chainSize-1]
	stored, err := validator.stateStore.Load()
	require.NoError(t, err)
	assert.Equal(t, final.ConsensusParams, stored.ConsensusParams, "the stored state round-trips")
	assert.EqualValues(t, 3, stored.ConsensusParams.Version.ConsensusVersion)

	replay := func(t *testing.T, state sm.State, appHeight int64, wantBlocks int) {
		t.Helper()
		opts := []kvstore.OptFunc{withUpdates}
		if appHeight > 0 {
			opts = append(opts,
				kvstore.WithState(appHeight, states[appHeight-1].LastAppHash),
				kvstore.WithValidatorSetUpdates(map[int64]abci.ValidatorSetUpdate{
					0: tmtypes.TM2PB.ValidatorUpdates(genesis.Validators),
				}))
		}
		app, err := kvstore.NewMemoryApp(opts...)
		require.NoError(t, err)
		proxyApp := proxy.New(abciclient.NewLocalClient(log.NewNopLogger(), app), log.NewNopLogger(), proxy.NopMetrics())
		eventBus := eventbus.NewDefault(log.NewNopLogger())
		require.NoError(t, eventBus.Start(ctx))
		replayer := newBlockReplayer(validator.stateStore, validator.blockStore, genDoc, eventBus, proxyApp,
			genesis.Validators.GetByIndex(0).ProTxHash)
		appHash := make([]byte, crypto.DefaultAppHashSize)
		if appHeight > 0 {
			appHash = states[appHeight-1].LastAppHash
		}
		got, err := replayer.Replay(ctx, state, appHash, appHeight)
		require.NoError(t, err)
		assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
		assert.Equal(t, wantBlocks, replayer.nBlocks)
	}

	t.Run("state after H, application from genesis", func(t *testing.T) {
		replay(t, final, 0, chainSize)
	})
	t.Run("state after H, application at H-1", func(t *testing.T) {
		replay(t, final, activation-1, chainSize-activation+1)
	})
	t.Run("state one block behind, application before H-1", func(t *testing.T) {
		const appHeight = activation - 2
		updateStateStoreWithState(states[chainSize-2], validator.stateStore)
		replay(t, states[chainSize-2], appHeight, chainSize-appHeight)
		restarted, err := validator.stateStore.Load()
		require.NoError(t, err)
		assert.Equal(t, final.ConsensusParams, restarted.ConsensusParams)
		assert.Equal(t, final.LastBlockID, restarted.LastBlockID)
		assert.Equal(t, final.LastAppHash, restarted.LastAppHash)
	})

	seedRecoveryStores := func(t *testing.T, k int64) (sm.Store, *store.BlockStore) {
		t.Helper()
		stateStore := sm.NewStore(dbm.NewMemDB())
		require.NoError(t, stateStore.Save(genesis))
		for _, s := range states[:k] {
			require.NoError(t, stateStore.Save(s))
		}
		blockStore := store.NewBlockStore(dbm.NewMemDB())
		for h := int64(1); h <= k+1; h++ {
			block := validator.blockStore.LoadBlock(h)
			parts, err := block.MakePartSet(tmtypes.BlockPartSizeBytes)
			require.NoError(t, err)
			blockStore.SaveBlock(block, parts, validator.blockStore.LoadSeenCommitAt(h))
		}
		return stateStore, blockStore
	}

	// A node stopped with its state at height k and block k+1 already stored
	// applies block k+1 on restart, verifying its hashes against the params of
	// k+1: the activating block H-1, block H and the block after it.
	for _, k := range []int64{activation - 2, activation - 1, activation} {
		for _, appHeight := range []int64{0, k} {
			name := fmt.Sprintf("restart with state at %d, block %d stored, application at %d", k, k+1, appHeight)
			t.Run(name, func(t *testing.T) {
				stateStore, blockStore := seedRecoveryStores(t, k)

				opts := []kvstore.OptFunc{withUpdates}
				appHash := make([]byte, crypto.DefaultAppHashSize)
				if appHeight > 0 {
					appHash = states[appHeight-1].LastAppHash
					opts = append(opts,
						kvstore.WithState(appHeight, appHash),
						kvstore.WithValidatorSetUpdates(map[int64]abci.ValidatorSetUpdate{
							0: tmtypes.TM2PB.ValidatorUpdates(genesis.Validators),
						}))
				}
				app, err := kvstore.NewMemoryApp(opts...)
				require.NoError(t, err)
				proxyApp := proxy.New(abciclient.NewLocalClient(log.NewNopLogger(), app), log.NewNopLogger(), proxy.NopMetrics())
				eventBus := eventbus.NewDefault(log.NewNopLogger())
				require.NoError(t, eventBus.Start(ctx))
				replayer := newBlockReplayer(stateStore, blockStore, genDoc, eventBus, proxyApp,
					genesis.Validators.GetByIndex(0).ProTxHash)

				got, err := replayer.Replay(ctx, states[k-1], appHash, appHeight)
				require.NoError(t, err)
				want := states[k]
				assert.Equal(t, want.LastAppHash, tmbytes.HexBytes(got))
				assert.Equal(t, int(k+1-appHeight), replayer.nBlocks)

				restarted, err := stateStore.Load()
				require.NoError(t, err)
				assert.Equal(t, k+1, restarted.LastBlockHeight)
				assert.Equal(t, want.ConsensusParams, restarted.ConsensusParams)
				assert.Equal(t, want.LastBlockID, restarted.LastBlockID)
				assert.Equal(t, want.LastAppHash, restarted.LastAppHash)
				next, err := stateStore.LoadConsensusParams(k + 2)
				require.NoError(t, err)
				assert.Equal(t, want.ConsensusParams, next)
			})
		}
	}

	// A node stopped after finalizing the activating block H-1 in the
	// application, with state at H-2 and block H-1 plus its ABCI responses
	// stored, recovers state H-1 from the persisted response without calling
	// the real application.
	t.Run("restart with state at H-2, block and application at H-1", func(t *testing.T) {
		const k = activation - 2
		stateStore, blockStore := seedRecoveryStores(t, k)
		abciResponses, err := validator.stateStore.LoadABCIResponses(activation - 1)
		require.NoError(t, err)
		require.NoError(t, stateStore.SaveABCIResponses(activation-1, *abciResponses))

		// No expectations on app: Replay must take the mock-app path and never
		// call the real application.
		app := mocks.NewApplication(t)
		proxyApp := proxy.New(abciclient.NewLocalClient(log.NewNopLogger(), app), log.NewNopLogger(), proxy.NopMetrics())
		eventBus := eventbus.NewDefault(log.NewNopLogger())
		require.NoError(t, eventBus.Start(ctx))
		replayer := newBlockReplayer(stateStore, blockStore, genDoc, eventBus, proxyApp,
			genesis.Validators.GetByIndex(0).ProTxHash)

		want := states[k]
		got, err := replayer.Replay(ctx, states[k-1], want.LastAppHash, activation-1)
		require.NoError(t, err)
		assert.Equal(t, want.LastAppHash, tmbytes.HexBytes(got))
		assert.Equal(t, 1, replayer.nBlocks)

		restarted, err := stateStore.Load()
		require.NoError(t, err)
		assert.Equal(t, int64(activation-1), restarted.LastBlockHeight)
		assert.Equal(t, want.ConsensusParams, restarted.ConsensusParams)
		assert.Equal(t, want.LastBlockID, restarted.LastBlockID)
		assert.Equal(t, want.LastAppHash, restarted.LastAppHash)
		gotHash, err := restarted.ConsensusParams.Hash()
		require.NoError(t, err)
		assert.Equal(t, blockBeforeH.NextConsensusHash, gotHash)

		next, err := stateStore.LoadConsensusParams(activation)
		require.NoError(t, err)
		assert.Equal(t, want.ConsensusParams, next)
		nextHash, err := next.Hash()
		require.NoError(t, err)
		assert.Equal(t, blockBeforeH.NextConsensusHash, nextHash)
	})
}
