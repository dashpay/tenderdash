package consensus

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

type PrevoterTestSuite struct {
	suite.Suite

	privVal         privValidator
	logger          *log.TestingLogger
	valSet          *types.ValidatorSet
	mockWAL         *mockWAL
	mockQueueSender *mockQueueSender
	mockExecutor    *mocks.Executor
	voteSigner      *voteSigner
	blockExecutor   *blockExecutor
	prevoter        *prevoter
	testSigner      testSigner
}

func TestPrevoter(t *testing.T) {
	suite.Run(t, new(PrevoterTestSuite))
}

func (suite *PrevoterTestSuite) SetupTest() {
	valSet, privVals := factory.MockValidatorSet()
	suite.valSet = valSet
	proTxHash, err := privVals[0].GetProTxHash(context.Background())
	suite.Require().NoError(err)
	suite.privVal = privValidator{
		PrivValidator: privVals[0],
		ProTxHash:     proTxHash,
	}
	suite.logger = log.NewTestingLogger(suite.T())
	suite.mockQueueSender = newMockQueueSender(suite.T())
	suite.mockWAL = newMockWAL(suite.T())
	suite.mockExecutor = mocks.NewExecutor(suite.T())
	suite.voteSigner = &voteSigner{
		privValidator: suite.privVal,
		logger:        suite.logger,
		queueSender:   suite.mockQueueSender,
		wal:           suite.mockWAL,
		voteExtender:  suite.mockExecutor,
	}
	suite.blockExecutor = &blockExecutor{
		logger:        suite.logger,
		privValidator: suite.privVal,
		blockExec:     suite.mockExecutor,
	}
	suite.prevoter = newPrevote(
		suite.logger,
		suite.voteSigner,
		suite.blockExecutor,
		NopMetrics(),
	)
	suite.testSigner = testSigner{
		privVals: privVals,
		valSet:   valSet,
		logger:   suite.logger,
	}
}

func (suite *PrevoterTestSuite) TestDo() {
	ctx := context.Background()
	suite.mockWAL.On("FlushAndSync").Maybe().Return(nil)
	currState := sm.CurrentRoundState{}

	validStateData := suite.makeValidStateData()
	testCases := []struct {
		state               sm.State
		rs                  cstypes.RoundState
		wantBlockID         types.BlockID
		ppErr               error
		wantErr             string
		wantLog             string
		mockProcessProposal bool
		mockValidateBlock   bool
	}{
		{
			// prevote is invalid, but returns nil
			state:       sm.State{Validators: suite.valSet},
			rs:          cstypes.RoundState{Validators: suite.valSet},
			wantBlockID: types.BlockID{},
			wantLog:     "proposal-block is nil",
		},
		{
			// process-proposal error
			state:               validStateData.state,
			rs:                  validStateData.RoundState,
			wantBlockID:         types.BlockID{},
			ppErr:               sm.ErrBlockRejected,
			wantErr:             sm.ErrBlockRejected.Error(),
			mockProcessProposal: true,
		},
		{
			state:               validStateData.state,
			rs:                  validStateData.RoundState,
			wantBlockID:         validStateData.Proposal.BlockID,
			mockProcessProposal: true,
			mockValidateBlock:   true,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			stateData := StateData{
				state:      tc.state,
				RoundState: tc.rs,
			}
			if tc.mockProcessProposal {
				suite.mockExecutor.
					On("ProcessProposal", ctx, mock.Anything, mock.Anything, int32(0), mock.Anything, true, types.VerifiedCommit{}).
					Once().
					Return(currState, tc.ppErr)
			}
			if tc.mockValidateBlock {
				suite.mockExecutor.
					On("ValidateBlockWithRoundState", ctx, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Once().
					Return(nil)
			}
			fn := mock.MatchedBy(func(voteMsg *VoteMessage) bool {
				return tc.wantBlockID.Equals(voteMsg.Vote.BlockID)
			})
			if tc.wantLog != "" {
				suite.logger.AssertMatch(regexp.MustCompile(tc.wantLog))
			}
			suite.mockQueueSender.
				On("send", mock.Anything, fn, types.NodeID("")).
				Once().
				Return(nil)
			err := suite.prevoter.Do(ctx, &stateData)
			tmrequire.Error(suite.T(), tc.wantErr, err)
		})
	}
}

// TestDoPanicsOnProcessProposalFailure pins the panic text for a ProcessProposal
// error that is neither a rejection nor an invalid block.
func (suite *PrevoterTestSuite) TestDoPanicsOnProcessProposalFailure() {
	ctx := context.Background()
	validStateData := suite.makeValidStateData()
	stateData := StateData{state: validStateData.state, RoundState: validStateData.RoundState}
	suite.mockExecutor.
		On("ProcessProposal", ctx, mock.Anything, mock.Anything, int32(0), mock.Anything, true, types.VerifiedCommit{}).
		Once().
		Return(sm.CurrentRoundState{}, errors.New("ProcessProposal abci method: client has stopped"))
	suite.PanicsWithValue("process proposal: ProcessProposal abci method: client has stopped", func() {
		_ = suite.prevoter.Do(ctx, &stateData)
	})
}

func (suite *PrevoterTestSuite) TestCheckProposalBlock() {
	testCases := []struct {
		modifier func(stateData *StateData)
		want     bool
	}{
		{
			modifier: func(stateData *StateData) {
				stateData.Proposal.POLRound = 0
			},
			want: false,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.LockedRound = 0
				stateData.LockedBlock = &types.Block{}
			},
			want: false,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.LockedRound = 0
			},
			want: true,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.LockedBlock = &types.Block{}
			},
			want: true,
		},
		{
			want: true,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			stateData := suite.makeValidStateData()
			if tc.modifier != nil {
				tc.modifier(&stateData)
			}
			suite.Equal(tc.want, suite.prevoter.checkProposalBlock(stateData.RoundState))
		})
	}
}

func (suite *PrevoterTestSuite) TestDoProposerProTxHash() {
	for _, tc := range []struct {
		name       string
		round      int32
		polRound   int32
		wrong      bool
		pol        bool
		otherBlock bool
		wantVote   bool
	}{
		{name: "new block round zero", polRound: -1, wantVote: true},
		{name: "new block later round", round: 1, polRound: -1, wantVote: true},
		{name: "wrong proposer round zero", polRound: -1, wrong: true},
		{name: "predecessor capture", round: 1, polRound: -1, wrong: true},
		{name: "reproposal retains original proposer", round: 1, polRound: 0, wrong: true, pol: true, wantVote: true},
		{name: "claimed POL without votes", round: 1, polRound: 0, wrong: true},
		{name: "POL for another block", round: 1, polRound: 0, wrong: true, pol: true, otherBlock: true},
	} {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			stateData := suite.makeValidStateData()
			stateData.Round = tc.round
			stateData.Proposal.Round = tc.round
			stateData.Proposal.POLRound = tc.polRound
			proposer, err := stateData.ProposerSelector.GetProposer(stateData.Height, tc.round)
			suite.Require().NoError(err)
			stateData.ProposalBlock.ProposerProTxHash = proposer.ProTxHash
			if tc.wrong {
				index, _ := suite.valSet.GetByProTxHash(proposer.ProTxHash)
				size := int32(suite.valSet.Size())
				stateData.ProposalBlock.ProposerProTxHash = suite.valSet.GetByIndex((index + size - 1) % size).ProTxHash
			}
			stateData.ProposalBlockParts, err = stateData.ProposalBlock.MakePartSet(types.BlockPartSizeBytes)
			suite.Require().NoError(err)
			stateData.Proposal.BlockID = stateData.ProposalBlock.BlockID(stateData.ProposalBlockParts)
			if tc.pol {
				stateData.Votes = suite.makeHeightVoteSetMaj23(stateData, tc.polRound)
			}
			if tc.otherBlock {
				// Keep the POL for the original block while proposing a different complete identity.
				stateData.ProposalBlock.ProposedAppVersion++
				stateData.ProposalBlockParts, err = stateData.ProposalBlock.MakePartSet(types.BlockPartSizeBytes)
				suite.Require().NoError(err)
				stateData.Proposal.BlockID = stateData.ProposalBlock.BlockID(stateData.ProposalBlockParts)
			}
			rejectBeforeProcess := tc.wrong && tc.polRound == -1
			if !rejectBeforeProcess {
				suite.mockExecutor.On("ProcessProposal", mock.Anything, mock.Anything, mock.Anything, tc.round,
					mock.Anything, true, types.VerifiedCommit{}).Once().Return(sm.CurrentRoundState{}, nil)
				suite.mockExecutor.On("ValidateBlockWithRoundState", mock.Anything, mock.Anything,
					mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
			}
			wantBlockID := types.BlockID{}
			if tc.wantVote {
				wantBlockID = stateData.Proposal.BlockID
			}
			suite.mockWAL.On("FlushAndSync").Return(nil)
			suite.mockQueueSender.On("send", mock.Anything, mock.MatchedBy(func(msg *VoteMessage) bool {
				return msg.Vote.Type == tmproto.PrevoteType && msg.Vote.BlockID.Equals(wantBlockID)
			}), types.NodeID("")).Once().Return(nil)
			suite.Require().NoError(suite.prevoter.Do(context.Background(), &stateData))
			if rejectBeforeProcess {
				suite.mockExecutor.AssertNotCalled(suite.T(), "ProcessProposal", mock.Anything, mock.Anything,
					mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

func (suite *PrevoterTestSuite) makeHeightVoteSetMaj23(stateData StateData, round int32) *cstypes.HeightVoteSet {
	ctx := context.Background()
	vote1 := types.Vote{
		Type:               tmproto.PrevoteType,
		Height:             stateData.Height,
		Round:              round,
		BlockID:            stateData.Proposal.BlockID,
		ValidatorProTxHash: suite.valSet.Validators[0].ProTxHash,
		ValidatorIndex:     0,
	}
	vote2 := types.Vote{
		Type:               tmproto.PrevoteType,
		Height:             stateData.Height,
		Round:              round,
		BlockID:            stateData.Proposal.BlockID,
		ValidatorProTxHash: suite.valSet.Validators[1].ProTxHash,
		ValidatorIndex:     1,
	}
	err := suite.testSigner.signVotes(ctx, &vote1, &vote2)
	suite.NoError(err)
	votesMaj23 := cstypes.NewHeightVoteSet("test-chain", 1000, suite.valSet)
	_, _ = votesMaj23.AddVote(&vote1)
	_, _ = votesMaj23.AddVote(&vote2)
	return votesMaj23
}

func (suite *PrevoterTestSuite) TestCheckPrevoteMaj23() {
	validStateData := suite.makeValidStateData()
	validStateData.Votes = suite.makeHeightVoteSetMaj23(validStateData, 0)
	testCases := []struct {
		modifier func(stateData *StateData)
		want     bool
	}{
		{
			modifier: func(stateData *StateData) {
				stateData.Proposal.POLRound = 0
				stateData.Round = 1
			},
			want: true,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.Proposal.POLRound = 0
				stateData.LockedRound = 1
				stateData.Round = 1
			},
			want: true,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.LockedBlock = &types.Block{}
				stateData.Proposal.POLRound = 0
				stateData.LockedRound = 1
				stateData.Round = 1
			},
			want: false,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.Proposal.POLRound = 0
				stateData.Round = 0
			},
			want: false,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.Proposal.POLRound = -1
				stateData.Votes = suite.makeHeightVoteSetMaj23(validStateData, -1)
			},
			want: false,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.ProposalBlock = &types.Block{}
			},
			want: false,
		},
		{
			modifier: func(stateData *StateData) {
				stateData.Votes = cstypes.NewHeightVoteSet("test-chain", 1000, suite.valSet)
			},
			want: false,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			stateData := validStateData
			if tc.modifier != nil {
				tc.modifier(&stateData)
			}
			suite.Equal(tc.want, suite.prevoter.checkPrevoteMaj23(stateData.RoundState))
		})
	}
}

func (suite *PrevoterTestSuite) makeValidStateData() StateData {
	now := tmtime.Now()
	validState := sm.State{
		InitialHeight: 1000,
		LastBlockTime: now,
		Validators:    suite.valSet,
	}
	block := &types.Block{
		Header: types.Header{
			Time:              now,
			ValidatorsHash:    []byte{1, 2, 3, 4},
			ProposerProTxHash: suite.valSet.Proposer().ProTxHash,
		},
		Data: types.Data{
			Txs: types.Txs{[]byte{1}, []byte{2}},
		},
		LastCommit: &types.Commit{},
	}
	validBlockID := block.BlockID(nil)
	validRoundState := cstypes.RoundState{
		Height:        1000,
		ProposalBlock: block,
		LockedBlock:   block,
		LockedRound:   -1,
		Proposal: &types.Proposal{
			Height:    1000,
			Timestamp: now,
			POLRound:  -1,
			BlockID:   validBlockID,
		},
		Validators: suite.valSet,
		Votes:      cstypes.NewHeightVoteSet("test-chain", 1000, suite.valSet),
	}
	selector, err := selectproposer.NewHeightRoundProposerSelector(suite.valSet.Copy(), 1000, 0, nil, suite.logger)
	suite.Require().NoError(err)
	validRoundState.ProposerSelector = selector
	return StateData{
		state:      validState,
		RoundState: validRoundState,
	}
}

func (suite *PrevoterTestSuite) TestCompleteLockedBlockIdentity() {
	for _, polRound := range []int32{-1, 0} {
		suite.Run(fmt.Sprintf("POL round %d", polRound), func() {
			sd := suite.makeValidStateData()
			sd.Round, sd.LockedRound, sd.Proposal.POLRound = 2, 1, polRound
			sd.Votes = suite.makeHeightVoteSetMaj23(sd, 0)
			sd.LockedBlock = &types.Block{Header: sd.ProposalBlock.Header, Data: sd.ProposalBlock.Data, LastCommit: sd.ProposalBlock.LastCommit}
			sd.LockedBlock.CoreChainLockedHeight++
			suite.Equal(sd.ProposalBlock.Hash(), sd.LockedBlock.Hash())
			suite.False(suite.prevoter.shouldVoteBeSent(sd.RoundState), "a matching legacy hash does not release a different lock")
		})
	}
}

func (suite *PrevoterTestSuite) TestCompletePolkaIdentity() {
	sd := suite.makeValidStateData()
	sd.Round, sd.Proposal.POLRound = 1, 0
	sd.Votes = suite.makeHeightVoteSetMaj23(sd, 0)
	sd.ProposalBlock.CoreChainLockedHeight++
	suite.Equal(sd.Proposal.BlockID.Hash, sd.ProposalBlock.Hash())
	suite.False(suite.prevoter.checkPrevoteMaj23(sd.RoundState), "the polka must attest the complete proposed value")
}
