package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/eventbus"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

type AddVoteTestSuite struct {
	suite.Suite

	logger    log.Logger
	metrics   *Metrics
	emitter   *eventemitter.EventEmitter
	eventbus  *eventbus.EventBus
	publisher *EventPublisher
	signer    testSigner
	valSet    *types.ValidatorSet
}

func TestAddVote(t *testing.T) {
	suite.Run(t, new(AddVoteTestSuite))
}

func (suite *AddVoteTestSuite) SetupTest() {
	ctx := context.Background()
	suite.logger = log.NewTestingLogger(suite.T())
	suite.metrics = NopMetrics()
	suite.emitter = eventemitter.New()
	suite.eventbus = eventbus.NewDefault(suite.logger)
	err := suite.eventbus.Start(ctx)
	suite.NoError(err)
	suite.publisher = &EventPublisher{eventBus: suite.eventbus, emitter: suite.emitter}
	valSet, privVals := factory.MockValidatorSet()
	suite.signer = testSigner{privVals: privVals, valSet: valSet}
	suite.valSet = valSet
}

func (suite *AddVoteTestSuite) TearDownTest() {
	suite.eventbus.Stop()
}

func (suite *AddVoteTestSuite) TestAddVoteAction() {
	ctx := context.Background()
	prevoteCalled := false
	precommitCalled := false
	cmd := AddVoteAction{
		prevote: func(_ctx context.Context, _stateData *StateData, _vote *types.Vote) (bool, error) {
			prevoteCalled = true
			return true, nil
		},
		precommit: func(_ctx context.Context, _stateData *StateData, _vote *types.Vote) (bool, error) {
			precommitCalled = true
			return true, nil
		},
	}
	testCases := []struct {
		vote          *types.Vote
		wantPrevote   bool
		wantPrecommit bool
	}{
		{
			vote:        &types.Vote{Type: tmproto.PrevoteType},
			wantPrevote: true,
		},
		{
			vote:          &types.Vote{Type: tmproto.PrecommitType},
			wantPrecommit: true,
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			prevoteCalled = false
			precommitCalled = false
			stateEvent := StateEvent{
				Data: &AddVoteEvent{
					Vote: tc.vote,
				},
			}
			err := cmd.Execute(ctx, stateEvent)
			suite.NoError(err)
			suite.Equal(tc.wantPrevote, prevoteCalled)
			suite.Equal(tc.wantPrecommit, precommitCalled)
		})
	}
}

func TestAddVoteActionRecordsPeerVerificationBudgetDrop(t *testing.T) {
	testCases := []struct {
		name            string
		peerID          types.NodeID
		fromReplay      bool
		verificationErr error
		wantDrops       float64
	}{
		{
			name:            "remote vote",
			peerID:          "peer",
			verificationErr: types.ErrVerificationBudgetExhausted,
			wantDrops:       1,
		},
		{
			name:            "remote non-budget error",
			peerID:          "peer",
			verificationErr: errors.New("signature verification failed"),
		},
		{
			name:            "local vote",
			verificationErr: types.ErrVerificationBudgetExhausted,
		},
		{
			name:            "replayed vote",
			peerID:          "peer",
			fromReplay:      true,
			verificationErr: types.ErrVerificationBudgetExhausted,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			counter := &recordingCounter{}
			metrics := NopMetrics()
			metrics.VerificationBudgetDrops = counter
			action := AddVoteAction{
				metrics: metrics,
				prevote: func(context.Context, *StateData, *types.Vote) (bool, error) {
					return false, tc.verificationErr
				},
			}

			err := action.Execute(context.Background(), StateEvent{
				Data: &AddVoteEvent{
					Vote:       &types.Vote{Type: tmproto.PrevoteType},
					PeerID:     tc.peerID,
					FromReplay: tc.fromReplay,
				},
			})

			require.ErrorIs(t, err, tc.verificationErr)
			require.Equal(t, tc.wantDrops, counter.value)
		})
	}
}

func (suite *AddVoteTestSuite) TestAddVoteToVoteSet() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const H100 = int64(100)
	eventFired := false
	suite.emitter.AddListener(types.EventVoteValue, func(_data eventemitter.EventData) error {
		eventFired = true
		return nil
	})
	fn := addVoteToVoteSetFunc(suite.metrics, suite.publisher, nilWAL{}, log.NewNopLogger())
	stateData := &StateData{
		state: sm.State{
			Validators: suite.valSet,
		},
		RoundState: cstypes.RoundState{
			Round: 0,
			Votes: cstypes.NewHeightVoteSet(factory.DefaultTestChainID, H100, suite.valSet),
		},
	}
	val0 := suite.valSet.Validators[0]
	blockID := types.BlockID{
		Hash: tmbytes.MustHexDecode("1D03D1D81E94A099042736D40BD9681B867321443FF58A4568E274DBD83BFFEB"),
	}
	voteH100R0 := types.Vote{
		Type:               tmproto.PrevoteType,
		Height:             H100,
		Round:              0,
		BlockID:            blockID,
		ValidatorProTxHash: val0.ProTxHash,
		ValidatorIndex:     0,
	}
	voteH100R1 := voteH100R0
	voteH100R1.Round = 1
	err := suite.signer.signVotes(ctx, &voteH100R0, &voteH100R1)
	require.NoError(suite.T(), err)
	testCases := []struct {
		vote           types.Vote
		wantAdded      bool
		wantErr        string
		wantFiredEvent bool
	}{
		{
			vote: types.Vote{},
		},
		{
			vote:           voteH100R0,
			wantAdded:      true,
			wantFiredEvent: true,
		},
		{
			vote:           voteH100R1,
			wantAdded:      true,
			wantFiredEvent: true,
		},
	}
	for i, tc := range testCases {
		eventFired = false
		suite.Run(fmt.Sprintf("%d", i), func() {
			stateData.Votes = cstypes.NewHeightVoteSet(factory.DefaultTestChainID, H100, suite.valSet)
			added, err := fn(ctx, stateData, &tc.vote)
			suite.NoError(err)
			suite.Equal(tc.wantAdded, added)
			suite.Equal(tc.wantFiredEvent, eventFired)
		})
	}
}

func (suite *AddVoteTestSuite) TestRejectedCatchupPrevotesPreserveAllowance() {
	ctx := context.Background()
	const height = int64(100)
	stateData := &StateData{
		RoundState: cstypes.RoundState{
			Height:     height,
			Validators: suite.valSet,
			Votes:      cstypes.NewHeightVoteSet(factory.DefaultTestChainID, height, suite.valSet),
		},
	}
	action := &AddVoteAction{
		metrics: suite.metrics,
		prevote: addVoteValidateVoteMw()(addVoteToVoteSetFunc(suite.metrics, suite.publisher, nilWAL{}, log.NewNopLogger())),
	}
	for round := int32(10); round < 13; round++ {
		vote := &types.Vote{
			Type:               tmproto.PrevoteType,
			Height:             height,
			Round:              round,
			ValidatorIndex:     0,
			ValidatorProTxHash: suite.valSet.GetByIndex(0).ProTxHash,
			BlockSignature:     make([]byte, types.SignatureSize),
		}
		if round == 12 {
			suite.Require().NoError(suite.signer.signVotes(ctx, vote))
		}
		suite.Require().NoError(vote.ValidateBasic())
		err := action.Execute(ctx, StateEvent{
			StateData: stateData,
			Data:      &AddVoteEvent{Vote: vote},
		})
		if round < 12 {
			suite.Require().ErrorIs(err, types.ErrVoteInvalidBlockSignature)
		} else {
			suite.Require().NoError(err)
			suite.Require().Same(vote, stateData.Votes.Prevotes(round).GetByIndex(0))
		}
	}
}

func (suite *AddVoteTestSuite) TestAddVoteUpdateValidBlockMw() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eventFired := false
	suite.emitter.AddListener(types.EventValidBlockValue, func(_data eventemitter.EventData) error {
		eventFired = true
		return nil
	})
	val0 := suite.valSet.Validators[0]
	val1 := suite.valSet.Validators[1]
	blockID := types.BlockID{
		Hash: tmbytes.MustHexDecode("1D03D1D81E94A099042736D40BD9681B867321443FF58A4568E274DBD83BFFEB"),
	}
	voteH100R0V0 := types.Vote{
		Type:               tmproto.PrevoteType,
		Height:             100,
		Round:              0,
		BlockID:            blockID,
		ValidatorProTxHash: val0.ProTxHash,
		ValidatorIndex:     0,
	}
	voteH100R0V1 := voteH100R0V0
	voteH100R0V1.ValidatorProTxHash = val1.ProTxHash
	voteH100R0V1.ValidatorIndex = 1
	voteNilH100R0V0 := voteH100R0V0
	voteNilH100R0V0.BlockID = types.BlockID{}
	err := suite.signer.signVotes(ctx, &voteH100R0V0, &voteH100R0V1, &voteNilH100R0V0)
	suite.NoError(err)
	returnAdded := true
	var returnError error
	mockFn := func(_ctx context.Context, _stateData *StateData, _vote *types.Vote) (bool, error) {
		return returnAdded, returnError
	}
	fn := addVoteUpdateValidBlockMw(suite.publisher, &blockExecutor{logger: log.NewNopLogger()})(mockFn)
	testCases := []struct {
		presetVotes      []types.Vote
		vote             types.Vote
		wantAdded        bool
		wantErr          string
		wantFiredEvent   bool
		returnAdded      bool
		returnError      error
		wantStateDataVer int64
	}{
		{
			presetVotes:      []types.Vote{voteH100R0V0, voteH100R0V1},
			vote:             voteH100R0V1,
			wantAdded:        true,
			wantFiredEvent:   true,
			returnAdded:      true,
			wantStateDataVer: 1,
		},
		{
			presetVotes:    []types.Vote{voteH100R0V0},
			vote:           voteH100R0V0,
			wantAdded:      true,
			wantFiredEvent: false,
			returnAdded:    true,
		},
		{
			vote:           voteH100R0V0,
			wantAdded:      true,
			wantFiredEvent: false,
			returnAdded:    true,
			returnError:    nil,
		},
		{
			presetVotes:    []types.Vote{voteNilH100R0V0},
			vote:           voteNilH100R0V0,
			wantAdded:      true,
			wantFiredEvent: false,
			returnAdded:    true,
			returnError:    nil,
		},
		{
			wantAdded:      false,
			wantFiredEvent: false,
			returnAdded:    false,
			returnError:    nil,
		},
		{
			wantAdded:      true,
			wantErr:        "error",
			wantFiredEvent: false,
			returnAdded:    true,
			returnError:    errors.New("error"),
		},
	}
	for i, tc := range testCases {
		suite.Run(fmt.Sprintf("test-case #%d", i), func() {
			hvs := cstypes.NewHeightVoteSet(factory.DefaultTestChainID, 100, suite.valSet)
			for _, vote := range tc.presetVotes {
				added, err := hvs.AddVote(&vote)
				suite.NoError(err)
				suite.True(added)
			}
			eventFired = false
			returnAdded = tc.returnAdded
			returnError = tc.returnError
			store := &StateDataStore{emitter: suite.emitter}
			stateData := &StateData{
				store:   store,
				logger:  log.NewNopLogger(),
				metrics: NopMetrics(),
				state: sm.State{
					Validators: suite.valSet,
				},
				RoundState: cstypes.RoundState{
					Round:      0,
					Votes:      hvs,
					ValidRound: -1,
				},
			}
			added, err := fn(ctx, stateData, &tc.vote)
			tmrequire.Error(suite.T(), tc.wantErr, err)
			suite.Equal(tc.wantAdded, added)
			suite.Equal(tc.wantFiredEvent, eventFired)
			suite.Equal(tc.wantStateDataVer, store.version)
		})
	}
}

// TestAddVoteValidatorIndexBounds asserts that a vote carrying a validator
// index outside the active validator set is rejected with a validation error
// before any validator-set lookup, and that a valid index is passed through.
//
// The production middlewares are composed over a recording sentinel in the same
// order as newAddVoteAction, so the bounds guard in addVoteValidateVoteMw runs
// against the real wiring. The assembled chain is preferred over a full
// AddVoteAction here because the latter requires a live blockExec/Controller and
// signed extensions that are irrelevant to the bounds check.
func TestAddVoteValidatorIndexBounds(t *testing.T) {
	ctx := context.Background()
	emitter := eventemitter.New()
	valSet, privVals := factory.MockValidatorSet()
	setSize := int32(valSet.Size())
	const height = int64(100)

	blockID := types.BlockID{
		Hash: tmbytes.MustHexDecode("1D03D1D81E94A099042736D40BD9681B867321443FF58A4568E274DBD83BFFEB"),
	}
	// A non-local validator: the precommit verify-extension middleware only
	// short-circuits for the local validator, so an empty privVal keeps that
	// middleware on the path and exercises guard #2's wiring as well.
	remoteProTxHash := valSet.Validators[0].ProTxHash
	localProTxHash := valSet.Validators[1].ProTxHash

	newState := func() *StateData {
		return &StateData{
			logger:  log.NewNopLogger(),
			metrics: NopMetrics(),
			state:   sm.State{Validators: valSet},
			RoundState: cstypes.RoundState{
				Height:     height,
				Round:      0,
				Validators: valSet,
				Votes:      cstypes.NewHeightVoteSet(factory.DefaultTestChainID, height, valSet),
			},
		}
	}

	// reached records whether the inner AddVoteFunc was invoked, i.e. the vote
	// survived every guard. The sentinel never touches the validator set.
	build := func(voteType tmproto.SignedMsgType, privVal privValidator, reached *bool) AddVoteFunc {
		sentinel := func(_ context.Context, _ *StateData, _ *types.Vote) (bool, error) {
			*reached = true
			return true, nil
		}
		validateMw := addVoteValidateVoteMw()
		if voteType == tmproto.PrecommitType {
			verifyMw := addVoteVerifyVoteExtensionMw(privVal, nil, NopMetrics(), emitter)
			return withVoterMws(sentinel, verifyMw, validateMw)
		}
		return withVoterMws(sentinel, validateMw)
	}

	testCases := []struct {
		name        string
		voteType    tmproto.SignedMsgType
		index       int32
		proTxHash   types.ProTxHash
		localValIdx int // index in privVals used as the local validator (-1 => none)
		wantReached bool
		wantErr     bool
	}{
		{
			name:        "precommit index == setSize",
			voteType:    tmproto.PrecommitType,
			index:       setSize,
			proTxHash:   remoteProTxHash,
			localValIdx: 1,
			wantErr:     true,
		},
		{
			name:        "precommit index == setSize+1",
			voteType:    tmproto.PrecommitType,
			index:       setSize + 1,
			proTxHash:   remoteProTxHash,
			localValIdx: 1,
			wantErr:     true,
		},
		{
			name:        "precommit index == 2_000_000_000",
			voteType:    tmproto.PrecommitType,
			index:       2_000_000_000,
			proTxHash:   remoteProTxHash,
			localValIdx: 1,
			wantErr:     true,
		},
		{
			name:        "precommit negative index",
			voteType:    tmproto.PrecommitType,
			index:       -1,
			proTxHash:   remoteProTxHash,
			localValIdx: 1,
			wantErr:     true,
		},
		{
			name:        "prevote index == setSize",
			voteType:    tmproto.PrevoteType,
			index:       setSize,
			proTxHash:   remoteProTxHash,
			localValIdx: -1,
			wantErr:     true,
		},
		{
			// The vote's ProTxHash equals the local validator, so the verify
			// middleware would normally short-circuit; guard #1 must still
			// reject the out-of-range index before that happens.
			name:        "precommit out-of-range from local validator",
			voteType:    tmproto.PrecommitType,
			index:       setSize,
			proTxHash:   localProTxHash,
			localValIdx: 1,
			wantErr:     true,
		},
		{
			name:        "valid precommit index from local validator is processed",
			voteType:    tmproto.PrecommitType,
			index:       1,
			proTxHash:   localProTxHash,
			localValIdx: 1,
			wantReached: true,
		},
		{
			name:        "valid prevote index is processed",
			voteType:    tmproto.PrevoteType,
			index:       0,
			proTxHash:   remoteProTxHash,
			localValIdx: -1,
			wantReached: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var privVal privValidator
			if tc.localValIdx >= 0 {
				privVal = privValidator{
					PrivValidator: privVals[tc.localValIdx],
					ProTxHash:     valSet.Validators[tc.localValIdx].ProTxHash,
				}
			}
			var reached bool
			fn := build(tc.voteType, privVal, &reached)
			vote := &types.Vote{
				Type:               tc.voteType,
				Height:             height,
				Round:              0,
				BlockID:            blockID,
				ValidatorProTxHash: tc.proTxHash,
				ValidatorIndex:     tc.index,
			}
			var (
				added bool
				err   error
			)
			require.NotPanics(t, func() {
				added, err = fn(ctx, newState(), vote)
			})
			if tc.wantErr {
				require.Error(t, err)
				require.False(t, added)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantReached, reached)
		})
	}
}

// TestAddVoteVerifyExtensionMwIndexNotInStateValidators covers guard #2 in
// isolation: guard #1 bounds against stateData.Validators (RoundState), but the
// verify-extension middleware looks up stateData.state.Validators, which can be
// a different, smaller set across a validator-set rotation. With an index valid
// for RoundState but out of range for state.Validators, the nil-check must
// reject the vote before dereferencing the (nil) validator's public key.
func TestAddVoteVerifyExtensionMwIndexNotInStateValidators(t *testing.T) {
	ctx := context.Background()
	emitter := eventemitter.New()
	roundSet, privVals := factory.MockValidatorSet() // size 2

	// state.Validators holds only the first validator, so index 1 is valid for
	// the RoundState set (guard #1 passes) yet out of range here (guard #2 must
	// catch it). blockExec is nil: guard #2 returns before it is reached.
	smallerSet := roundSet.Copy()
	smallerSet.Validators = smallerSet.Validators[:1]

	stateData := &StateData{
		state: sm.State{
			ChainID:    factory.DefaultTestChainID,
			Validators: smallerSet,
		},
		RoundState: cstypes.RoundState{
			Height:     100,
			Round:      0,
			Validators: roundSet,
			Votes:      cstypes.NewHeightVoteSet(factory.DefaultTestChainID, 100, roundSet),
		},
	}

	// privVal must NOT equal the vote's validator, otherwise the middleware
	// short-circuits before reaching the lookup.
	privVal := privValidator{
		PrivValidator: privVals[0],
		ProTxHash:     roundSet.Validators[0].ProTxHash,
	}
	verifyMw := addVoteVerifyVoteExtensionMw(privVal, nil, NopMetrics(), emitter)

	reached := false
	fn := verifyMw(func(_ context.Context, _ *StateData, _ *types.Vote) (bool, error) {
		reached = true
		return true, nil
	})

	vote := &types.Vote{
		Type:               tmproto.PrecommitType,
		Height:             100,
		Round:              0,
		BlockID:            types.BlockID{Hash: tmbytes.MustHexDecode("1D03D1D81E94A099042736D40BD9681B867321443FF58A4568E274DBD83BFFEB")},
		ValidatorProTxHash: roundSet.Validators[1].ProTxHash,
		ValidatorIndex:     1,
	}

	var (
		added bool
		err   error
	)
	require.NotPanics(t, func() {
		added, err = fn(ctx, stateData, vote)
	})
	require.Error(t, err)
	require.False(t, added)
	require.False(t, reached)
}

// TestPolkaRetargetDropsProposalForAnotherBlock covers the source of the
// dashpay/tenderdash#1414 inconsistency. A +2/3 prevote majority for a block we
// do not hold repoints ProposalBlockParts at it; a Proposal describing the block
// the network dropped must go with them. Kept, it rejects the real block's last
// part on its core chain locked height, and because a part set completes exactly
// once nothing re-enters that path — this variant needs no commit to stall.
func TestPolkaRetargetDropsProposalForAnotherBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configSetup(t)

	n := newCommitFixture(ctx, t, cfg, multiPartBlockPartSize, 0)
	stateData := n.node.GetStateData()

	receiveTime := tmtime.Now()
	stateData.Proposal = types.NewProposal(
		n.block.Height, n.block.CoreChainLockedHeight+1, 0, -1, factory.MakeBlockID(), n.block.Time)
	stateData.ProposalReceiveTime = receiveTime
	stateData.updateRoundStep(0, cstypes.RoundStepPrevote)

	ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
	blockID := n.block.BlockID(n.parts)
	for _, vote := range n.prevote(ctx, t, blockID) {
		voteCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &VoteMessage{vote}, PeerID: n.peerID})
		require.NoError(t, n.node.ctrl.Dispatch(voteCtx, &AddVoteEvent{Vote: vote, PeerID: n.peerID}, &stateData))
	}

	require.True(t, stateData.ProposalBlockParts.HasHeader(blockID.PartSetHeader),
		"the polka must repoint the part set at the block the network chose")
	assert.Nil(t, stateData.Proposal, "a proposal that outlived its own block must not survive the retarget")
	assert.True(t, stateData.ProposalReceiveTime.IsZero(), "the receive time belongs to the dropped proposal")

	for i := 0; i < int(n.parts.Total()); i++ {
		msg := &BlockPartMessage{Height: n.block.Height, Round: 0, Part: n.parts.GetPart(i)}
		partCtx := msgInfoWithCtx(ctx, msgInfo{Msg: msg, PeerID: n.peerID})
		require.NoError(t,
			n.node.ctrl.Dispatch(partCtx, &AddProposalBlockPartEvent{Msg: msg, PeerID: n.peerID}, &stateData),
			"block part %d of %d", i, n.parts.Total())
	}
	assert.NotNil(t, stateData.ProposalBlock,
		"the block the network chose must assemble, with no commit needed to unblock it")
}

// The other half of the same guard: a Proposal that does describe the block the
// network chose survives a part set that has not caught up to it, keeping the
// receive time its timeliness is measured from.
func TestPolkaRetargetKeepsProposalForTheChosenBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configSetup(t)

	n := newCommitFixture(ctx, t, cfg, types.BlockPartSizeBytes, 0)
	stateData := n.node.GetStateData()

	blockID := n.block.BlockID(n.parts)
	receiveTime := tmtime.Now()
	proposal := types.NewProposal(n.block.Height, n.block.CoreChainLockedHeight, 0, -1, blockID, n.block.Time)
	stateData.Proposal = proposal
	stateData.ProposalReceiveTime = receiveTime
	stateData.ProposalBlockParts = types.NewPartSetFromHeader(factory.MakeBlockID().PartSetHeader)
	stateData.updateRoundStep(0, cstypes.RoundStepPrevote)

	ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
	for _, vote := range n.prevote(ctx, t, blockID) {
		voteCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &VoteMessage{vote}, PeerID: n.peerID})
		require.NoError(t, n.node.ctrl.Dispatch(voteCtx, &AddVoteEvent{Vote: vote, PeerID: n.peerID}, &stateData))
	}

	require.True(t, stateData.ProposalBlockParts.HasHeader(blockID.PartSetHeader), "the part set must be retargeted")
	assert.Same(t, proposal, stateData.Proposal, "a proposal for the block the network chose must survive")
	assert.Equal(t, receiveTime, stateData.ProposalReceiveTime,
		"dropping the receive time of a surviving proposal loses its timeliness")
}

// recordingEvidencePool counts the conflicting-vote pairs reported to it.
type recordingEvidencePool struct{ reports int }

func (p *recordingEvidencePool) ReportConflictingVotes(_, _ *types.Vote) { p.reports++ }

// A conflicting vote is never stored, so its sender re-offers it for the rest
// of the round (see PeerState.ReofferUnackedVotes). The first copy is reported
// to the evidence pool and logged at Error; a redelivered copy is neither, as
// the pool holds that equivocation already. Another block from the same
// validator, or the same pair at a later height, is a new report.
func TestAddVoteErrorMwReportsEachConflictOnce(t *testing.T) {
	valSet, privVals := factory.MockValidatorSet()
	privVal := privValidator{PrivValidator: privVals[0], ProTxHash: valSet.Validators[0].ProTxHash}
	pool := &recordingEvidencePool{}
	var buf bytes.Buffer
	logger, err := log.NewLogger("debug", &buf)
	require.NoError(t, err)

	voteFor := func(height int64, block string) *types.Vote {
		return &types.Vote{
			Type: tmproto.PrecommitType, Height: height, Round: 0,
			ValidatorIndex: 1, ValidatorProTxHash: valSet.Validators[1].ProTxHash,
			BlockID: types.BlockID{Hash: []byte(block)},
		}
	}
	existing := voteFor(1, "block A")
	conflicting := func(_ context.Context, _ *StateData, vote *types.Vote) (bool, error) {
		return false, types.NewConflictingVoteError(existing, vote)
	}
	mw := addVoteErrorMw(pool, logger, privVal, eventemitter.New())(conflicting)
	deliver := func(vote *types.Vote) string {
		buf.Reset()
		_, err := mw(context.Background(), &StateData{}, vote)
		require.ErrorAs(t, err, new(*types.ErrVoteConflictingVotes), "the conflict is still reported to the caller")
		return buf.String()
	}

	out := deliver(voteFor(1, "block B"))
	assert.Equal(t, 1, pool.reports)
	assert.Contains(t, out, `"level":"error"`, "the first copy of an equivocation is news")

	out = deliver(voteFor(1, "block B"))
	assert.Equal(t, 1, pool.reports, "a redelivered conflicting vote is in the pool already")
	assert.NotContains(t, out, `"level":"error"`)
	assert.Contains(t, out, `"level":"debug"`)

	deliver(voteFor(1, "block C"))
	assert.Equal(t, 2, pool.reports, "a third block from the same validator is a new equivocation")

	deliver(voteFor(2, "block B"))
	assert.Equal(t, 3, pool.reports, "a new height starts afresh")
}

// rejectedVotes is fed by precommits a validator key holder can mint at will
// for a stalled height, so it is bounded. Past the bound a new vote is not
// remembered and every copy of it is reported, as before the memory existed,
// rather than any report being dropped; votes remembered before stay
// remembered, and a new height starts afresh.
func TestRejectedVotesBounded(t *testing.T) {
	var r rejectedVotes
	voteFor := func(height int64, round int32) *types.Vote {
		return &types.Vote{Type: tmproto.PrecommitType, Height: height, Round: round, ValidatorIndex: 0}
	}
	for round := range int32(rejectedVotesCap) {
		require.True(t, r.remember(voteFor(1, round)))
	}
	require.False(t, r.remember(voteFor(1, 0)), "a remembered vote stays remembered")

	overflow := voteFor(1, int32(rejectedVotesCap))
	require.True(t, r.remember(overflow))
	require.True(t, r.remember(overflow), "past the bound every copy is reported")
	require.Len(t, r.seen, rejectedVotesCap)

	require.True(t, r.remember(voteFor(2, 0)))
	require.False(t, r.remember(voteFor(2, 0)))
	require.Len(t, r.seen, 1, "a new height starts afresh")
}
