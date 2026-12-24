package consensus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	selectproposer "github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

type ProposalerTestSuite struct {
	suite.Suite

	proposer          *Proposaler
	proposerSelector  selectproposer.ProposerSelector
	mockBlockExec     *mocks.Executor
	mockPrivVals      []types.PrivValidator
	mockValSet        *types.ValidatorSet
	msgInfoQueue      *msgInfoQueue
	committedState    sm.State
	commitH99R0       types.Commit
	proposerProTxHash types.ProTxHash
	blockH100R0       *types.Block
}

func TestProposaler(t *testing.T) {
	suite.Run(t, new(ProposalerTestSuite))
}

func (suite *ProposalerTestSuite) SetupTest() {
	logger := log.NewTestingLogger(suite.T())
	metrics := NopMetrics()
	valSet, privVals := factory.MockValidatorSet()
	suite.mockPrivVals = privVals
	suite.mockValSet = valSet
	privVal := privValidator{
		PrivValidator: privVals[0],
		ProTxHash:     valSet.Validators[0].ProTxHash,
	}
	suite.mockBlockExec = mocks.NewExecutor(suite.T())
	blockExec := &blockExecutor{
		logger:             logger,
		privValidator:      privVal,
		blockExec:          suite.mockBlockExec,
		proposedAppVersion: 0,
	}
	lastBlockID := types.BlockID{
		Hash: tmbytes.MustHexDecode("524F1D03D1D81E94A099042736D40BD9681B867321443FF58A4568E274DBD83B"),
	}
	suite.committedState = sm.State{
		ChainID:                          "test-chain",
		InitialHeight:                    1,
		LastBlockHeight:                  99,
		LastBlockID:                      lastBlockID,
		LastBlockTime:                    time.Time{},
		LastCoreChainLockedBlockHeight:   0,
		Validators:                       suite.mockValSet,
		LastValidators:                   suite.mockValSet,
		LastHeightValidatorsChanged:      1,
		ConsensusParams:                  types.ConsensusParams{},
		LastHeightConsensusParamsChanged: 1,
	}
	suite.commitH99R0 = types.Commit{
		Height:                  99,
		Round:                   0,
		BlockID:                 suite.committedState.LastBlockID,
		QuorumHash:              suite.mockValSet.QuorumHash,
		ThresholdBlockSignature: make([]byte, 96),
	}
	suite.msgInfoQueue = newMsgInfoQueue()
	go suite.msgInfoQueue.fanIn(context.Background())
	suite.proposer = &Proposaler{
		logger:         logger,
		metrics:        metrics,
		privVal:        privVal,
		msgInfoQueue:   suite.msgInfoQueue,
		blockExec:      blockExec,
		committedState: suite.committedState,
	}
	var err error
	suite.proposerSelector, err = selectproposer.NewProposerSelector(
		suite.committedState.ConsensusParams,
		valSet,
		100,
		0,
		nil,
		logger,
	)
	if err != nil {
		panic(fmt.Errorf("failed to create validator scoring strategy: %w", err))
	}

	suite.proposerProTxHash = suite.proposerSelector.MustGetProposer(100, 0).ProTxHash
	suite.blockH100R0 = suite.committedState.MakeBlock(100, []types.Tx{}, &suite.commitH99R0, nil, suite.proposerProTxHash, 0)
}

func (suite *ProposalerTestSuite) TearDownTest() {
	suite.msgInfoQueue.stop()
}

func (suite *ProposalerTestSuite) TestSetChecksAlreadyAssembledBlock() {
	ctx := context.Background()
	block := suite.blockH100R0
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	suite.Require().NoError(err)
	for _, field := range []string{"state_id", "hash", "part_set", "core_height"} {
		suite.Run(field, func() {
			proposal := makeProposal(block.Height, 0, -1, block, parts)
			switch field {
			case "state_id", "hash":
				proposal.BlockID = forgeField(suite.T(), proposal.BlockID, field)
			case "part_set":
				proposal.BlockID.PartSetHeader.Total++
			case "core_height":
				proposal.CoreChainLockedHeight++
			}
			suite.signProposal(ctx, proposal)
			rs := cstypes.RoundState{
				Height:             block.Height,
				Round:              0,
				Validators:         suite.mockValSet,
				ProposerSelector:   suite.proposerSelector,
				ProposalBlock:      block,
				ProposalBlockParts: parts,
			}
			suite.Require().Error(suite.proposer.Set(ctx, proposal, block.Time, &rs))
			suite.Require().Nil(rs.Proposal, "a late proposal must pass the same checks as an early one")
			suite.Require().True(rs.ProposalReceiveTime.IsZero())
			suite.Require().Same(block, rs.ProposalBlock)
			honest := makeProposal(block.Height, 0, -1, block, parts)
			suite.signProposal(ctx, honest)
			suite.Require().NoError(suite.proposer.Set(ctx, honest, block.Time, &rs))
			suite.Require().Same(honest, rs.Proposal, "rejection must leave room for the matching proposal")
		})
	}
}

func (suite *ProposalerTestSuite) TestSet() {
	ctx := context.Background()
	blockID := suite.blockH100R0.BlockID(nil)
	state := suite.committedState
	proposalH100R0 := types.NewProposal(100, state.LastCoreChainLockedBlockHeight, 0, -1, blockID, suite.blockH100R0.Time)
	suite.signProposal(ctx, proposalH100R0)
	emptyProposal := types.Proposal{}
	receivedAt := time.Date(2023, 1, 31, 11, 0, 0, 0, time.UTC)
	testCases := []struct {
		proposal        types.Proposal
		rs              cstypes.RoundState
		receivedAt      time.Time
		wantProposal    *types.Proposal
		wantReceiveTime time.Time
		wantErr         string
	}{
		{
			// doesn't accept the proposal due to RoundState.Proposal is not nil
			rs:              cstypes.RoundState{Proposal: &emptyProposal},
			wantProposal:    &emptyProposal,
			receivedAt:      receivedAt,
			wantReceiveTime: time.Time{},
		},
		{
			// doesn't accept the proposal due to RoundState.Height != Proposal.Height
			rs:         cstypes.RoundState{Height: 101},
			proposal:   types.Proposal{Height: 100},
			receivedAt: receivedAt,
		},
		{
			// doesn't accept the proposal due to RoundState.Round != Proposal.Round
			rs:         cstypes.RoundState{Round: 0},
			proposal:   types.Proposal{Round: 1},
			receivedAt: receivedAt,
		},
		{
			// invalid POLRound
			rs:         cstypes.RoundState{Height: 100, Round: 0},
			proposal:   types.Proposal{Height: 100, Round: 0, POLRound: -2},
			receivedAt: receivedAt,
			wantErr:    ErrInvalidProposalPOLRound.Error(),
		},
		{
			// invalid POLRound
			rs:         cstypes.RoundState{Height: 100, Round: 0},
			proposal:   types.Proposal{Height: 100, Round: 0, POLRound: 0},
			receivedAt: receivedAt,
			wantErr:    ErrInvalidProposalPOLRound.Error(),
		},
		{
			// no commit parked: the signature is the only attestation, as before
			rs: cstypes.RoundState{Height: 100,
				Round:            0,
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
			},
			proposal:        *proposalH100R0,
			receivedAt:      receivedAt,
			wantProposal:    proposalH100R0,
			wantReceiveTime: receivedAt,
		},
		{
			// a commit for this round has already fixed another block, so this
			// proposal cannot be acted on however well it is signed
			rs: cstypes.RoundState{Height: 100,
				Round:            0,
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
				Commit:           &types.Commit{Height: 100, Round: 0, BlockID: factory.MakeBlockID()},
			},
			proposal:   *proposalH100R0,
			receivedAt: receivedAt,
			wantErr:    ErrInvalidProposalForCommit.Error(),
		},
		{
			// the proposal names the block the parked commit fixed: it is the one
			// we are waiting for and must be accepted
			rs: cstypes.RoundState{Height: 100,
				Round:            0,
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
				Commit:           &types.Commit{Height: 100, Round: 0, BlockID: blockID},
			},
			proposal:        *proposalH100R0,
			receivedAt:      receivedAt,
			wantProposal:    proposalH100R0,
			wantReceiveTime: receivedAt,
		},
		{
			// a commit attests its own round only; one for another round says
			// nothing about this proposal
			rs: cstypes.RoundState{Height: 100,
				Round:            0,
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
				Commit:           &types.Commit{Height: 100, Round: 1, BlockID: factory.MakeBlockID()},
			},
			proposal:        *proposalH100R0,
			receivedAt:      receivedAt,
			wantProposal:    proposalH100R0,
			wantReceiveTime: receivedAt,
		},
		{
			// A matching proposal remains admissible during committed-block download.
			rs: cstypes.RoundState{
				Height:             100,
				Round:              0,
				Validators:         suite.mockValSet,
				ProposerSelector:   suite.proposerSelector,
				Commit:             &types.Commit{Height: 100, BlockID: blockID},
				ProposalBlockParts: types.NewPartSetFromHeader(blockID.PartSetHeader),
			},
			proposal:        *proposalH100R0,
			receivedAt:      receivedAt,
			wantProposal:    proposalH100R0,
			wantReceiveTime: receivedAt,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("%d", i), func() {
			err := suite.proposer.Set(context.Background(), &tc.proposal, tc.receivedAt, &tc.rs)
			tmrequire.Error(suite.T(), tc.wantErr, err)
			suite.Require().Equal(tc.wantProposal, tc.rs.Proposal)
			suite.Require().Equal(tc.wantReceiveTime, tc.rs.ProposalReceiveTime)
		})
	}
}

func (suite *ProposalerTestSuite) TestDecide() {
	ctx := context.Background()
	blockID := suite.blockH100R0.BlockID(nil)
	blockParts, err := suite.blockH100R0.MakePartSet(types.BlockPartSizeBytes)
	suite.Require().NoError(err)
	state := suite.committedState
	proposalH100R0 := types.NewProposal(100, state.LastCoreChainLockedBlockHeight, 0, 0, blockID, suite.blockH100R0.Time)
	suite.signProposal(ctx, proposalH100R0)
	freshProposalH100R0 := types.NewProposal(100, state.LastCoreChainLockedBlockHeight, 0, -1, blockID, suite.blockH100R0.Time)
	suite.signProposal(ctx, freshProposalH100R0)
	vs, err := selectproposer.NewProposerSelector(types.ConsensusParams{}, suite.mockValSet, 100, 0, nil, nil)
	suite.Require().NoError(err)
	testCases := []struct {
		height       int64
		round        int32
		rs           cstypes.RoundState
		mockFn       func(rs cstypes.RoundState)
		wantProposal *types.Proposal
		wantErr      string
	}{
		{
			// no ValidBlock: a new block is created and proposed without a POL
			// round, whatever ValidRound says
			height: 100,
			round:  0,
			rs: cstypes.RoundState{
				Height:           100,
				Round:            0,
				Validators:       suite.mockValSet,
				ValidBlock:       nil,
				LastCommit:       &suite.commitH99R0,
				ValidRound:       0,
				ProposerSelector: vs,
			},
			mockFn: func(rs cstypes.RoundState) {
				suite.mockBlockExec.
					On("CreateProposalBlock",
						mock.Anything,
						rs.Height,
						rs.Round,
						mock.Anything,
						rs.LastCommit,
						rs.LastBlockSeed,
						suite.proposerProTxHash.Bytes(),
						uint64(0)).
					Once().
					Return(suite.blockH100R0, (*types.PartSet)(nil), sm.CurrentRoundState{}, nil)
			},
			wantProposal: freshProposalH100R0,
		},
		{
			height: 100,
			round:  0,
			rs: cstypes.RoundState{
				Height:             100,
				Round:              0,
				Validators:         suite.mockValSet,
				ValidBlock:         suite.blockH100R0,
				ValidBlockParts:    blockParts,
				ValidBlockRecvTime: suite.blockH100R0.Time.Add(100 * time.Millisecond),
				LastCommit:         &suite.commitH99R0,
				ValidRound:         0,
				ProposerSelector:   vs,
			},
			wantProposal: proposalH100R0,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			if tc.mockFn != nil {
				tc.mockFn(tc.rs)
			}
			err := suite.proposer.Create(ctx, tc.height, tc.round, &tc.rs)
			tmrequire.Error(suite.T(), tc.wantErr, err)
			if tc.wantProposal == nil {
				suite.Require().Zero(suite.msgInfoQueue.lanes.buffered())
				suite.Require().Len(suite.msgInfoQueue.sender.internalQueue.ch, 0)
				suite.Require().Len(suite.msgInfoQueue.reader.outCh, 0)
				return
			}
			msg := <-suite.msgInfoQueue.read()
			proposalMessage := msg.Msg.(*ProposalMessage)
			suite.Require().Equal(tc.wantProposal, proposalMessage.Proposal)
			msg = <-suite.msgInfoQueue.read()
			blockPartMessage := msg.Msg.(*BlockPartMessage)
			suite.Require().Equal(tc.rs.Height, blockPartMessage.Height)
			suite.Require().Equal(tc.rs.Round, blockPartMessage.Round)
		})
	}
}

// TestCreateFreshBlockOverUntimelyValidBlockHasNoPOLRound pins the POLRound of
// a proposal whose block was built fresh because the held ValidBlock is not
// timely. The POL round vouches for one block: receivers check the polka at
// POLRound against the proposed block, so a fresh block carrying the
// ValidBlock's round is prevoted nil and the round is wasted. A fresh block has
// no polka behind it, hence POLRound must be -1.
func (suite *ProposalerTestSuite) TestCreateFreshBlockOverUntimelyValidBlockHasNoPOLRound() {
	ctx := context.Background()
	validBlock := suite.blockH100R0
	validParts, err := validBlock.MakePartSet(types.BlockPartSizeBytes)
	suite.Require().NoError(err)

	// Learned an hour after its timestamp, e.g. from a polka seen before (or
	// without) its round-0 proposal, so updateValidBlock dated it on arrival.
	validRecvTime := validBlock.Time.Add(time.Hour)
	sp := suite.committedState.ConsensusParams.Synchrony.SynchronyParamsOrDefaults()
	suite.Require().False(validBlock.IsTimely(validRecvTime, sp, 0), "precondition: ValidBlock must be untimely")

	freshBlock := suite.committedState.MakeBlock(100, []types.Tx{types.Tx("fresh")}, &suite.commitH99R0, nil,
		suite.proposer.privVal.ProTxHash, 0)
	freshParts, err := freshBlock.MakePartSet(types.BlockPartSizeBytes)
	suite.Require().NoError(err)
	freshBlockID := freshBlock.BlockID(freshParts)
	suite.Require().NotEqual(validBlock.BlockID(validParts), freshBlockID, "precondition: blocks must differ")

	rs := cstypes.RoundState{
		Height:             100,
		Round:              1,
		Validators:         suite.mockValSet,
		ProposerSelector:   suite.proposerSelector,
		LastCommit:         &suite.commitH99R0,
		ValidRound:         0,
		ValidBlock:         validBlock,
		ValidBlockParts:    validParts,
		ValidBlockRecvTime: validRecvTime,
	}
	suite.mockBlockExec.
		On("CreateProposalBlock", mock.Anything, rs.Height, rs.Round, mock.Anything, rs.LastCommit, rs.LastBlockSeed, mock.Anything, uint64(0)).
		Once().
		Return(freshBlock, (*types.PartSet)(nil), sm.CurrentRoundState{}, nil)

	suite.Require().NoError(suite.proposer.Create(ctx, rs.Height, rs.Round, &rs))

	msg := <-suite.msgInfoQueue.read()
	proposal := msg.Msg.(*ProposalMessage).Proposal
	suite.Require().Equal(freshBlockID, proposal.BlockID, "untimely ValidBlock must be replaced by a fresh block")
	suite.Require().Equal(int32(-1), proposal.POLRound,
		"a freshly built block has no polka; carrying ValidRound as POLRound makes receivers prevote nil")
}

// From consensus version 3 the proposal carries the witness part set header of
// its block and signs it; below it the proposal is built as before.
func (suite *ProposalerTestSuite) TestCreateProposalCarriesWitnessPartSetHeader() {
	header := types.PartSetHeader{Total: 1, Hash: make([]byte, 32)}
	for _, version := range []int32{2, int32(tmproto.VersionParams_CONSENSUS_VERSION_3)} {
		suite.Run(fmt.Sprint("version ", version), func() {
			ctx := context.Background()
			suite.proposer.committedState.ConsensusParams.Version.ConsensusVersion = version
			defer func() { suite.proposer.committedState = suite.committedState }()

			block := suite.committedState.MakeBlock(100, []types.Tx{types.Tx("fresh")}, &suite.commitH99R0, nil,
				suite.proposer.privVal.ProTxHash, 0)
			block.WitnessPartSetHeader = &header
			rs := cstypes.RoundState{
				Height:           100,
				Round:            0,
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
				LastCommit:       &suite.commitH99R0,
				ValidRound:       -1,
			}
			suite.mockBlockExec.
				On("CreateProposalBlock", mock.Anything, rs.Height, rs.Round, mock.Anything, rs.LastCommit,
					rs.LastBlockSeed, mock.Anything, uint64(0)).
				Once().
				Return(block, (*types.PartSet)(nil), sm.CurrentRoundState{}, nil)

			suite.Require().NoError(suite.proposer.Create(ctx, rs.Height, rs.Round, &rs))
			proposal := (<-suite.msgInfoQueue.read()).Msg.(*ProposalMessage).Proposal
			suite.Require().IsType(&BlockPartMessage{}, (<-suite.msgInfoQueue.read()).Msg, "the block's one part")
			if version < int32(tmproto.VersionParams_CONSENSUS_VERSION_3) {
				suite.Require().Nil(proposal.WitnessPartSetHeader)
				return
			}
			suite.Require().Equal(&header, proposal.WitnessPartSetHeader)
			legacy := *proposal.ToProto()
			legacy.WitnessPartSetHeader = nil
			suite.Require().NotEqual(types.ProposalBlockSignBytes(suite.committedState.ChainID, &legacy),
				types.ProposalBlockSignBytes(suite.committedState.ChainID, proposal.ToProto()),
				"the header is signed")
		})
	}
}

func (suite *ProposalerTestSuite) TestVerifyProposal() {
	ctx := context.Background()
	blockID := suite.blockH100R0.BlockID(nil)
	state := suite.committedState
	proposalH100R0 := types.NewProposal(100, state.LastCoreChainLockedBlockHeight, 0, 0, blockID, suite.blockH100R0.Time)
	suite.signProposal(ctx, proposalH100R0)
	proposalH100R0wrongSig := *proposalH100R0
	proposalH100R0wrongSig.Signature = make([]byte, 96)
	valSet := *suite.mockValSet.Copy()
	proposer := valSet.Proposer()
	proposer.PubKey = nil
	idx, _ := valSet.GetByProTxHash(proposer.ProTxHash)
	valSet.Validators[idx] = proposer

	proposerSelectorNoPubkeys, err := selectproposer.NewProposerSelector(state.ConsensusParams, &valSet,
		100, 0,
		nil, nil)
	require.NoError(suite.T(), err)

	testCases := []struct {
		proposal *types.Proposal
		rs       cstypes.RoundState
		wantErr  string
	}{
		{
			proposal: proposalH100R0,
			rs: cstypes.RoundState{
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
				Height:           proposalH100R0.Height,
				Round:            proposalH100R0.Round,
			},
		},
		{
			proposal: &proposalH100R0wrongSig,
			rs: cstypes.RoundState{
				Commit:           &types.Commit{Height: proposalH100R0.Height, Round: proposalH100R0.Round, BlockID: blockID},
				Validators:       suite.mockValSet,
				ProposerSelector: suite.proposerSelector,
				Height:           proposalH100R0wrongSig.Height,
				Round:            proposalH100R0wrongSig.Round,
			},
			wantErr: ErrInvalidProposalSignature.Error(),
		},
		{
			proposal: proposalH100R0,
			rs: cstypes.RoundState{
				Commit:           nil,
				Validators:       &valSet,
				ProposerSelector: proposerSelectorNoPubkeys,
				Height:           proposalH100R0.Height,
				Round:            proposalH100R0.Round,
			},
			wantErr: ErrUnableToVerifyProposal.Error(),
		},
		{
			proposal: proposalH100R0,
			rs: cstypes.RoundState{
				Commit:           &types.Commit{Height: 99},
				Validators:       &valSet,
				ProposerSelector: proposerSelectorNoPubkeys,
				Height:           proposalH100R0.Height,
				Round:            proposalH100R0.Round,
			},
			wantErr: ErrUnableToVerifyProposal.Error(),
		},
		{
			proposal: proposalH100R0,
			rs: cstypes.RoundState{
				Commit:           &types.Commit{Height: 100, Round: 1},
				Validators:       &valSet,
				ProposerSelector: proposerSelectorNoPubkeys,
				Height:           proposalH100R0.Height,
				Round:            proposalH100R0.Round,
			},
			wantErr: ErrUnableToVerifyProposal.Error(),
		},
		{
			proposal: proposalH100R0,
			rs: cstypes.RoundState{
				Commit:           &types.Commit{Height: 100, Round: 0, BlockID: types.BlockID{Hash: nil}},
				Validators:       &valSet,
				ProposerSelector: proposerSelectorNoPubkeys,
				Height:           proposalH100R0.Height,
				Round:            proposalH100R0.Round,
			},
			wantErr: ErrInvalidProposalForCommit.Error(),
		},
		{
			proposal: proposalH100R0,
			rs: cstypes.RoundState{
				Commit:           &types.Commit{Height: 100, Round: 0, BlockID: proposalH100R0.BlockID},
				Validators:       &valSet,
				ProposerSelector: proposerSelectorNoPubkeys,
				Height:           proposalH100R0.Height,
				Round:            proposalH100R0.Round,
			},
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			_, err := suite.proposer.verifyProposal(context.Background(), tc.proposal, &tc.rs)
			tmrequire.Error(suite.T(), tc.wantErr, err)
		})
	}
}

// TestVerifyProposal_ForgedSignatureMovesCounter pins the operator-visible half
// of the proposal-verification defense: a proposal from the round's real
// proposer whose signature does not verify increments ProposalVerifyFailures and
// does not crash the process. This is the counter a flood is watched by, and it
// is the path an external flood struggles to reach - a proposal that misses the
// live height/round or carries a stale core-chain-locked height is dropped by a
// cheaper gate first - so it is pinned here where the message reaches the check
// deterministically.
func (suite *ProposalerTestSuite) TestVerifyProposal_ForgedSignatureMovesCounter() {
	ctx := context.Background()
	state := suite.committedState
	blockID := suite.blockH100R0.BlockID(nil)

	// A proposal for the round's real proposer, at the current height/round and
	// core height, so it clears every gate ahead of the signature check; the
	// signature itself is forged, so the check is what rejects it.
	proposal := types.NewProposal(100, state.LastCoreChainLockedBlockHeight, 0, 0, blockID, suite.blockH100R0.Time)
	proposal.Signature = make([]byte, 96)

	counter := &recordingCounter{}
	metrics := NopMetrics()
	metrics.ProposalVerifyFailures = counter
	proposer := *suite.proposer
	proposer.metrics = metrics

	rs := cstypes.RoundState{
		Validators:       suite.mockValSet,
		ProposerSelector: suite.proposerSelector,
		Height:           proposal.Height,
		Round:            proposal.Round,
	}

	_, err := proposer.verifyProposal(ctx, proposal, &rs)
	suite.Require().ErrorIs(err, ErrInvalidProposalSignature)
	suite.Require().Equal(float64(1), counter.value,
		"a proposal that fails signature verification must move ProposalVerifyFailures")
}

func (suite *ProposalerTestSuite) signProposal(ctx context.Context, proposal *types.Proposal) {
	protoProposal := proposal.ToProto()
	_, err := suite.mockPrivVals[0].SignProposal(ctx, suite.committedState.ChainID, suite.mockValSet.QuorumType, suite.mockValSet.QuorumHash, protoProposal)
	proposal.Signature = protoProposal.Signature
	suite.Require().NoError(err)
}
