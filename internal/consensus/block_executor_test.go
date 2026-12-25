package consensus

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/dashpay/tenderdash/crypto"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	smmocks "github.com/dashpay/tenderdash/internal/state/mocks"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/types/mocks"
)

type BlockExecutorTestSuite struct {
	suite.Suite

	blockExec     *blockExecutor
	mockPrivVal   *mocks.PrivValidator
	mockBlockExec *smmocks.Executor
}

func TestBlockExecutor(t *testing.T) {
	suite.Run(t, new(BlockExecutorTestSuite))
}

func (suite *BlockExecutorTestSuite) SetupTest() {
	logger := log.NewTestingLogger(suite.T())
	suite.mockPrivVal = mocks.NewPrivValidator(suite.T())
	suite.mockBlockExec = smmocks.NewExecutor(suite.T())
	suite.blockExec = &blockExecutor{
		logger: logger,
		privValidator: privValidator{
			PrivValidator: suite.mockPrivVal,
			ProTxHash:     crypto.RandProTxHash(),
		},
		blockExec:          suite.mockBlockExec,
		proposedAppVersion: 0,
	}
}

func (suite *BlockExecutorTestSuite) TestCreate() {
	ctx := context.Background()
	commitH99R0 := &types.Commit{
		Height: 99,
		Round:  0,
	}
	emptyCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	testCases := []struct {
		round         int32
		initialHeight int64
		height        int64
		lastCommit    *types.Commit
		wantCommit    *types.Commit
		wantBlock     *types.Block
		wantCRS       sm.CurrentRoundState
	}{
		{
			round:         0,
			height:        1,
			initialHeight: 1,
			wantCommit:    emptyCommit,
			wantBlock: &types.Block{
				Header: types.Header{
					Height:  1,
					AppHash: []byte("H1R0"),
				},
			},
			wantCRS: sm.CurrentRoundState{
				AppHash: []byte("H1R0"),
			},
		},
		{
			round:         0,
			height:        100,
			initialHeight: 1,
			lastCommit:    commitH99R0,
			wantCommit:    commitH99R0,
			wantBlock: &types.Block{
				Header: types.Header{
					Height:  1,
					AppHash: []byte("H100R0"),
				},
			},
			wantCRS: sm.CurrentRoundState{
				AppHash: []byte("H100R0"),
			},
		},
		{
			round:         0,
			height:        100,
			initialHeight: 1,
			lastCommit:    nil,
			wantCommit:    nil,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			stateData := StateData{
				RoundState: cstypes.RoundState{
					Height:     tc.height,
					LastCommit: tc.lastCommit,
				},
				state: sm.State{
					InitialHeight: tc.initialHeight,
				},
			}
			suite.blockExec.committedState = stateData.state
			if tc.wantCommit != nil {
				suite.mockBlockExec.
					On(
						"CreateProposalBlock",
						mock.Anything,
						tc.height,
						tc.round,
						stateData.state,
						tc.wantCommit,
						stateData.LastBlockSeed,
						suite.blockExec.privValidator.ProTxHash.Bytes(),
						suite.blockExec.proposedAppVersion,
					).
					Once().
					Return(tc.wantBlock, (*types.PartSet)(nil), tc.wantCRS, nil)
			}
			actualBlock, _, err := suite.blockExec.create(ctx, &stateData.RoundState, tc.round)
			require.NoError(suite.T(), err)
			require.Equal(suite.T(), tc.wantBlock, actualBlock)
			require.Equal(suite.T(), tc.wantCRS, stateData.CurrentRoundState)
		})
	}
}

func (suite *BlockExecutorTestSuite) TestProcess() {
	ctx := context.Background()
	const round = int32(0)
	wantDefaultCRS := sm.CurrentRoundState{
		AppHash: []byte("want this app hash"),
	}
	processProposalCRS := sm.CurrentRoundState{
		Base: sm.State{
			LastBlockHeight: 99,
		},
		Params:      sm.RoundParams{Source: sm.ProcessProposalSource},
		Round:       0,
		AppHash:     []byte("1234"),
		ResultsHash: []byte("4321"),
	}
	testCases := []struct {
		header  types.Header
		crs     sm.CurrentRoundState
		wantCRS sm.CurrentRoundState
		wantErr string
	}{
		{
			crs: sm.CurrentRoundState{
				Params: sm.RoundParams{Source: ""},
			},
			wantCRS: wantDefaultCRS,
		},
		{
			crs: sm.CurrentRoundState{
				Params: sm.RoundParams{Source: ""},
			},
			wantErr: "process-proposal error",
		},
		{
			crs: sm.CurrentRoundState{
				Params: sm.RoundParams{Source: sm.InitChainSource},
			},
			wantCRS: wantDefaultCRS,
		},
		{
			crs: sm.CurrentRoundState{
				Params: sm.RoundParams{Source: sm.PrepareProposalSource},
			},
			wantCRS: wantDefaultCRS,
		},
		{
			crs: processProposalCRS,
			// header doesn't match on processProposalCRS
			// AppHash is different
			header: types.Header{
				Height:      100,
				AppHash:     []byte(""),
				ResultsHash: []byte("4321"),
			},
			wantCRS: processProposalCRS,
		},
		{
			crs: processProposalCRS,
			header: types.Header{
				Height:      100,
				AppHash:     []byte("1234"),
				ResultsHash: []byte("4321"),
			},
			wantCRS: processProposalCRS,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			stateData := StateData{
				RoundState: cstypes.RoundState{
					ProposalBlock: &types.Block{
						Header: tc.header,
					},
					CurrentRoundState: tc.crs,
				},
				state: sm.State{},
			}
			var wantErr error
			if tc.wantErr != "" {
				wantErr = errors.New(tc.wantErr)
			}
			suite.mockBlockExec.
				On(
					"ProcessProposal",
					mock.Anything,
					stateData.ProposalBlock,
					sm.BlockWitnesses{},
					round,
					stateData.state,
					true,
					types.VerifiedCommit{},
				).
				Once().
				Return(tc.wantCRS, wantErr)
			err := suite.blockExec.ensureProcess(ctx, &stateData.RoundState, round)
			tmrequire.Error(suite.T(), tc.wantErr, err)
			require.Equal(suite.T(), tc.wantCRS, stateData.CurrentRoundState)
		})
	}
}

func (suite *BlockExecutorTestSuite) TestConcurrentCommittedStateUpdate() {
	ctx := context.Background()
	state := sm.State{InitialHeight: 1}
	suite.blockExec.setCommittedState(state)
	block := &types.Block{Header: types.Header{Height: 1}}
	suite.mockBlockExec.On("CreateProposalBlock", mock.Anything, int64(1), int32(0),
		state, mock.Anything, mock.Anything, mock.Anything, uint64(0)).
		Return(block, (*types.PartSet)(nil), sm.CurrentRoundState{}, nil)
	suite.mockBlockExec.On("ProcessProposal", mock.Anything, block, mock.Anything, int32(0),
		state, true, types.VerifiedCommit{}).
		Return(sm.CurrentRoundState{}, nil)

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				suite.blockExec.setCommittedState(state)
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()

	for range 100 {
		rs := cstypes.RoundState{Height: 1, ProposalBlock: block}
		got, _, err := suite.blockExec.create(ctx, &rs, 0)
		suite.Require().NoError(err)
		suite.Require().Same(block, got)
		suite.Require().NoError(suite.blockExec.ensureProcess(ctx, &rs, 0))
	}
}

func (suite *BlockExecutorTestSuite) TestProcessExactBlock() {
	for _, kind := range []string{"different hash", "same hash", "different parts", "different sidecar"} {
		suite.Run(kind, func() {
			ctx := context.Background()
			block := &types.Block{Header: types.Header{Height: 1, ValidatorsHash: []byte("validators")}, LastCommit: &types.Commit{}}
			parts, err := block.MakePartSet(types.BlockPartSizeBytes)
			suite.Require().NoError(err)
			rs := cstypes.RoundState{Height: 1, ProposalBlock: block, ProposalBlockParts: parts}
			crs := sm.CurrentRoundState{Base: sm.State{InitialHeight: 1}, Params: sm.RoundParams{Source: sm.ProcessProposalSource}}
			suite.mockBlockExec.On("ProcessProposal", ctx, block, mock.Anything, int32(0), sm.State{}, true, types.VerifiedCommit{}).Once().Return(crs, nil)
			suite.Require().NoError(suite.blockExec.ensureProcess(ctx, &rs, 0))
			suite.Require().True(processedFor(&rs, 0))
			suite.Require().NoError(suite.blockExec.ensureProcess(ctx, &rs, 0), "unchanged block and round reuse the result")

			replacement := &types.Block{Header: block.Header, LastCommit: block.LastCommit}
			partSize := types.BlockPartSizeBytes
			switch kind {
			case "different hash":
				replacement.ProposedAppVersion++
			case "same hash":
				replacement.CoreChainLockedHeight++
			case "different parts":
				partSize = 16
			case "different sidecar":
				replacement.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: make([]byte, 32)}
			}
			replacementParts, err := replacement.MakePartSet(partSize)
			suite.Require().NoError(err)
			suite.Require().False(block.BlockID(parts).Equals(replacement.BlockID(replacementParts)))
			rs.ProposalBlock, rs.ProposalBlockParts = replacement, replacementParts
			if header := replacement.WitnessPartSetHeader; header != nil {
				rs.ProposalWitness = &cstypes.BlockWitness{Header: *header, Parts: types.NewPartSetFromHeader(*header),
					Verdict: cstypes.WitnessValid, FromBlock: true}
			}
			suite.Require().False(processedFor(&rs, 0), "equal execution outputs do not identify the processed proposal")
			suite.mockBlockExec.On("ProcessProposal", ctx, replacement, mock.Anything, int32(0), sm.State{}, true, types.VerifiedCommit{}).Once().Return(crs, nil)
			suite.Require().NoError(suite.blockExec.ensureProcess(ctx, &rs, 0))
			suite.Require().True(processedFor(&rs, 0))
		})
	}
}

// A result reached with witnesses omitted never counts as processed: consensus
// supplies the witnesses.
func (suite *BlockExecutorTestSuite) TestProcessedForRefusesOmittedWitnesses() {
	block := &types.Block{Header: types.Header{Height: 1, ValidatorsHash: []byte("validators")}, LastCommit: &types.Commit{}}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	suite.Require().NoError(err)
	rs := cstypes.RoundState{Height: 1, ProposalBlock: block, ProposalBlockParts: parts,
		ProcessedBlockID: block.BlockID(parts),
		CurrentRoundState: sm.CurrentRoundState{Base: sm.State{InitialHeight: 1},
			Params: sm.RoundParams{Source: sm.ProcessProposalSource}}}
	suite.Require().True(processedFor(&rs, 0))
	rs.WitnessesOmitted = true
	suite.Require().False(processedFor(&rs, 0))
}
