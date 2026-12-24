package state_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/eventbus"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	statefactory "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/store"
	testfactory "github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

const validationTestsStopHeight int64 = 10

func TestValidateBlockHeader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := log.NewNopLogger()
	testApplication := &testApp{}
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, testApplication), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 3, 1)
	stateStore := sm.NewStore(stateDB)
	nextChainLock := &types.CoreChainLock{
		CoreBlockHeight: 100,
		CoreBlockHash:   tmrand.Bytes(32),
		Signature:       tmrand.Bytes(96),
	}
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

	blockStore := store.NewBlockStore(dbm.NewMemDB())
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)
	changes, err := state.NewStateChangeset(ctx, sm.RoundParams{
		CoreChainLock: nextChainLock,
		AppHash:       tmrand.Bytes(crypto.DefaultAppHashSize),
		Source:        sm.PrepareProposalSource,
	})
	require.NoError(t, err)

	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)

	// some bad values
	wrongHash := crypto.Checksum([]byte("this hash is wrong"))
	wrongVersion1 := version.Consensus{Block: state.Version.Consensus.Block + 2}

	// Manipulation of any header field causes failure.
	testCases := []struct {
		name          string
		malleateBlock func(block *types.Block)
	}{
		{"Version wrong1", func(block *types.Block) { block.Version = wrongVersion1 }},
		{"ChainID wrong", func(block *types.Block) { block.ChainID = "not-the-real-one" }},
		{"Height wrong", func(block *types.Block) { block.Height += 10 }},
		{"Core Height does not match chain lock", func(block *types.Block) {
			block.CoreChainLockedHeight -= 10
		}},
		{"Time wrong", func(block *types.Block) { block.Time = block.Time.Add(-time.Second * 1) }},

		{
			"LastBlockID wrong",
			func(block *types.Block) { block.LastBlockID.PartSetHeader.Total += 10 },
		},
		{"LastCommitHash wrong", func(block *types.Block) { block.LastCommitHash = wrongHash }},
		{"DataHash wrong", func(block *types.Block) { block.DataHash = wrongHash }},

		{"ValidatorsHash wrong", func(block *types.Block) { block.ValidatorsHash = wrongHash }},
		{
			"NextValidatorsHash wrong",
			func(block *types.Block) { block.NextValidatorsHash = wrongHash },
		},
		{"ConsensusHash wrong", func(block *types.Block) { block.ConsensusHash = wrongHash }},
		{"AppHash wrong", func(block *types.Block) { block.AppHash = wrongHash }},
		{"LastResultsHash wrong", func(block *types.Block) { block.ResultsHash = wrongHash }},

		{"EvidenceHash wrong", func(block *types.Block) { block.EvidenceHash = wrongHash }},
		{
			"Proposer wrong",
			func(block *types.Block) { block.ProposerProTxHash = crypto.RandProTxHash() },
		},
		{
			"Proposer invalid",
			func(block *types.Block) { block.ProposerProTxHash = []byte("wrong size") },
		},
	}

	// Set appVersion to 2 allow "invalid proposed app version" case

	// Build up state for multiple heights
	for height := int64(1); height < validationTestsStopHeight; height++ {
		proposer := state.GetProposerFromState(height, 0)
		proposerProTxHash := proposer.ProTxHash
		/*
			Invalid blocks don't pass
		*/
		for _, tc := range testCases {
			t.Run(fmt.Sprintf("H:%d/%s", height, tc.name), func(t *testing.T) {
				block, err := statefactory.MakeBlock(state, height, lastCommit, 0)
				require.NoError(t, err)
				err = changes.UpdateBlock(block)
				assert.NoError(t, err)

				tc.malleateBlock(block)

				err = blockExec.ValidateBlockWithRoundState(ctx, state, changes, block, types.VerifiedCommit{})
				t.Logf("%s: %v", tc.name, err)
				require.Error(t, err, tc.name)
			})
		}

		/*
			A good block passes
		*/
		state, _, lastCommit = makeAndCommitGoodBlock(ctx, t,
			state, height, lastCommit, proposerProTxHash, blockExec, privVals, nil, 3)
	}

	nextHeight := validationTestsStopHeight
	block, err := statefactory.MakeBlock(state, nextHeight, lastCommit, 0)
	require.NoError(t, err)
	state.InitialHeight = nextHeight + 1
	err = blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{})
	require.Error(t, err, "expected an error when state is ahead of block")
	assert.Contains(t, err.Error(), "lower than initial height")
}

func TestValidateBlockCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, &testApp{}), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	state, stateDB, privVals := makeState(t, 1, 1)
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

	blockStore := store.NewBlockStore(dbm.NewMemDB())
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	wrongVoteMessageSignedCommit := types.NewCommit(1, 0, types.BlockID{}, nil, nil)
	badPrivValQuorumHash := crypto.RandQuorumHash()
	badPrivVal := types.NewMockPVForQuorum(badPrivValQuorumHash)

	for height := int64(1); height < validationTestsStopHeight; height++ {
		proposer := state.GetProposerFromState(height, 0)
		proTxHash := proposer.ProTxHash
		if height > 1 {
			/*
				#2589: ensure state.LastValidators.VerifyCommit fails here
			*/
			// should be height-1 instead of height
			wrongHeightVote, err := testfactory.MakeVote(ctx,
				privVals[proTxHash.String()],
				state.Validators,
				chainID,
				1,
				height,
				0,
				2,
				state.LastBlockID,
			)
			require.NoError(t, err)
			signsRecoverer, err := types.NewSignsRecoverer([]*types.Vote{wrongHeightVote})
			require.NoError(t, err)
			thresholdSigns, err := signsRecoverer.Recover()
			require.NoError(t, err)
			wrongHeightCommit := types.NewCommit(
				wrongHeightVote.Height,
				wrongHeightVote.Round,
				state.LastBlockID,
				wrongHeightVote.VoteExtensions,
				&types.CommitSigns{
					QuorumSigns: *thresholdSigns,
					QuorumHash:  state.Validators.QuorumHash,
				},
			)
			block, err := statefactory.MakeBlock(state, height, wrongHeightCommit, 0)
			require.NoError(t, err)
			err = blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{})
			var wantErr types.ErrInvalidCommitHeight
			require.True(t, errors.As(err, &wantErr), "expected ErrInvalidCommitHeight at height %d but got: %v", height, err)

			/*
				Test that the threshold block signatures are good
			*/
			block, err = statefactory.MakeBlock(state, height, wrongVoteMessageSignedCommit, 0)
			require.NoError(t, err)
			err = blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{})
			require.True(
				t,
				strings.HasPrefix(
					err.Error(),
					"error validating block: invalid commit signatures for quorum",
				),
				"expected error on block threshold signature at height %d, but got: %v",
				height,
				err,
			)
		}

		/*
			A good block passes
		*/
		var blockID types.BlockID
		state, blockID, lastCommit = makeAndCommitGoodBlock(ctx, t,
			state,
			height,
			lastCommit,
			proTxHash,
			blockExec,
			privVals,
			nil,
			0,
		)

		/*
			wrongSigsCommit is fine except for the extra bad precommit
		*/

		proTxHashString := proTxHash.String()
		goodVote, err := testfactory.MakeVote(ctx,
			privVals[proTxHashString],
			state.Validators,
			chainID,
			1,
			height,
			0,
			2,
			blockID,
		)
		require.NoError(t, err, "height %d", height)

		bpvProTxHash, err := badPrivVal.GetProTxHash(ctx)
		require.NoError(t, err)

		badVote := &types.Vote{
			ValidatorProTxHash: bpvProTxHash,
			ValidatorIndex:     0,
			Height:             height,
			Round:              0,
			Type:               tmproto.PrecommitType,
			BlockID:            blockID,
		}

		g := goodVote.ToProto()
		b := badVote.ToProto()

		err = badPrivVal.SignVote(ctx, chainID,
			state.Validators.QuorumType,
			badPrivValQuorumHash,
			g,
			nil,
		)
		require.NoError(t, err, "height %d", height)
		err = badPrivVal.SignVote(ctx,
			chainID,
			state.Validators.QuorumType,
			badPrivValQuorumHash,
			b,
			nil,
		)
		require.NoError(t, err, "height %d", height)

		goodVote.BlockSignature, badVote.BlockSignature = g.BlockSignature, b.BlockSignature
		goodVote.VoteExtensions = types.MustVoteExtensionsFromProto(t, g.VoteExtensions...)
		badVote.VoteExtensions = types.MustVoteExtensionsFromProto(t, b.VoteExtensions...)

		signsRecoverer, err := types.NewSignsRecoverer([]*types.Vote{badVote})
		require.NoError(t, err)
		thresholdSigns, err := signsRecoverer.Recover()
		require.NoError(t, err)
		quorumSigns := &types.CommitSigns{
			QuorumSigns: *thresholdSigns,
			QuorumHash:  state.Validators.QuorumHash,
		}
		wrongVoteMessageSignedCommit = types.NewCommit(goodVote.Height, goodVote.Round,
			blockID, goodVote.VoteExtensions, quorumSigns)
	}
}

func TestValidateBlockEvidence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, &testApp{}), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))

	state, stateDB, privVals := makeState(t, 4, 1)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	defaultEvidenceTime := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)

	evpool := &mocks.EvidencePool{}
	evpool.On("CheckEvidence", ctx, mock.AnythingOfType("types.EvidenceList")).Return(nil)
	evpool.On("Update", ctx, mock.AnythingOfType("state.State"), mock.AnythingOfType("types.EvidenceList")).Return()
	evpool.On("ABCIEvidence", mock.AnythingOfType("int64"), mock.AnythingOfType("[]types.Evidence")).Return(
		[]abci.Misbehavior{})

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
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

	state.ConsensusParams.Evidence.MaxBytes = 1000
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evpool,
		blockStore,
		eventBus,
	)
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)

	for height := int64(1); height < validationTestsStopHeight; height++ {
		proposer := state.GetProposerFromState(height, 0)
		proposerProTxHash := proposer.ProTxHash
		maxBytesEvidence := state.ConsensusParams.Evidence.MaxBytes
		if height > 1 {
			/*
				A block with too much evidence fails
			*/
			evidence := make([]types.Evidence, 0)
			var currentBytes int64
			// more bytes than the maximum allowed for evidence
			for currentBytes <= maxBytesEvidence {
				newEv, err := types.NewMockDuplicateVoteEvidenceWithValidator(ctx, height, time.Now(),
					privVals[proposerProTxHash.String()], chainID, state.Validators.QuorumType,
					state.Validators.QuorumHash)
				require.NoError(t, err)
				evidence = append(evidence, newEv)
				currentBytes += int64(len(newEv.Bytes()))
			}
			block := state.MakeBlock(
				height,
				testfactory.MakeNTxs(height, 10),
				lastCommit,
				evidence,
				proposerProTxHash,
				0,
			)

			err := blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{})
			if assert.Error(t, err) {
				_, ok := err.(*types.ErrEvidenceOverflow)
				require.True(
					t,
					ok,
					"expected error to be of type ErrEvidenceOverflow at height %d but got %v",
					height,
					err,
				)
			}
		}

		/*
			A good block with several pieces of good evidence passes
		*/
		evidence := make([]types.Evidence, 0)
		var currentBytes int64
		// precisely the amount of allowed evidence
		for {
			propProTxHashStr := proposerProTxHash.String()
			newEv, err := types.NewMockDuplicateVoteEvidenceWithValidator(
				ctx,
				height,
				defaultEvidenceTime,
				privVals[propProTxHashStr],
				chainID,
				state.Validators.QuorumType,
				state.Validators.QuorumHash,
			)
			require.NoError(t, err)
			currentBytes += int64(len(newEv.Bytes()))
			if currentBytes >= maxBytesEvidence {
				break
			}
			evidence = append(evidence, newEv)
		}

		state, _, lastCommit = makeAndCommitGoodBlock(
			ctx,
			t,
			state,
			height,
			lastCommit,
			proposerProTxHash,
			blockExec,
			privVals,
			evidence,
			0,
		)
	}
}

func TestValidateBlockEvidenceDisabled(t *testing.T) {
	state, stateDB, privVals := makeState(t, 1, 1)
	state.ConsensusParams.Evidence.MaxBytes = 0
	proposer := state.Validators.Validators[0].ProTxHash
	ev, err := types.NewMockDuplicateVoteEvidenceWithValidator(
		t.Context(),
		1,
		state.LastBlockTime,
		privVals[proposer.String()],
		state.ChainID,
		state.Validators.QuorumType,
		state.Validators.QuorumHash,
	)
	require.NoError(t, err)
	blockExec := sm.NewBlockExecutor(
		sm.NewStore(stateDB),
		nil,
		nil,
		sm.EmptyEvidencePool{},
		nil,
		nil,
	)
	commit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	block := state.MakeBlock(1, nil, commit, nil, proposer, 0)
	require.NoError(t, blockExec.ValidateBlock(t.Context(), state, block, types.VerifiedCommit{}))
	block = state.MakeBlock(1, nil, commit, []types.Evidence{ev}, proposer, 0)
	err = blockExec.ValidateBlock(t.Context(), state, block, types.VerifiedCommit{})
	var overflow *types.ErrEvidenceOverflow
	require.ErrorAs(t, err, &overflow)
	require.Zero(t, overflow.Max)
	require.Positive(t, overflow.Got)
}

// legacyConsensusHash applies the legacy HashedParams rule to params, whatever
// their consensus version.
func legacyConsensusHash(t *testing.T, params types.ConsensusParams) []byte {
	t.Helper()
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

// Each consensus params hash in a block follows the consensus version of the
// params it commits: the block whose update activates version 3 carries the
// legacy current hash and the full next hash, and blocks from then on carry
// full hashes. A version without a hash rule fails validation.
func TestValidateBlockConsensusHashesAcrossVersion3(t *testing.T) {
	ctx := context.Background()
	wrongHash := crypto.Checksum([]byte("this hash is wrong"))
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)

	setup := func(t *testing.T, version int32, update *tmproto.ConsensusParams) (sm.State, sm.CurrentRoundState, *types.Block, *sm.BlockExecutor) {
		state, stateDB, _ := makeState(t, 3, 1)
		state.ConsensusParams.Version.ConsensusVersion = version
		if state.ConsensusParams.Version.FullCommitmentEnabled() {
			zero := uint64(0)
			state.ConsensusParams.Validator.VotingPowerThreshold = &zero
			state.ConsensusParams.Timeout.ProposerHeartbeat = time.Second
			state.ConsensusParams.Timeout.ProposerSilence = 5 * time.Second
		}
		blockExec := sm.NewBlockExecutor(sm.NewStore(stateDB), nil, nil, sm.EmptyEvidencePool{}, nil, nil)
		changes, err := state.NewStateChangeset(ctx, sm.RoundParams{
			AppHash:               tmrand.Bytes(crypto.DefaultAppHashSize),
			Source:                sm.PrepareProposalSource,
			ConsensusParamUpdates: update,
		})
		require.NoError(t, err)
		block, err := statefactory.MakeBlock(state, 1, lastCommit, 1)
		require.NoError(t, err)
		require.NoError(t, changes.UpdateBlock(block))
		return state, changes, block, blockExec
	}

	t.Run("activating block", func(t *testing.T) {
		zero := uint64(0)
		activation := *types.DefaultConsensusParams()
		activation.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
		activation.Validator.VotingPowerThreshold = &zero
		activation.Timeout.ProposerHeartbeat, activation.Timeout.ProposerSilence = time.Second, 5*time.Second
		activation.Block.MaxWitnessBytes, activation.Block.WitnessRetention = 1<<20, 100
		update := activation.ToProto()
		state, changes, block, blockExec := setup(t, 2, &update)
		next := changes.NextConsensusParams
		require.EqualValues(t, 3, next.Version.ConsensusVersion)
		assert.EqualValues(t, legacyConsensusHash(t, state.ConsensusParams), block.ConsensusHash)
		assert.NotEqualValues(t, legacyConsensusHash(t, next), block.NextConsensusHash)
		assert.Equal(t, next.HashConsensusParams(), block.NextConsensusHash)
		require.NoError(t, blockExec.ValidateBlockWithRoundState(ctx, state, changes, block, types.VerifiedCommit{}))

		block.NextConsensusHash = legacyConsensusHash(t, next)
		assert.ErrorContains(t,
			blockExec.ValidateBlockWithRoundState(ctx, state, changes, block, types.VerifiedCommit{}),
			"wrong Block.Header.NextConsensusHash")
	})

	t.Run("block after activation", func(t *testing.T) {
		state, changes, block, blockExec := setup(t, 3, nil)
		full := state.ConsensusParams.HashConsensusParams()
		assert.NotEqualValues(t, legacyConsensusHash(t, state.ConsensusParams), full)
		assert.Equal(t, full, block.ConsensusHash)
		assert.Equal(t, full, block.NextConsensusHash)
		require.NoError(t, blockExec.ValidateBlockWithRoundState(ctx, state, changes, block, types.VerifiedCommit{}))

		block.ConsensusHash = legacyConsensusHash(t, state.ConsensusParams)
		assert.ErrorContains(t, blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{}),
			"wrong Block.Header.ConsensusHash")
	})

	t.Run("no hash rule", func(t *testing.T) {
		state, changes, block, blockExec := setup(t, 3, nil)
		block.ConsensusHash, block.NextConsensusHash = wrongHash, wrongHash

		unknown := state
		unknown.ConsensusParams.Version.ConsensusVersion = types.MaxConsensusVersion + 1
		assert.ErrorContains(t, blockExec.ValidateBlock(ctx, unknown, block, types.VerifiedCommit{}),
			"no consensus params hash rule")

		block.ConsensusHash = state.ConsensusParams.HashConsensusParams()
		changes.NextConsensusParams.Version.ConsensusVersion = types.MaxConsensusVersion + 1
		assert.ErrorContains(t,
			blockExec.ValidateBlockWithRoundState(ctx, state, changes, block, types.VerifiedCommit{}),
			"no consensus params hash rule")
		block.AppHash = wrongHash
		before := block.Header
		assert.ErrorContains(t, changes.UpdateBlock(block), "no consensus params hash rule")
		assert.Equal(t, before, block.Header, "a failed update leaves the block unchanged")
	})
}
