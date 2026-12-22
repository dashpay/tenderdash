package consensus

import (
	"bytes"
	"context"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	abcimocks "github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/mempool"
	tmpubsub "github.com/dashpay/tenderdash/internal/pubsub"
	tmquery "github.com/dashpay/tenderdash/internal/pubsub/query"
	sm "github.com/dashpay/tenderdash/internal/state"
	sf "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmevents "github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

/*

ProposeSuite
x * TestProposerSelection0 - round robin ordering, round 0
x * TestProposerSelection2 - round robin ordering, round 2++
x * TestEnterProposeNoValidator - timeout into prevote round
x * TestEnterPropose - finish propose without timing out (we have the proposal)
x * TestBadProposal - 2 vals, bad proposal (bad block state hash), should prevote and precommit nil
x * TestOversizedBlock - block with too many txs should be rejected
FullRoundSuite
x * TestFullRound1 - 1 val, full successful round
x * TestFullRoundNil - 1 val, full round of nil
x * TestFullRound2 - 2 vals, both required for full round
LockSuite
x * TestStateLock_NoPOL - 2 vals, 4 rounds. one val locked, precommits nil every round except first.
x * TestStateLock_POLUpdateLock - 4 vals, one precommits,
other 3 polka at next round, so we unlock and precomit the polka
x * TestStateLock_POLRelock - 4 vals, polka in round 1 and polka in round 2.
Ensure validator updates locked round.
x_*_TestStateLock_POLDoesNotUnlock 4 vals, one precommits, other 3 polka nil at
next round, so we precommit nil but maintain lock
x * TestStateLock_MissingProposalWhenPOLSeenDoesNotUpdateLock - 4 vals, 1 misses proposal but sees POL.
x * TestStateLock_MissingProposalWhenPOLSeenDoesNotUnlock - 4 vals, 1 misses proposal but sees POL.
x * TestStateLock_POLSafety1 - 4 vals. We shouldn't change lock based on polka at earlier round
x * TestStateLock_POLSafety2 - 4 vals. After unlocking, we shouldn't relock based on polka at earlier round
x_*_TestState_PrevotePOLFromPreviousRound 4 vals, prevote a proposal if a POL was seen for it in a previous round.
  * TestNetworkLock - once +1/3 precommits, network should be locked
  * TestNetworkLockPOL - once +1/3 precommits, the block with more recent polka is committed
SlashingSuite
x * TestStateSlashing_Prevotes - a validator prevoting twice in a round gets slashed
x * TestStateSlashing_Precommits - a validator precomitting twice in a round gets slashed
CatchupSuite
  * TestCatchup - if we might be behind and we've seen any 2/3 prevotes, round skip to new round, precommit, or prevote
HaltSuite
x * TestHalt1 - if we see +2/3 precommits after timing out into new round, we should still commit

*/

//----------------------------------------------------------------------------------------------------
// ProposeSuite

func TestStateProposerSelection0(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	startTestRound(ctx, cs1, height, round)

	// Wait for new round so proposer is set.
	ensureNewRound(t, newRoundCh, height, round)

	// Commit a block and ensure proposer for the next height is correct.
	prop := stateData.ProposerSelector.MustGetProposer(height, round)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	require.Truef(t, bytes.Equal(prop.ProTxHash, proTxHash), "expected proposer to be validator %d. Got %X", 0, prop.ProTxHash.ShortString())

	// Wait for complete proposal.
	ensureNewProposal(t, proposalCh, height, round)

	rs := cs1.GetRoundState()
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), rs.BlockID(), vss[1:]...)

	// Wait for new round so next validator is set.
	ensureNewRound(t, newRoundCh, height+1, 0)

	prop = stateData.ProposerSelector.MustGetProposer(height+1, 0)
	proTxHash, err = vss[1].GetProTxHash(ctx)
	require.NoError(t, err)
	require.True(t, bytes.Equal(prop.ProTxHash, proTxHash), "expected proposer to be validator %d. Got %X", 1, prop.ProTxHash.ShortString())
}

// Now let's do it all again, but starting from round 2 instead of 0
func TestStateProposerSelection2(t *testing.T) {
	config := configSetup(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs1, vss := makeState(ctx, t, makeStateArgs{config: config}) // test needs more work for more than 3 validators
	stateData := cs1.GetStateData()
	height := stateData.Height
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	// this time we jump in at round 2
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)

	var round int32 = 2
	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round) // wait for the new round

	// everyone just votes nil. we get a new proposer each round
	for i := int32(0); int(i) < len(vss); i++ {
		prop := stateData.ProposerSelector.MustGetProposer(height, round)
		proTxHash, err := vss[int(int32(height-1)+round)%len(vss)].GetProTxHash(ctx)
		require.NoError(t, err)
		correctProposer := proTxHash
		require.True(t, bytes.Equal(prop.ProTxHash, correctProposer),
			"expected RoundState.Validators.GetProposer() to be validator %d. Got %X",
			int(i+2)%len(vss),
			prop.ProTxHash)

		signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vss[1:]...)
		ensureNewRound(t, newRoundCh, height, i+round+1) // wait for the new round event each round
		incrementRound(vss[1:]...)
	}

}

// a non-validator should timeout into the prevote round
func TestStateEnterProposeNoPrivValidator(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	cs.SetPrivValidator(ctx, nil)
	stateData := cs.GetStateData()
	height, round := stateData.Height, stateData.Round

	// Listen for propose timeout event
	timeoutCh := subscribe(ctx, t, cs.eventBus, types.EventQueryTimeoutPropose)

	startTestRound(ctx, cs, height, round)

	// if we're not a validator, EnterPropose should timeout
	ensureNewTimeout(t, timeoutCh, height, round, stateData.state.ConsensusParams.Timeout.ProposeTimeout(round).Nanoseconds())

	if cs.GetRoundState().Proposal != nil {
		t.Error("Expected to make no proposal, since no privValidator")
	}
}

// a validator should not timeout of the prevote round (TODO: unless the block is really big!)
func TestStateEnterProposeYesPrivValidator(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	ctx = dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash)
	stateData := cs.GetStateData()
	height, round := stateData.Height, stateData.Round

	// Listen for propose timeout event

	timeoutCh := subscribe(ctx, t, cs.eventBus, types.EventQueryTimeoutPropose)
	proposalCh := subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal)

	err := cs.ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: height, Round: round}, &stateData)
	require.NoError(t, err)
	err = stateData.Save()
	require.NoError(t, err)
	startConsensusState(ctx, cs, 3)

	ensureNewProposal(t, proposalCh, height, round)

	// Check that Proposal, ProposalBlock, ProposalBlockParts are set.
	rs := cs.GetRoundState()
	require.NotNil(t, rs.Proposal, "rs.Proposal should be set")
	require.NotZero(t, rs.ProposalBlockParts.Total(), "rs.ProposalBlockParts should be set")

	// if we're a validator, enterPropose should not timeout
	ensureNoNewTimeout(t, timeoutCh, stateData.state.ConsensusParams.Timeout.ProposeTimeout(round).Nanoseconds())
}

func TestStateBadProposal(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	vs2 := vss[1]

	partSize := types.BlockPartSizeBytes

	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)

	propBlock, _, err := cs1.blockExecutor.create(ctx, &stateData.RoundState, round) // changeProposer(t, cs1, vs2)
	require.NoError(t, err)

	// make the second validator the proposer by incrementing round
	round++
	incrementRound(vss[1:]...)

	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(propBlockParts)
	proposal := types.NewProposal(vs2.Height, 1, round, -1, blockID, propBlock.Header.Time)
	p := proposal.ToProto()

	stateData = cs1.GetStateData()

	// Break the proposal
	p.BlockID.Hash[0] = ^p.BlockID.Hash[0]
	_, err = vs2.SignProposal(ctx, config.ChainID(), stateData.Validators.QuorumType, stateData.Validators.QuorumHash, p)
	require.NoError(t, err)

	proposal.Signature = p.Signature

	// set the proposal block
	err = cs1.SetProposalAndBlock(ctx, proposal, propBlockParts, "some peer")
	require.NoError(t, err)

	// start the machine
	startTestRound(ctx, cs1, height, round)

	// proposal will not make it through validation, so we don't ensureProposal() here
	// wait for prevote
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// add bad prevote from vs2 and wait for it
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	// wait for precommit
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2)
}

// TestStateProposalTime tries to sign and vote on proposal with invalid time.
// The block is set as the valid block of the proposer only, with no polka behind
// it: the proposal has no POL round, so an invalid time is refused at prevote and
// the next round commits a new block.
func TestStateProposalTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := configSetup(t)

	app, err := kvstore.NewMemoryApp(kvstore.WithDuplicateRequestDetection(false))
	require.NoError(t, err)
	cs1, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1, application: app})
	ctx = dash.ContextWithProTxHash(ctx, cs1.privValidator.ProTxHash)
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	cs1.config.DontAutoPropose = true
	cs1.config.CreateEmptyBlocksInterval = 0
	stateData.state.ConsensusParams.Synchrony.MessageDelay = 5 * time.Millisecond
	stateData.state.ConsensusParams.Synchrony.Precision = 10 * time.Millisecond
	delay := stateData.state.ConsensusParams.Synchrony.MessageDelay
	precision := stateData.state.ConsensusParams.Synchrony.Precision

	err = stateData.Save()
	require.NoError(t, err)

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	voteCh := subscribeToVoter(ctx, t, cs1, cs1.privValidator.ProTxHash)

	startTestRound(ctx, cs1, height, round)

	// Wait for new round so proposer is set.
	ensureNewRound(t, newRoundCh, height, round)

	testCases := []struct {
		blockTimeFunc  func(*State) time.Time
		sleep          time.Duration
		expectNewBlock bool
	}{
		{ // TEST 0: EVERYTHING GOES FINE
			expectNewBlock: false,
		},
		{ // TEST 1: BLOCK TIME IS IN FUTURE
			blockTimeFunc:  func(_s *State) time.Time { return tmtime.Now().Add(delay + precision + 24*time.Hour) },
			expectNewBlock: true,
		},
		{ // TEST 2: BLOCK TIME IS OLDER THAN PREVIOUS BLOCK TIME
			blockTimeFunc: func(s *State) time.Time {
				stateData = s.GetStateData()
				state := stateData.state
				return state.LastBlockTime.Add(-1 * time.Second)
			},
			expectNewBlock: true,
		},
		{ // TEST 3: BLOCK TIME IS IN THE PAST, PROPOSAL IS NEW
			blockTimeFunc:  nil,
			sleep:          delay + precision + 1*time.Millisecond,
			expectNewBlock: true,
		},
	}

	for id, tc := range testCases {
		t.Run(strconv.Itoa(id), func(t *testing.T) {
			stateData = cs1.GetStateData()
			height, round = stateData.Height, stateData.Round
			cs := cs1
			// Generate proposal block
			propBlock, err := cs.CreateProposalBlock(ctx)
			require.NoError(t, err)
			if tc.blockTimeFunc != nil {
				propBlock.Time = tc.blockTimeFunc(cs)
			}
			parSet, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
			require.NoError(t, err)
			blockID := propBlock.BlockID(parSet)
			stateData.ValidBlock = propBlock
			stateData.ValidBlockParts = parSet

			// sleep if needed
			time.Sleep(tc.sleep)

			err = cs.ctrl.Dispatch(ctx, &EnterProposeEvent{
				Height: height,
				Round:  round,
			}, &stateData)
			require.NoError(t, err)

			ensureProposal(t, proposalCh, height, round, blockID)

			committedID := blockID
			if tc.expectNewBlock {
				ensurePrevoteMatch(t, voteCh, height, round, nil)
				ensurePrecommitMatch(t, voteCh, height, round, nil)
				round++
				ensureNewRound(t, newRoundCh, height, round)
				stateData = cs.GetStateData()
				err = cs.ctrl.Dispatch(ctx, &EnterProposeEvent{Height: height, Round: round}, &stateData)
				require.NoError(t, err)
				committedID = ensureProposal(t, proposalCh, height, round, types.BlockID{})
				require.NotEqual(t, blockID, committedID, "expected that block will be regenerated")
			}
			ensurePrevoteMatch(t, voteCh, height, round, committedID.Hash)
			ensurePrecommitMatch(t, voteCh, height, round, committedID.Hash)
			ensureNewRound(t, newRoundCh, height+1, 0)

			stateData = cs.GetStateData()

			assert.Equal(t, committedID, stateData.LastCommit.BlockID)
		})
	}
}

// TestStateLastBlockTimeInFuture ensures that whenever the last block time is in the future at genesis,
// the node waits before generating proposal.
func TestStateLastBlockTimeInFuture(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewTestingLoggerWithLevel(t, log.LogLevelTrace)

	config := configSetup(t)

	app, err := kvstore.NewMemoryApp(kvstore.WithDuplicateRequestDetection(false))
	require.NoError(t, err)
	cs1, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1, application: app, logger: logger})
	ctx = dash.ContextWithProTxHash(ctx, cs1.privValidator.ProTxHash)
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	cs1.config.DontAutoPropose = true
	cs1.config.CreateEmptyBlocksInterval = 0
	stateData.state.ConsensusParams.Synchrony.MessageDelay = 5 * time.Millisecond
	stateData.state.ConsensusParams.Synchrony.Precision = 10 * time.Millisecond
	delay := stateData.state.ConsensusParams.Synchrony.MessageDelay
	precision := stateData.state.ConsensusParams.Synchrony.Precision

	// set genesis time (==last block time at height 0) in the future
	assert.Equal(t, int64(1), height, "we should be on genesis")
	genesisTime := tmtime.Now().Add(delay + precision + 10*time.Millisecond)
	stateData.state.LastBlockTime = genesisTime
	err = stateData.Save()
	require.NoError(t, err)

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	startTestRound(ctx, cs1, height, round)

	// Wait for new round so proposer is set.
	ensureNewRound(t, newRoundCh, height, round)

	stateData = cs1.GetStateData()
	height, round = stateData.Height, stateData.Round
	cs := cs1
	// Generate proposal block
	propBlock, err := cs.CreateProposalBlock(ctx)
	require.NoError(t, err)

	parSet, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	stateData.ValidBlock = propBlock
	stateData.ValidBlockParts = parSet

	// Wait for complete proposal.
	err = cs.ctrl.Dispatch(ctx, &EnterProposeEvent{
		Height: height,
		Round:  round,
	}, &stateData)
	require.NoError(t, err)

	time.Sleep(delay + precision + 100*time.Millisecond)
	ensureNewRound(t, newRoundCh, height+1, 0)

	stateData = cs.GetStateData()

	assert.Greater(t, stateData.Height, int64(1), "we should have at least one block")
	block1 := cs.blockStore.LoadBlock(1)
	require.NotNil(t, block1)

	assert.Equal(t, genesisTime, block1.Time, "expected that last block time is in the past")
}

func TestStateOversizedBlock(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	stateData := cs1.GetStateData()
	stateData.state.ConsensusParams.Block.MaxBytes = 2000
	height, round := stateData.Height, stateData.Round
	vs2 := vss[1]

	partSize := types.BlockPartSizeBytes

	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)

	propBlock, err := cs1.CreateProposalBlock(ctx)
	require.NoError(t, err)
	propBlock.Data.Txs = []types.Tx{tmrand.Bytes(2001)}
	propBlock.Header.DataHash = propBlock.Data.Hash()

	// make the second validator the proposer by incrementing round
	round++
	incrementRound(vss[1:]...)

	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(propBlockParts)
	proposal := types.NewProposal(height, 1, round, -1, blockID, propBlock.Header.Time)
	p := proposal.ToProto()

	_, err = vs2.SignProposal(ctx, config.ChainID(), stateData.Validators.QuorumType,
		stateData.Validators.QuorumHash, p)
	require.NoError(t, err)
	proposal.Signature = p.Signature

	totalBytes := 0
	for i := 0; i < int(propBlockParts.Total()); i++ {
		part := propBlockParts.GetPart(i)
		totalBytes += len(part.Bytes)
	}

	err = cs1.SetProposalAndBlock(ctx, proposal, propBlockParts, "some peer")
	require.NoError(t, err)

	// start the machine
	startTestRound(ctx, cs1, height, round)

	// c1 should log an error with the block part message as it exceeds the consensus params. The
	// block is not added to cs.ProposalBlock so the node timeouts.
	ensureNewTimeout(t, timeoutProposeCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	// and then should send nil prevote and precommit regardless of whether other validators prevote and
	// precommit on it
	ensurePrevoteMatch(t, voteCh, height, round, nil)
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2)
	ensurePrevote(t, voteCh, height, round)
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2)
}

//----------------------------------------------------------------------------------------------------
// FullRoundSuite

// propose, prevote, and precommit a block
func TestStateFullRound1(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	stateData := cs.GetStateData()
	height, round := stateData.Height, stateData.Round

	voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)
	propCh := subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs.eventBus, types.EventQueryNewRound)

	// Maybe it would be better to call explicitly startRoutines(4)
	startTestRound(ctx, cs, height, round)

	ensureNewRound(t, newRoundCh, height, round)

	propBlock := ensureNewProposal(t, propCh, height, round)

	ensurePrevoteMatch(t, voteCh, height, round, propBlock.Hash) // wait for prevote

	ensurePrecommit(t, voteCh, height, round) // wait for precommit

	// we're going to roll right into new height
	ensureNewRound(t, newRoundCh, height+1, 0)

	validateLastCommit(ctx, t, cs, vss[0], propBlock.Hash)
}

// nil is proposed, so prevote and precommit nil
func TestStateFullRoundNil(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	stateData := cs.GetStateData()
	height, round := stateData.Height, stateData.Round

	voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)

	err := cs.ctrl.Dispatch(ctx, &EnterPrevoteEvent{Height: height, Round: round}, &stateData)
	require.NoError(t, err)
	err = stateData.Save()
	require.NoError(t, err)

	startConsensusState(ctx, cs, 4)

	ensurePrevoteMatch(t, voteCh, height, round, nil)   // prevote
	ensurePrecommitMatch(t, voteCh, height, round, nil) // precommit
}

// run through propose, prevote, precommit commit with two validators
// where the first validator has to wait for votes from the second
func TestStateFullRound2(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	vs2 := vss[1]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)
	newBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlock)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)

	ensurePrevote(t, voteCh, height, round) // prevote

	// we should be stuck in limbo waiting for more prevotes
	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	// prevote arrives from vs2:
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2)
	ensurePrevote(t, voteCh, height, round) // prevote

	ensurePrecommit(t, voteCh, height, round) // precommit
	// the proposed block should now be locked and our precommit added
	validatePrecommit(ctx, t, cs1, 0, 0, vss[0], blockID.Hash, blockID.Hash)

	// we should be stuck in limbo waiting for more precommits

	// precommit arrives from vs2:
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2)
	ensurePrecommit(t, voteCh, height, round)

	// wait to finish commit, propose in next height
	ensureNewBlock(t, newBlockCh, height)
}

//------------------------------------------------------------------------------------------
// LockSuite

// two validators, 4 rounds.
// two vals take turns proposing. val1 locks on first one, precommits nil on everything else
func TestStateLock_NoPOL(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	ctx = dash.ContextWithProTxHash(ctx, cs1.privValidator.ProTxHash)
	vs2 := vss[1]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round1 (cs1, B) // B B // B B2
	*/

	// start round and wait for prevote
	err := cs1.ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: height, Round: round}, &stateData)
	require.NoError(t, err)

	err = stateData.Save()
	require.NoError(t, err)

	startConsensusState(ctx, cs1, 0)

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	roundState := cs1.GetRoundState()
	initialBlockID := roundState.BlockID()

	ensurePrevote(t, voteCh, height, round) // prevote

	// we should now be stuck in limbo forever, waiting for more prevotes
	// prevote arrives from vs2:
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), initialBlockID, vs2)
	ensurePrevote(t, voteCh, height, round) // prevote
	validatePrevote(ctx, t, cs1, round, vss[0], initialBlockID.Hash)

	// the proposed block should now be locked and our precommit added
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], initialBlockID.Hash, initialBlockID.Hash)

	// we should now be stuck in limbo forever, waiting for more precommits
	// lets add one for a different block
	hash := make([]byte, len(initialBlockID.Hash))
	copy(hash, initialBlockID.Hash)
	hash[0] = (hash[0] + 1) % 255
	blockID := types.BlockID{
		Hash:          hash,
		PartSetHeader: initialBlockID.PartSetHeader,
		StateID:       initialBlockID.StateID,
	}
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2)
	ensurePrecommit(t, voteCh, height, round) // precommit

	// (note we're entering precommit for a second time this round)
	// but with invalid args. then we enterPrecommitWait, and the timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	///

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)
	/*
		Round2 (cs1, B) // B B2
	*/

	incrementRound(vs2)

	// now we're on a new round and not the proposer, so wait for timeout
	ensureNewTimeout(t, timeoutProposeCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	rs := cs1.GetRoundState()

	require.Nil(t, rs.ProposalBlock, "Expected proposal block to be nil")

	// we should have prevoted nil since we did not see a proposal in the round.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

	// add a conflicting prevote from the other validator
	partSet, err := rs.LockedBlock.MakePartSet(partSize)
	require.NoError(t, err)
	conflictingBlockID := types.BlockID{
		Hash:          hash,
		PartSetHeader: partSet.Header(),
		StateID:       rs.LockedBlock.StateID().Hash(),
	}
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), conflictingBlockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	// now we're going to enter prevote again, but with invalid args
	// and then prevote wait, which should timeout. then wait for precommit
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())
	// the proposed block should still be locked block.
	// we should precommit nil and be locked on the proposal.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, initialBlockID.Hash)

	// add conflicting precommit from vs2
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), conflictingBlockID, vs2)
	ensurePrecommit(t, voteCh, height, round)

	// (note we're entering precommit for a second time this round, but with invalid args
	// then we enterPrecommitWait and timeout into NewRound
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	round++ // entering new round
	ensureNewRound(t, newRoundCh, height, round)
	/*
		Round3 (vs2, _) // B, B2
	*/

	incrementRound(vs2)

	ensureNewProposal(t, proposalCh, height, round)
	rs = cs1.GetRoundState()

	// now we're on a new round and are the proposer
	require.True(t, bytes.Equal(rs.ProposalBlock.Hash(), rs.LockedBlock.Hash()),
		"Expected proposal block to be locked block. Got %v, Expected %v",
		rs.ProposalBlock,
		rs.LockedBlock)

	ensurePrevote(t, voteCh, height, round) // prevote
	validatePrevote(ctx, t, cs1, round, vss[0], rs.LockedBlock.Hash())
	partSet, err = rs.ProposalBlock.MakePartSet(partSize)
	require.NoError(t, err)
	newBlockID := types.BlockID{
		Hash:          hash,
		PartSetHeader: partSet.Header(),
		StateID:       rs.ProposalBlock.StateID().Hash(),
	}
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), newBlockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())
	ensurePrecommit(t, voteCh, height, round) // precommit

	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, initialBlockID.Hash) // precommit nil but be locked on proposal

	signAddVotes(
		ctx,
		t,
		cs1,
		tmproto.PrecommitType,
		config.ChainID(),
		newBlockID,
		vs2) // NOTE: conflicting precommits at same height
	ensurePrecommit(t, voteCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	cs1StateData := cs1.GetStateData()

	// cs1 is locked on a block at this point, so we must generate a new consensus
	// state to force a new proposal block to be generated.
	assert.NotNil(t, cs1StateData.LockedBlock)

	cs2, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	cs2StateData := cs2.GetStateData()

	// Since the quorum hash is also part of the sign ID we must make sure it's the same
	cs2StateData.state.Validators = cs1StateData.state.Validators.Copy()
	err = cs2StateData.Save()
	require.NoError(t, err)
	cs2.SetPrivValidator(ctx, vs2)

	// before we time out into new round, set next proposal block
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round+1)
	require.NotNil(t, propBlock, "Failed to create proposal block with vs2")
	require.NotNil(t, prop, "Failed to create proposal block with vs2")
	propBlockID := propBlock.BlockID(partSet)

	incrementRound(vs2)

	round++ // entering new round
	ensureNewRound(t, newRoundCh, height, round)
	/*
		Round4 (vs2, C) // B C // B C
	*/
	t.Logf("starting round %d/%d\n", height, round)
	// now we're on a new round and not the proposer
	// so set the proposal block
	bps3, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	err = cs1.SetProposalAndBlock(ctx, prop, bps3, "")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)

	// prevote for nil since we did not see a proposal for our locked block in the round.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, 3, vss[0], nil)

	// prevote for proposed block
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), propBlockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round, cs1StateData.voteTimeout(round).Nanoseconds())
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, initialBlockID.Hash) // precommit nil but locked on proposal

	signAddVotes(
		ctx,
		t,
		cs1,
		tmproto.PrecommitType,
		config.ChainID(),
		propBlockID,
		vs2) // NOTE: conflicting precommits at same height
	ensurePrecommit(t, voteCh, height, round)
}

// TestStateLock_POLUpdateLock tests that a validator updates its locked
// block if the following conditions are met within a round:
// 1. The validator received a valid proposal for the block
// 2. The validator received prevotes representing greater than 2/3 of the voting
// power on the network for the block.
func TestStateLock_POLUpdateLock(t *testing.T) {
	config := configSetup(t)
	logger := log.NewNopLogger()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: logger})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	initialBlockID := rs.BlockID()
	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), initialBlockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], initialBlockID.Hash, initialBlockID.Hash)

	// add precommits from the rest of the validators.
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Create a block, D and send a proposal for it to cs1
		Send a prevote for D from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 is now locked on the new block, D and no longer on the old block.
	*/
	incrementRound(vs2, vs3, vs4)
	round++

	// Generate a new proposal block.
	cs2 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	require.NoError(t, err)
	propR1, propBlockR1 := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round)
	propBlockR1Parts, err := propBlockR1.MakePartSet(partSize)
	require.NoError(t, err)
	r1BlockID := propBlockR1.BlockID(propBlockR1Parts)
	require.NotEqual(t, r1BlockID.Hash, initialBlockID.Hash)
	err = cs1.SetProposalAndBlock(ctx, propR1, propBlockR1Parts, "some peer")
	require.NoError(t, err)

	ensureNewRound(t, newRoundCh, height, round)

	// ensure that the validator receives the proposal.
	ensureNewProposal(t, proposalCh, height, round)

	// Prevote our nil since the proposal does not match our locked block.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// Add prevotes from the remainder of the validators for the new locked block.
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), r1BlockID, vs2, vs3, vs4)

	// Check that we lock on a new block.
	ensureLock(t, lockCh, height, round)

	ensurePrecommit(t, voteCh, height, round)

	// We should now be locked on the new block and prevote it since we saw a sufficient amount
	// prevote for the block.
	validatePrecommit(ctx, t, cs1, round, round, vss[0], r1BlockID.Hash, r1BlockID.Hash)
}

// TestStateLock_POLRelock tests that a validator updates its locked round if
// it receives votes representing over 2/3 of the voting power on the network
// for a block that it is already locked in.
func TestStateLock_POLRelock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	relockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryRelock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.
		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	stateData = cs1.GetStateData()
	blockID := stateData.BlockID()

	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits from the rest of the validators.
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	stateData = cs1.GetStateData()
	theBlock := stateData.ProposalBlock
	theBlockParts := stateData.ProposalBlockParts

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Create a proposal for block B, the same block from round 1.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 updates its 'locked round' value to the current round.
	*/
	incrementRound(vs2, vs3, vs4)
	round++
	propR1 := types.NewProposal(height, 1, round, stateData.ValidRound, blockID, theBlock.Header.Time)
	p := propR1.ToProto()
	_, valSet := cs1.GetValidatorSet()
	_, err = vs2.SignProposal(ctx, stateData.state.ChainID, valSet.QuorumType, valSet.QuorumHash, p)
	require.NoError(t, err)
	propR1.Signature = p.Signature
	err = cs1.SetProposalAndBlock(ctx, propR1, theBlockParts, "")
	require.NoError(t, err)

	ensureNewRound(t, newRoundCh, height, round)

	// ensure that the validator receives the proposal.
	ensureNewProposal(t, proposalCh, height, round)

	// Prevote our locked block since it matches the propsal seen in this round.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], blockID.Hash)

	// Add prevotes from the remainder of the validators for the locked block.
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// Check that we relock.
	ensureRelock(t, relockCh, height, round)

	ensurePrecommit(t, voteCh, height, round)

	// We should now be locked on the same block but with an updated locked round.
	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)
}

// TestStateLock_PrevoteNilWhenLockedAndMissProposal tests that a validator prevotes nil
// if it is locked on a block and misses the proposal in a round.
func TestStateLock_PrevoteNilWhenLockedAndMissProposal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	ptoTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, ptoTxHash)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits from the rest of the validators.
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Send a prevote for nil from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 prevotes nil instead of its locked block, but ensure
		that it maintains its locked block.
	*/
	incrementRound(vs2, vs3, vs4)
	round++

	ensureNewRound(t, newRoundCh, height, round)

	// Prevote our nil.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

	// Add prevotes from the remainder of the validators nil.
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)
	ensurePrecommit(t, voteCh, height, round)
	// We should now be locked on the same block but with an updated locked round.
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, blockID.Hash)
}

// TestStateLock_PrevoteNilWhenLockedAndMissProposal tests that a validator prevotes nil
// if it is locked on a block and misses the proposal in a round.
func TestStateLock_PrevoteNilWhenLockedAndDifferentProposal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := log.NewNopLogger()
	config := configSetup(t)
	/*
		All of the assertions in this test occur on the `cs1` validator.
		The test sends signed votes from the other validators to cs1 and
		cs1's state is then examined to verify that it now matches the expected
		state.
	*/

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: logger})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/
	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits from the rest of the validators.
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Create a proposal for a new block.
		Send a prevote for nil from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 prevotes nil instead of its locked block, but ensure
		that it maintains its locked block.
	*/
	incrementRound(vs2, vs3, vs4)
	round++
	cs2 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	propR1, propBlockR1 := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round)
	propBlockR1Parts, err := propBlockR1.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	propBlockR1Hash := propBlockR1.Hash()
	require.NotEqual(t, propBlockR1Hash, blockID.Hash)
	err = cs1.SetProposalAndBlock(ctx, propR1, propBlockR1Parts, "some peer")
	require.NoError(t, err)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)

	// Prevote our nil.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

	// Add prevotes from the remainder of the validators for nil.
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// We should now be locked on the same block but prevote nil.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, blockID.Hash)
}

// TestStateLock_POLDoesNotUnlock tests that a validator maintains its locked block
// despite receiving +2/3 nil prevotes and nil precommits from other validators.
// Tendermint used to 'unlock' its locked block when greater than 2/3 prevotes
// for a nil block were seen. This behavior has been removed and this test ensures
// that it has been completely removed.
func TestStateLock_POLDoesNotUnlock(t *testing.T) {
	config := configSetup(t)
	logger := log.NewNopLogger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	/*
		All of the assertions in this test occur on the `cs1` validator.
		The test sends signed votes from the other validators to cs1 and
		cs1's state is then examined to verify that it now matches the expected
		state.
	*/

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: logger})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	/*
		Round 0:
		Create a block, B
		Send a prevote for B from each of the validators to `cs1`.
		Send a precommit for B from one of the validtors to `cs1`.

		This ensures that cs1 will lock on B in this round.
	*/

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// the validator should have locked a block in this round.
	ensureLock(t, lockCh, height, round)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our should be for this locked block.

	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	// Add precommits from the other validators.
	// We only issue 1/2 Precommits for the block in this round.
	// This ensures that the validator being tested does not commit the block.
	// We do not want the validator to commit the block because we want the test
	// test to proceeds to the next consensus round.
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs4)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs3)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Send a prevote for nil from >2/3 of the validators to `cs1`.
		Check that cs1 maintains its lock on B but precommits nil.
		Send a precommit for nil from >2/3 of the validators to `cs1`.
	*/
	round++
	incrementRound(vs2, vs3, vs4)
	cs2 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.NotEqual(t, propBlock.Hash(), blockID.Hash)
	err = cs1.SetProposalAndBlock(ctx, prop, propBlockParts, "")
	require.NoError(t, err)

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)

	// Prevote for nil since the proposed block does not match our locked block.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// add >2/3 prevotes for nil from all other validators
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)

	// verify that we haven't update our locked block since the first round
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, blockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 2:
		The validator cs1 saw >2/3 precommits for nil in the previous round.
		Send the validator >2/3 prevotes for nil and ensure that it did not
		unlock its block at the end of the previous round.
	*/
	round++
	incrementRound(vs2, vs3, vs4)
	cs3 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	prop, propBlock = decideProposal(ctx, t, cs3, vs3, vs3.Height, vs3.Round)
	propBlockParts, err = propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	err = cs1.SetProposalAndBlock(ctx, prop, propBlockParts, "")
	require.NoError(t, err)

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)

	// Prevote for nil since the proposal does not match our locked block.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)

	// verify that we haven't update our locked block since the first round
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, blockID.Hash)

}

// TestStateLock_MissingProposalWhenPOLSeenDoesNotUnlock tests that observing
// a two thirds majority for a block does not cause a validator to upate its lock on the
// new block if a proposal was not seen for that block.
func TestStateLock_MissingProposalWhenPOLSeenDoesNotUpdateLock(t *testing.T) {
	config := configSetup(t)
	logger := log.NewNopLogger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: logger})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/
	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	firstBlockID := rs.BlockID()

	ensurePrevote(t, voteCh, height, round) // prevote

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), firstBlockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round) // our precommit
	// the proposed block should now be locked and our precommit added
	validatePrecommit(ctx, t, cs1, round, round, vss[0], firstBlockID.Hash, firstBlockID.Hash)

	// add precommits from the rest
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Create a new block, D but do not send it to cs1.
		Send a prevote for D from each of the validators to cs1.

		Check that cs1 does not update its locked block to this missed block D.
	*/
	incrementRound(vs2, vs3, vs4)
	round++
	cs2 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	require.NoError(t, err)
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round)
	require.NotNil(t, propBlock, "Failed to create proposal block with vs2")
	require.NotNil(t, prop, "Failed to create proposal block with vs2")
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	secondBlockID := propBlock.BlockID(partSet)

	require.NotEqual(t, secondBlockID.Hash, firstBlockID.Hash)

	ensureNewRound(t, newRoundCh, height, round)

	// prevote for nil since the proposal was not seen.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// now lets add prevotes from everyone else for the new block
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), secondBlockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, firstBlockID.Hash)
}

// TestStateLock_DoesNotLockOnOldProposal tests that observing
// a two thirds majority for a block does not cause a validator to lock on the
// block if a proposal was not seen for that block in the current round, but
// was seen in a previous round.
func TestStateLock_DoesNotLockOnOldProposal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(context.Background())
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for nil from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will not lock on B.
	*/
	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	firstBlockID := rs.BlockID()

	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// The proposed block should not have been locked.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		No proposal new proposal is created.
		Send a prevote for B, the block from round 0, from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.
		cs1 saw a POL for the block it saw in round 0. We ensure that it does not
		lock on this block, since it did not see a proposal for it in this round.
	*/
	round++
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil) // All validators prevote for the old block.

	// All validators prevote for the old block.
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), firstBlockID, vs2, vs3, vs4)

	// Make sure that cs1 did not lock on the block since it did not receive a proposal for it.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)
}

// 4 vals
// a polka at round 1 but we miss it
// then a polka at round 2 that we lock on
// then we see the polka from round 1 but shouldn't unlock
func TestStateLock_POLSafety1(t *testing.T) {
	config := configSetup(t)
	logger := log.NewNopLogger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: logger})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, stateData.Height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock

	ensurePrevoteMatch(t, voteCh, height, round, propBlock.Hash())
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)
	// the others sign a polka but we don't see it
	prevotes := signVotes(ctx, t, tmproto.PrevoteType, config.ChainID(), blockID, stateData.state.LastAppHash,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash,
		vs2, vs3, vs4)

	// we do see them precommit nil
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// cs1 precommit nil
	ensurePrecommit(t, voteCh, height, round)
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round
	cs2 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	prop, propBlock := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round)
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	r2BlockID := propBlock.BlockID(propBlockParts)

	ensureNewRound(t, newRoundCh, height, round)

	//XXX: this isnt guaranteed to get there before the timeoutPropose ...
	err = cs1.SetProposalAndBlock(ctx, prop, propBlockParts, "some peer")
	require.NoError(t, err)
	/*Round2
	// we timeout and prevote our lock
	// a polka happened but we didn't see it!
	*/

	ensureNewProposal(t, proposalCh, height, round)

	rs = cs1.GetRoundState()

	require.Nil(t, rs.LockedBlock, "we should not be locked!")

	// go to prevote, prevote for proposal block
	ensurePrevoteMatch(t, voteCh, height, round, r2BlockID.Hash)

	// now we see the others prevote for it, so we should lock on it
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), r2BlockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted
	validatePrecommit(ctx, t, cs1, round, round, vss[0], r2BlockID.Hash, r2BlockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	/*Round3
	we see the polka from round 1 but we shouldn't unlock!
	*/

	// timeout of propose
	ensureNewTimeout(t, timeoutProposeCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	// finish prevote
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	newStepCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRoundStep)

	// before prevotes from the previous round are added
	// add prevotes from the earlier round
	addVotes(cs1, prevotes...)

	ensureNoNewRoundStep(t, newStepCh)
}

// 4 vals.
// polka P0 at R0, P1 at R1, and P2 at R2,
// we lock on P0 at R0, don't see P1, and unlock using P2 at R2
// then we should make sure we don't lock using P1

// What we want:
// dont see P0, lock on P1 at R1, dont unlock using P0 at R2
func TestStateLock_POLSafety2(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: consensusLogger(t)})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// the block for R0: gets polkad but we miss it
	// (even though we signed it, shhh)
	_, propBlock0 := decideProposal(ctx, t, cs1, vss[0], height, round)
	propBlockParts0, err := propBlock0.MakePartSet(partSize)
	require.NoError(t, err)
	propBlockID0 := propBlock0.BlockID(propBlockParts0)

	// the others sign a polka but we don't see it
	prevotes := signVotes(ctx, t, tmproto.PrevoteType, config.ChainID(), propBlockID0, stateData.state.LastAppHash,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash,
		vs2, vs3, vs4)

	// the block for round 1
	// We add some tx so that the proposal will differ from the round 0 one
	// We cannot rely on time because blocks at initial height have genesis time
	cs2 := newState(ctx, t, cs1.logger, stateData.state, vs2, newKVStoreFunc(t)(cs1.logger, ""))
	mpool := (cs2.txNotifier).(mempool.Mempool)
	err = mpool.CheckTx(ctx, types.Tx("round1"), nil, mempool.TxInfo{})
	assert.NoError(t, err)

	prop1, propBlock1 := decideProposal(ctx, t, cs2, vs2, vs2.Height, vs2.Round+1)
	propBlockParts1, err := propBlock1.MakePartSet(partSize)
	require.NoError(t, err)
	propBlockID1 := propBlock1.BlockID(propBlockParts1)

	incrementRound(vs2, vs3, vs4)

	round++ // moving to the next round

	// jump in at round 1
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, prop1, propBlockParts1, "some peer")
	require.NoError(t, err)
	ensureNewProposal(t, proposalCh, height, round)

	ensurePrevoteMatch(t, voteCh, height, round, propBlockID1.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), propBlockID1, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(ctx, t, cs1, round, round, vss[0], propBlockID1.Hash, propBlockID1.Hash)

	stateData = cs1.GetStateData()
	assert.True(t, stateData.LockedBlock.IsIdentifiedBy(stateData.LockedBlockParts, propBlockID1), "invalid block locked")
	assert.Equal(t, round, stateData.LockedRound, "invalid round locked")

	// add precommits from the rest
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs4)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), propBlockID1, vs3)

	incrementRound(vs2, vs3, vs4)

	// timeout of precommit wait to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	round++ // moving to the next round
	// in round 2 we see the polkad block from round 0
	newProp := types.NewProposal(height, 1, round, 0, propBlockID0, propBlock0.Header.Time)
	p := newProp.ToProto()
	_, valSet := cs1.GetValidatorSet()
	_, err = vs3.SignProposal(ctx, config.ChainID(), valSet.QuorumType, valSet.QuorumHash, p)
	require.NoError(t, err)

	newProp.Signature = p.Signature

	err = cs1.SetProposalAndBlock(ctx, newProp, propBlockParts0, "some peer")
	require.NoError(t, err)

	// Add the pol votes
	addVotes(cs1, prevotes...)

	ensureNewRound(t, newRoundCh, height, round)

	/*Round2
	// now we see the polka from round 1, but we shouldnt unlock
	*/
	ensureNewProposal(t, proposalCh, height, round)

	ensurePrevote(t, voteCh, height, round)
	stateData = cs1.GetStateData()
	assert.True(t, stateData.LockedBlock.IsIdentifiedBy(stateData.LockedBlockParts, propBlockID1), "invalid block locked")
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

}

// TestState_PrevotePOLFromPreviousRound tests that a validator will prevote
// for a block if it is locked on a different block but saw a POL for the block
// it is not locked on in a previous round.
func TestState_PrevotePOLFromPreviousRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)
	logger := log.NewNopLogger()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: logger})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	startTestRound(ctx, cs1, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	r0BlockID := rs.BlockID()

	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), r0BlockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], r0BlockID.Hash, r0BlockID.Hash)

	// add precommits from the rest of the validators.
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Round 1:
		Create a block, D but do not send a proposal for it to cs1.
		Send a prevote for D from each of the validators to cs1 so that cs1 sees a POL.
		Send a precommit for nil from all of the validtors to cs1.

		cs1 has now seen greater than 2/3 of the voting power prevote D in this round
		but cs1 did not see the proposal for D in this round so it will not prevote or precommit it.
	*/

	incrementRound(vs2, vs3, vs4)
	round++
	// Generate a new proposal block.
	cs2 := newState(ctx, t, logger, stateData.state, vs2, newKVStoreFunc(t)(logger, ""))
	cs2StateData := cs2.GetStateData()
	cs2StateData.ValidRound = 1
	err = cs2StateData.Save()
	require.NoError(t, err)
	propR1, propBlockR1 := decideProposal(ctx, t, cs2, vs2, vs2.Height, round)

	assert.EqualValues(t, 1, propR1.POLRound)

	propBlockR1Parts, err := propBlockR1.MakePartSet(partSize)
	require.NoError(t, err)
	r1BlockID := propBlockR1.BlockID(propBlockR1Parts)
	require.NotEqual(t, r1BlockID.Hash, r0BlockID.Hash)

	ensureNewRound(t, newRoundCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), r1BlockID, vs2, vs3, vs4)

	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	/*
		Create a new proposal for D, the same block from Round 1.
		cs1 already saw greater than 2/3 of the voting power on the network vote for
		D in a previous round, so it should prevote D once it receives a proposal for it.

		cs1 does not need to receive prevotes from other validators before the proposal
		in this round. It will still prevote the block.

		Send cs1 prevotes for nil and check that it still prevotes its locked block
		and not the block that it prevoted.
	*/
	incrementRound(vs2, vs3, vs4)
	round++
	propR2 := types.NewProposal(height, 1, round, 1, r1BlockID, propBlockR1.Header.Time)
	p := propR2.ToProto()
	_, valSet := cs1.GetValidatorSet()
	_, err = vs3.SignProposal(ctx, stateData.state.ChainID, valSet.QuorumType, valSet.QuorumHash, p)
	require.NoError(t, err)
	propR2.Signature = p.Signature

	// cs1 receives a proposal for D, the block that received a POL in round 1.
	err = cs1.SetProposalAndBlock(ctx, propR2, propBlockR1Parts, "")
	require.NoError(t, err)

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)

	// We should now prevote this block, despite being locked on the block from
	// round 0.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], r1BlockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	// cs1 did not receive a POL within this round, so it should remain locked
	// on the block from round 0.
	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, r0BlockID.Hash)
}

// 4 vals.
// polka P0 at R0 for B0. We lock B0 on P0 at R0.

// What we want:
// P0 proposes B0 at R3.
func TestProposeValidBlock(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	// the others sign a polka
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted the proposed block in this round.

	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	// timeout of propose
	ensureNewTimeout(t, timeoutProposeCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	// We did not see a valid proposal within this round, so prevote nil.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted nil during this round because we received
	// >2/3 precommits for nil from the other validators.
	validatePrecommit(ctx, t, cs1, round, 0, vss[0], nil, blockID.Hash)

	incrementRound(vs2, vs3, vs4)
	incrementRound(vs2, vs3, vs4)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	round += 2 // increment by multiple rounds

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)

	rs = cs1.GetRoundState()
	assert.True(t, bytes.Equal(rs.ProposalBlock.Hash(), blockID.Hash))
	assert.True(t, bytes.Equal(rs.ProposalBlock.Hash(), rs.ValidBlock.Hash()))
	assert.True(t, rs.Proposal.POLRound == rs.ValidRound)
	assert.True(t, bytes.Equal(rs.Proposal.BlockID.Hash, rs.ValidBlock.Hash()))
}

// What we want:
// P0 holds an untimely valid block B, not locked, when its turn to propose
// comes. It proposes B again, unchanged and with B's valid round as the POL
// round, and prevotes B. Validators locked on B prevote nil for any new block.
func TestProposeUntimelyValidBlock(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const untimelyHeight = 2 // the initial height checks the genesis time, not timeliness
	// B's proposal is dated as received an hour after its timestamp.
	delayProposal := func(cs *State) {
		cs.msgMiddlewares = append(cs.msgMiddlewares, func(hd msgHandlerFunc) msgHandlerFunc {
			return func(ctx context.Context, stateData *StateData, msg msgEnvelope) error {
				if m, ok := msg.Msg.(*ProposalMessage); ok &&
					m.Proposal.Height == untimelyHeight && m.Proposal.Round == 0 {
					msg.ReceiveTime = m.Proposal.Timestamp.Add(time.Hour)
				}
				return hd(ctx, stateData, msg)
			}
		})
	}
	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, stateOpts: []StateOption{delayProposal}})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	require.EqualValues(t, untimelyHeight-1, height)

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockHeaderCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlockHeader)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// Height 1: P0 proposes and everyone commits its block.
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := rs.BlockID()
	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)
	ensurePrecommitMatch(t, voteCh, height, round, blockID.Hash)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2, vs3, vs4)
	ensureNewBlockHeader(t, newBlockHeaderCh, height, blockID.Hash)

	height++
	incrementHeight(vs2, vs3, vs4)
	ensureNewRound(t, newRoundCh, height, round)

	// Height 2, round 0: vs2 proposes B, which P0 misses until after its
	// precommit, so P0 does not lock B.
	ensurePrevoteMatch(t, voteCh, height, round, nil)
	prop, propBlock := decideProposal(ctx, t, cs1, vs2, height, round)
	propParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	validBlockID := propBlock.BlockID(propParts)
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), validBlockID, vs2, vs3, vs4)
	ensurePrecommitMatch(t, voteCh, height, round, nil)

	// B completes after the polka: it becomes the valid block, dated untimely.
	require.NoError(t, cs1.SetProposalAndBlock(ctx, prop, propParts, "some peer"))
	ensureNewProposal(t, proposalCh, height, round)
	sp := stateData.state.ConsensusParams.Synchrony.SynchronyParamsOrDefaults()
	require.Eventually(t, func() bool {
		rs := cs1.GetRoundState()
		return rs.ValidRound == round && bytes.Equal(rs.ValidBlock.Hash(), validBlockID.Hash)
	}, ensureTimeout, 10*time.Millisecond, "B must become the valid block")
	rs = cs1.GetRoundState()
	require.EqualValues(t, -1, rs.LockedRound, "precondition: P0 must not be locked")
	require.False(t, rs.ValidBlock.IsTimely(rs.ValidBlockRecvTime, sp, rs.ValidRound),
		"precondition: the valid block must be untimely")

	// Nil rounds until P0's turn to propose.
	proposerRound := round + 1
	for {
		proposer, err := rs.ProposerSelector.Copy().GetProposer(height, proposerRound)
		require.NoError(t, err)
		if bytes.Equal(proposer.ProTxHash, proTxHash) {
			break
		}
		proposerRound++
	}
	for ; round < proposerRound; round++ {
		if round > 0 {
			ensurePrevoteMatch(t, voteCh, height, round, nil)
		}
		signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)
		if round > 0 {
			ensurePrecommitMatch(t, voteCh, height, round, nil)
		}
		incrementRound(vs2, vs3, vs4)
		ensureNewRound(t, newRoundCh, height, round+1)
	}

	ensureNewProposal(t, proposalCh, height, round)
	rs = cs1.GetRoundState()
	require.True(t, rs.ProposalBlockHasID(validBlockID), "the untimely valid block must be re-proposed")
	assert.EqualValues(t, 0, rs.Proposal.POLRound)
	assert.True(t, rs.Proposal.Timestamp.Equal(propBlock.Time), "a re-proposal keeps the block's time")
	ensurePrevoteMatch(t, voteCh, height, round, validBlockID.Hash)

	// The others hold the same polka and prevote B too, which decides the height.
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), validBlockID, vs2, vs3, vs4)
	ensurePrecommitMatch(t, voteCh, height, round, validBlockID.Hash)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), validBlockID, vs2, vs3, vs4)
	ensureNewBlockHeader(t, newBlockHeaderCh, height, validBlockID.Hash)
}

// TestStatePrevoteLateReproposalWithPOL tests that a validator that missed block B
// in round 0, and so never held it as its valid block, prevotes B when it is
// proposed again in round 1 with POL round 0, however late that proposal arrives,
// once it holds +2/3 prevotes for B in round 0.
func TestStatePrevoteLateReproposalWithPOL(t *testing.T) {
	const lateHeight = 2 // the initial height checks the genesis time, not timeliness

	for name, tc := range map[string]struct {
		// prevotes for B in round 0 that arrive before and after the re-proposal
		before, after int
		wantPrevote   bool
	}{
		"polka held before the proposal":     {before: 3, wantPrevote: true},
		"polka completed after the proposal": {before: 2, after: 1, wantPrevote: true},
		"polka never completed":              {before: 2},
	} {
		t.Run(name, func(t *testing.T) {
			config := configSetup(t)
			consensusParams := factory.ConsensusParams()
			if tc.wantPrevote {
				// The polka must lead to the prevote, not round 1's propose timeout.
				consensusParams.Timeout.ProposeDelta = time.Minute
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Round 1's proposal is dated as received an hour after its timestamp.
			delayProposal := func(cs *State) {
				cs.msgMiddlewares = append(cs.msgMiddlewares, func(hd msgHandlerFunc) msgHandlerFunc {
					return func(ctx context.Context, stateData *StateData, msg msgEnvelope) error {
						if m, ok := msg.Msg.(*ProposalMessage); ok &&
							m.Proposal.Height == lateHeight && m.Proposal.Round == 1 {
							msg.ReceiveTime = m.Proposal.Timestamp.Add(time.Hour)
						}
						return hd(ctx, stateData, msg)
					}
				})
			}
			cs1, vss := makeState(ctx, t, makeStateArgs{config: config, consensusParams: consensusParams, stateOpts: []StateOption{delayProposal}})
			others := vss[1:]
			stateData := cs1.GetStateData()
			height, round := stateData.Height, stateData.Round
			require.EqualValues(t, lateHeight-1, height)

			proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
			newBlockHeaderCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlockHeader)
			proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
			require.NoError(t, err)
			voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

			// Height 1: P0 proposes and everyone commits its block.
			startTestRound(ctx, cs1, height, round)
			ensureNewRound(t, newRoundCh, height, round)
			ensureNewProposal(t, proposalCh, height, round)
			rs := cs1.GetRoundState()
			blockID := rs.BlockID()
			ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)
			signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, others...)
			ensurePrecommitMatch(t, voteCh, height, round, blockID.Hash)
			signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, others...)
			ensureNewBlockHeader(t, newBlockHeaderCh, height, blockID.Hash)

			// Height 2, round 0: P0 misses B and prevotes nil.
			height++
			incrementHeight(others...)
			ensureNewRound(t, newRoundCh, height, round)
			ensurePrevoteMatch(t, voteCh, height, round, nil)
			_, block := decideProposal(ctx, t, cs1, vss[1], height, round)
			parts, err := block.MakePartSet(types.BlockPartSizeBytes)
			require.NoError(t, err)
			blockID = block.BlockID(parts)
			stateData = cs1.GetStateData()
			prevotes := signVotes(ctx, t, tmproto.PrevoteType, config.ChainID(), blockID, stateData.AppHash,
				stateData.Validators.QuorumType, stateData.Validators.QuorumHash, others...)
			addVotes(cs1, prevotes[:tc.before]...)
			ensurePrecommitMatch(t, voteCh, height, round, nil)
			signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, others...)

			// Round 1: B is proposed again.
			round++
			ensureNewRound(t, newRoundCh, height, round)
			rs = cs1.GetRoundState()
			require.Nil(t, rs.ValidBlock, "precondition: P0 must not hold a valid block")
			proposer, err := rs.ProposerSelector.Copy().GetProposer(height, round)
			require.NoError(t, err)
			proposal := types.NewProposal(height, 1, round, 0, blockID, block.Time)
			protoProposal := proposal.ToProto()
			signed := false
			for _, vs := range others {
				vsProTxHash, err := vs.GetProTxHash(ctx)
				require.NoError(t, err)
				if bytes.Equal(vsProTxHash, proposer.ProTxHash) {
					_, err = vs.SignProposal(ctx, config.ChainID(), stateData.Validators.QuorumType,
						stateData.Validators.QuorumHash, protoProposal)
					require.NoError(t, err)
					signed = true
				}
			}
			require.True(t, signed, "precondition: P0 must not propose in round 1")
			proposal.Signature = protoProposal.Signature
			require.NoError(t, cs1.SetProposalAndBlock(ctx, proposal, parts, "some peer"))
			ensureNewProposal(t, proposalCh, height, round)
			addVotes(cs1, prevotes[tc.before:tc.before+tc.after]...)

			var want types.BlockID
			if tc.wantPrevote {
				want = blockID
			}
			event, ok := ensureMessageBeforeTimeout(t, voteCh, ensureTimeout).Data().(types.EventDataVote)
			require.True(t, ok)
			require.Equal(t, tmproto.PrevoteType, event.Vote.Type)
			require.Equal(t, round, event.Vote.Round)
			require.True(t, want.Equals(event.Vote.BlockID), "want prevote for %v, got %v", want, event.Vote.BlockID)
		})
	}
}

// What we want:
// P0 miss to lock B but set valid block to B after receiving delayed prevote.
func TestSetValidBlockOnDelayedPrevote(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	// vs2 send prevote for propBlock
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2)

	// vs3 send prevote nil
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs3)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)

	rs = cs1.GetRoundState()

	assert.True(t, rs.ValidBlock == nil)
	assert.True(t, rs.ValidBlockParts == nil)
	assert.True(t, rs.ValidRound == -1)

	// vs2 send (delayed) prevote for propBlock
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs4)

	ensureNewValidBlock(t, validBlockCh, height, round)

	rs = cs1.GetRoundState()

	assert.True(t, bytes.Equal(rs.ValidBlock.Hash(), blockID.Hash))
	assert.True(t, rs.ValidBlockParts.Header().Equals(blockID.PartSetHeader))
	assert.True(t, rs.ValidRound == round)
}

// What we want:
// P0 miss to lock B as Proposal Block is missing, but set valid block to B after
// receiving delayed Block Proposal.
func TestSetValidBlockOnDelayedProposal(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	round++ // move to round in which P0 is not proposer
	incrementRound(vs2, vs3, vs4)

	startTestRound(ctx, cs1, stateData.Height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewTimeout(t, timeoutProposeCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	ensurePrevoteMatch(t, voteCh, height, round, nil)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round+1)
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)

	// vs2, vs3 and vs4 send prevote for propBlock
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)
	ensureNewValidBlock(t, validBlockCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)

	partSet, err = propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	err = cs1.SetProposalAndBlock(ctx, prop, partSet, "some peer")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()

	assert.Equal(t, rs.ProposalBlock.Hash(), blockID.Hash)
	assert.True(t, rs.ProposalBlockParts.Header().Equals(blockID.PartSetHeader))
	assert.True(t, rs.Round == round)
}

func TestProcessProposalAccept(t *testing.T) {
	for _, testCase := range []struct {
		name               string
		accept             bool
		expectedNilPrevote bool
	}{
		{
			name:               "accepted block is prevoted",
			accept:             true,
			expectedNilPrevote: false,
		},
		{
			name:               "rejected block is not prevoted",
			accept:             false,
			expectedNilPrevote: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			config := configSetup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			m := abcimocks.NewApplication(t)
			status := abci.ResponseProcessProposal_REJECT
			if testCase.accept {
				status = abci.ResponseProcessProposal_ACCEPT
			}
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
				AppHash: make([]byte, crypto.DefaultAppHashSize),
				Status:  status,
			}, nil)
			m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
				AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
			}, nil).Maybe()

			cs1, _ := makeState(ctx, t, makeStateArgs{config: config, application: m})
			stateData := cs1.GetStateData()
			height, round := stateData.Height, stateData.Round

			proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
			proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
			require.NoError(t, err)
			voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

			startTestRound(ctx, cs1, height, round)
			ensureNewRound(t, newRoundCh, height, round)

			ensureNewProposal(t, proposalCh, height, round)
			rs := cs1.GetRoundState()
			var prevoteHash tmbytes.HexBytes
			if !testCase.expectedNilPrevote {
				prevoteHash = rs.ProposalBlock.Hash()
			}
			ensurePrevoteMatch(t, voteCh, height, round, prevoteHash)
		})
	}
}

func TestFinalizeBlockCalled(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		voteNil      bool
		expectCalled bool
	}{
		{
			name:         "finalize block called when block committed",
			voteNil:      false,
			expectCalled: true,
		},
		{
			name:         "not called when block not committed",
			voteNil:      true,
			expectCalled: false,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			config := configSetup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			m := abcimocks.NewApplication(t)
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
				AppHash: make([]byte, crypto.DefaultAppHashSize),
				Status:  abci.ResponseProcessProposal_ACCEPT,
			}, nil)
			m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
				AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
			}, nil)
			// We only expect VerifyVoteExtension to be called on non-nil precommits.
			// https://github.com/tendermint/tendermint/issues/8487
			if !testCase.voteNil {
				m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{}, nil)
				m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{
					Status: abci.ResponseVerifyVoteExtension_ACCEPT,
				}, nil)
			}
			r := &abci.ResponseProcessProposal{AppHash: []byte("the_hash")}
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(r, nil).Maybe()
			m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{}, nil).Maybe()

			cs1, vss := makeState(ctx, t, makeStateArgs{config: config, application: m})
			stateData := cs1.GetStateData()
			height, round := stateData.Height, stateData.Round

			proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
			proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
			require.NoError(t, err)
			voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

			startTestRound(ctx, cs1, stateData.Height, round)
			ensureNewRound(t, newRoundCh, height, round)
			ensureNewProposal(t, proposalCh, height, round)
			rs := cs1.GetRoundState()

			blockID := types.BlockID{}
			nextRound := round + 1
			nextHeight := height
			if !testCase.voteNil {
				nextRound = 0
				nextHeight = height + 1
				blockID = rs.BlockID()
			}

			signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vss[1:]...)
			ensurePrevoteMatch(t, voteCh, height, round, rs.ProposalBlock.Hash())

			signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vss[1:]...)
			ensurePrecommit(t, voteCh, height, round)

			ensureNewRound(t, newRoundCh, nextHeight, nextRound)
			m.AssertExpectations(t)

			if !testCase.expectCalled {
				m.AssertNotCalled(t, "FinalizeBlock", mock.Anything, mock.Anything)
			} else {
				m.AssertCalled(t, "FinalizeBlock", mock.Anything, mock.Anything)
			}
		})
	}
}

func TestExtendVote(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	voteExtensions := types.MustVoteExtensionsFromProto(t, &tmproto.VoteExtension{
		Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
		Extension: []byte("extension"),
	})

	m := abcimocks.NewApplication(t)
	m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize),
		Status:  abci.ResponseProcessProposal_ACCEPT,
	}, nil)
	m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
	}, nil)
	m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
		VoteExtensions: []*abci.ExtendVoteExtension{
			{
				Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
				Extension: []byte("extension"),
			},
		},
	}, nil)
	m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{
		Status: abci.ResponseVerifyVoteExtension_ACCEPT,
	}, nil)
	m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{}, nil).Maybe()
	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, application: m})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	proTxHashMap := make(map[string]struct{})
	for _, vs := range vss {
		pth, _ := vs.GetProTxHash(ctx)
		proTxHashMap[pth.String()] = struct{}{}
	}

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)

	m.AssertNotCalled(t, "ExtendVote", mock.Anything, mock.Anything)

	rs := cs1.GetRoundState()

	blockID := rs.BlockID()

	reqExtendVoteFunc := mock.MatchedBy(func(req *abci.RequestExtendVote) bool {
		return assert.Equal(t, req.Height, height) &&
			assert.Equal(t, []byte(blockID.Hash), req.Hash) &&
			assert.Equal(t, req.Round, round)
	})
	m.On("ExtendVote", mock.Anything, reqExtendVoteFunc).Return(&abci.ResponseExtendVote{
		VoteExtensions: voteExtensions.ToExtendProto(),
	}, nil)
	reqVerifyVoteExtFunc := mock.MatchedBy(func(req *abci.RequestVerifyVoteExtension) bool {
		_, ok := proTxHashMap[types.ProTxHash(req.ValidatorProTxHash).String()]
		return assert.Equal(t, blockID.Hash.Bytes(), req.Hash) &&
			assert.Equal(t, height, req.Height) &&
			assert.Equal(t, round, req.Round) &&
			assert.Equal(t, voteExtensions.ToExtendProto(), req.VoteExtensions) &&
			assert.True(t, ok || len(req.ValidatorProTxHash) == 0)
	})
	m.On("VerifyVoteExtension", mock.Anything, reqVerifyVoteExtFunc).
		Return(&abci.ResponseVerifyVoteExtension{
			Status: abci.ResponseVerifyVoteExtension_ACCEPT,
		}, nil)
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vss[1:]...)
	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	ensurePrecommit(t, voteCh, height, round)
	signAddPrecommitsWithExtension(ctx, t, cs1, config.ChainID(), blockID, voteExtensions, vss[1:]...)
	ensureNewRound(t, newRoundCh, height+1, 0)
	m.AssertExpectations(t)
	mock.AssertExpectationsForObjects(t, m)
}

// TestCorrectABCIRound checks if ABCI receives correct round number in requests.
func TestCorrectABCIRound(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := abcimocks.NewApplication(t)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, application: m})
	stateData := cs1.GetStateData()
	height := stateData.Height

	proTxHashMap := make(map[string]struct{})
	for _, vs := range vss {
		pth, _ := vs.GetProTxHash(ctx)
		proTxHashMap[pth.String()] = struct{}{}
	}

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// Doing 4 empty rounds, to ensure round != 0 and cs1 is proposer
	var round int32
	for round = 0; round < 4; round++ {
		t.Logf("Starting round %d", round)
		// we are proposer, so expect proposal
		if round%4 == 0 {
			mockProposerApplicationCalls(t, m, round, false)
		}

		stateData = cs1.GetStateData()
		// start the test on round 0
		if round == 0 {
			startTestRound(ctx, cs1, stateData.Height, round)
		}
		ensureNewRound(t, newRoundCh, height, round)

		if round%4 == 0 {
			ensureNewProposal(t, proposalCh, height, round)
		}

		ensurePrevote(t, voteCh, height, round)
		signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vss...)
		ensurePrecommit(t, voteCh, height, round)
		incrementRound(vss...)
	}

	// Now, at round 4, it's time to generate the block.
	assert.EqualValues(t, 4, round)
	mockProposerApplicationCalls(t, m, round, true)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)

	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vss[1:]...)
	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	ensurePrecommitMatch(t, voteCh, height, round, blockID.Hash)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vss[1:]...)

	ensureNewRound(t, newRoundCh, height+1, 0)
	time.Sleep(time.Second)
	m.AssertExpectations(t)
	mock.AssertExpectationsForObjects(t, m)
}

// TestVerifyVoteExtensionNotCalledOnAbsentPrecommit tests that the VerifyVoteExtension
// method is not called for a validator's vote that is never delivered.
func TestVerifyVoteExtensionNotCalledOnAbsentPrecommit(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	voteExtensions := types.MustVoteExtensionsFromProto(t, &tmproto.VoteExtension{
		Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
		Extension: []byte("extension"),
	})

	m := abcimocks.NewApplication(t)
	m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize),
		Status:  abci.ResponseProcessProposal_ACCEPT,
	}, nil)
	m.On("PrepareProposal", mock.Anything, mock.Anything).Return(&abci.ResponsePrepareProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
	}, nil)
	m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
		VoteExtensions: voteExtensions.ToExtendProto(),
	}, nil)
	m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(&abci.ResponseFinalizeBlock{}, nil).Maybe()
	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, application: m})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	proTxHashMap := make(map[string]struct{})
	for _, vs := range vss {
		pth, _ := vs.GetProTxHash(ctx)
		proTxHashMap[pth.String()] = struct{}{}
	}

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	startTestRound(ctx, cs1, stateData.Height, round)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()

	blockID := rs.BlockID()

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vss...)
	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	ensurePrecommit(t, voteCh, height, round)

	m.AssertCalled(t, "ExtendVote", mock.Anything, &abci.RequestExtendVote{
		Height: height,
		Round:  round,
		Hash:   blockID.Hash,
	})
	reqVerifyVoteExtFunc := mock.MatchedBy(func(req *abci.RequestVerifyVoteExtension) bool {
		_, ok := proTxHashMap[types.ProTxHash(req.ValidatorProTxHash).String()]
		return assert.Equal(t, blockID.Hash.Bytes(), req.Hash) &&
			assert.Equal(t, height, req.Height) &&
			assert.Equal(t, round, req.Round) &&
			assert.Equal(t, voteExtensions.ToExtendProto(), req.VoteExtensions) &&
			assert.True(t, ok || len(req.ValidatorProTxHash) == 0)
	})
	m.On("VerifyVoteExtension", mock.Anything, reqVerifyVoteExtFunc).
		Return(&abci.ResponseVerifyVoteExtension{
			Status: abci.ResponseVerifyVoteExtension_ACCEPT,
		}, nil)

	signAddPrecommitsWithExtension(ctx, t, cs1, config.ChainID(), blockID, voteExtensions, vss[2:]...)
	ensureNewRound(t, newRoundCh, height+1, 0)
	m.AssertExpectations(t)

	// vss[1] did not issue a precommit for the block, ensure that a vote extension
	// for its address was not sent to the application.
	proTxHash, err = vss[1].GetProTxHash(ctx)
	require.NoError(t, err)
	m.AssertNotCalled(t, "VerifyVoteExtension", ctx, &abci.RequestVerifyVoteExtension{
		Hash:               blockID.Hash,
		ValidatorProTxHash: proTxHash,
		Height:             height,
		Round:              round,
		VoteExtensions: []*abci.ExtendVoteExtension{
			{
				Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
				Extension: []byte("extension"),
			},
		},
	})

}

// TestPrepareProposalReceivesVoteExtensions tests that the PrepareProposal method
// is called with the vote extensions from the previous height. The test functions
// be completing a consensus height with a mock application as the proposer. The
// test then proceeds to fail several rounds of consensus until the mock application
// is the proposer again and ensures that the mock application receives the set of
// vote extensions from the previous consensus instance.
func TestPrepareProposalReceivesVoteExtensions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := configSetup(t)

	voteExtensions := types.MustVoteExtensionsFromProto(t,
		&tmproto.VoteExtension{
			Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER_RAW,
			Extension: crypto.Checksum([]byte("extension-raw")),
		}, &tmproto.VoteExtension{
			Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
			Extension: []byte("deterministic"),
		},
	)

	m := &abcimocks.Application{}
	m.On("ExtendVote", mock.Anything, mock.Anything).Return(&abci.ResponseExtendVote{
		VoteExtensions: voteExtensions.ToExtendProto(),
	}, nil)
	m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize),
		Status:  abci.ResponseProcessProposal_ACCEPT,
	}, nil)

	// matcher for prepare proposal request
	m.On("PrepareProposal", mock.Anything, mock.MatchedBy(func(r *abci.RequestPrepareProposal) bool {
		if r.Height == 1 {
			return assert.Empty(t, r.GetLocalLastCommit().ThresholdVoteExtensions, "no vote extensions should be present on the first height")
		}

		// at height 2, we expect the vote extensions from the previous height to be present.
		extensions := make([][]byte, 0)
		for _, ext := range r.GetLocalLastCommit().ThresholdVoteExtensions {
			extensions = append(extensions, ext.Extension)
		}
		return assert.EqualValues(t, 2, r.Height) &&
			assert.EqualValues(t, 3, r.Round) &&
			assert.Len(t, r.GetLocalLastCommit().ThresholdVoteExtensions, 2, "expected 2 vote extensions at height %d", r.Height) &&
			assert.EqualValues(t, voteExtensions.GetExtensions(), extensions)

	})).Return(&abci.ResponsePrepareProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
	}, nil)

	m.On("VerifyVoteExtension", mock.Anything, mock.Anything).Return(&abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil)

	// We expect 2 threshold-recovered vote extensions in current Commit
	m.On("FinalizeBlock", mock.Anything, mock.MatchedBy(func(r *abci.RequestFinalizeBlock) bool {
		assert.Len(t, r.Commit.ThresholdVoteExtensions, 2)
		vexts := r.Commit.ThresholdVoteExtensions

		return bytes.Equal(vexts[0].Extension, voteExtensions[0].GetExtension()) &&
			bytes.Equal(vexts[1].Extension, voteExtensions[1].GetExtension())

	})).Return(&abci.ResponseFinalizeBlock{}, nil)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, application: m})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)

	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vss[1:]...)

	// create a precommit for each validator with the associated vote extension.
	signAddPrecommitsWithExtension(ctx, t, cs1, config.ChainID(), blockID, voteExtensions, vss[1:]...)

	ensurePrevote(t, voteCh, height, round)

	// ensure that the height is committed.
	ensurePrecommitMatch(t, voteCh, height, round, blockID.Hash)
	incrementHeight(vss[1:]...)

	height++
	round = 0
	ensureNewRound(t, newRoundCh, height, round)
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)
	round = 3

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vss[1:]...)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)

	m.AssertExpectations(t)
}

// 4 vals, 3 Nil Precommits at P0
// What we want:
// P0 waits for timeoutPrecommit before starting next round
func TestWaitingTimeoutOnNilPolka(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	// start round
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())
	ensureNewRound(t, newRoundCh, height, round+1)
}

// 4 vals, 3 Prevotes for nil from the higher round.
// What we want:
// P0 waits for timeoutPropose in the next round before entering prevote
func TestWaitingTimeoutProposeOnNewRound(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrevote(t, voteCh, height, round)

	incrementRound(vss[1:]...)
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	ensurePrevoteMatch(t, voteCh, height, round, nil)
}

// 4 vals, 3 Precommits for nil from the higher round.
// What we want:
// P0 jump to higher round, precommit and start precommit wait
func TestRoundSkipOnNilPolkaFromHigherRound(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrevote(t, voteCh, height, round)

	incrementRound(vss[1:]...)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)

	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)
}

// 4 vals, 3 Prevotes for nil in the current round.
// What we want:
// P0 wait for timeoutPropose to expire before sending prevote.
func TestWaitTimeoutProposeOnNilPolkaForTheCurrentRound(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, int32(1)

	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round in which PO is not proposer
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	incrementRound(vss[1:]...)
	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutProposeCh, height, round, stateData.proposeTimeout(round).Nanoseconds())

	ensurePrevoteMatch(t, voteCh, height, round, nil)
}

// What we want:
// P0 emit NewValidBlock event upon receiving 2/3+ Precommit for B but hasn't received block B yet
func TestEmitNewValidBlockEventOnCommitWithoutBlock(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, int32(1)

	incrementRound(vs2, vs3, vs4)

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)

	_, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round)
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)

	// start round in which PO is not proposer
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	// vs2, vs3 and vs4 send precommit for propBlock
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2, vs3, vs4)
	ensureNewValidBlock(t, validBlockCh, height, round)

	rs := cs1.GetRoundState()
	// due to some delays, we might be on Precommit or ApplyCommit step,
	// as these steps just follow one another with no delay
	assert.Contains(t, []cstypes.RoundStepType{cstypes.RoundStepPrecommit, cstypes.RoundStepApplyCommit}, rs.Step)
	assert.Nil(t, rs.ProposalBlock)
	assert.True(t, rs.ProposalBlockParts.Header().Equals(blockID.PartSetHeader))
}

// What we want:
// P0 receives 2/3+ Precommit for B for round 0, while being in round 1. It emits NewValidBlock event.
// After receiving block, it executes block and moves to the next height.
func TestCommitFromPreviousRound(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, logger: log.NewTestingLogger(t)})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, int32(1)

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, vs2.Height, vs2.Round)
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)
	// start round in which PO is not proposer
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	// vs2, vs3 and vs4 send precommit for propBlock for the previous round
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs2, vs3, vs4)
	cs1.emitter.AddListener(types.EventValidBlockValue, func(data tmevents.EventData) error {
		rs := data.(*cstypes.RoundState)
		assert.Equal(t, cstypes.RoundStepPropose, rs.Step)
		assert.Equal(t, int32(-1), rs.CommitRound)
		assert.Nil(t, rs.ProposalBlock)
		assert.True(t, rs.ProposalBlockParts.Header().Equals(blockID.PartSetHeader))
		return nil
	})
	ensureNewValidBlock(t, validBlockCh, height, round)

	partSet, err = propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	err = cs1.SetProposalAndBlock(ctx, prop, partSet, "some peer")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)
	ensureNewRound(t, newRoundCh, height+1, 0)
}

type fakeTxNotifier struct {
	ch chan struct{}
}

func (n *fakeTxNotifier) TxsAvailable() <-chan struct{} {
	return n.ch
}

func (n *fakeTxNotifier) Notify() {
	n.ch <- struct{}{}
}

// 2 vals precommit votes for a block but node times out waiting for the third. Move to next round
// and third precommit arrives which leads to the commit of that header and the correct
// start of the next round
func TestStartNextHeightCorrectlyAfterTimeout(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	stateData := cs1.GetStateData()
	err := stateData.Save()
	require.NoError(t, err)
	cs1.txNotifier = &fakeTxNotifier{ch: make(chan struct{})}

	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := stateData.Height, stateData.Round

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	precommitTimeoutCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockHeader := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlockHeader)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs3)

	// wait till timeout occurs
	ensureNewTimeout(t, precommitTimeoutCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	ensureNewRound(t, newRoundCh, height, round+1)

	// majority is now reached
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs4)

	ensureNewBlockHeader(t, newBlockHeader, height, blockID.Hash)

	cs1.txNotifier.(*fakeTxNotifier).Notify()

	ensureNewTimeout(t, timeoutProposeCh, height+1, round, stateData.proposeTimeout(round).Nanoseconds())
	rs = cs1.GetRoundState()
	assert.False(
		t,
		rs.TriggeredTimeoutPrecommit,
		"triggeredTimeoutPrecommit should be false at the beginning of each round")
}

func TestResetTimeoutPrecommitUponNewHeight(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	stateData := cs1.GetStateData()
	err := stateData.Save()
	require.NoError(t, err)

	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := stateData.Height, stateData.Round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockHeader := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlockHeader)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)

	rs := cs1.GetRoundState()
	blockID := rs.BlockID()

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs3)
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs4)

	ensureNewBlockHeader(t, newBlockHeader, height, blockID.Hash)
	ensureNewRound(t, newRoundCh, height+1, round)

	prop, propBlock := decideProposal(ctx, t, cs1, vs2, height+1, 0)
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)

	err = cs1.SetProposalAndBlock(ctx, prop, propBlockParts, "some peer")
	require.NoError(t, err)
	ensureNewProposal(t, proposalCh, height+1, 0)

	rs = cs1.GetRoundState()
	assert.False(
		t,
		rs.TriggeredTimeoutPrecommit,
		"triggeredTimeoutPrecommit should be false at the beginning of each height")
}

//------------------------------------------------------------------------------------------
// CatchupSuite

//------------------------------------------------------------------------------------------
// HaltSuite

// 4 vals.
// we receive a final precommit after going into next round, but others might have gone to commit already!
func TestStateHalt1(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlock)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	// start round and wait for propose and prevote
	startTestRound(ctx, cs1, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := propBlock.BlockID(partSet)

	ensurePrevote(t, voteCh, height, round)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	validatePrecommit(ctx, t, cs1, round, round, vss[0], propBlock.Hash(), propBlock.Hash())

	// add precommits from the rest
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), types.BlockID{}, vs2) // didnt receive proposal
	signAddVotes(ctx, t, cs1, tmproto.PrecommitType, config.ChainID(), blockID, vs3)
	// we receive this later, but vs3 might receive it earlier and with ours will go to commit!
	precommit4 := signVote(ctx, t, vs4, tmproto.PrecommitType, config.ChainID(), blockID,
		stateData.state.Validators.QuorumType,
		stateData.state.Validators.QuorumHash,
	)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round, stateData.voteTimeout(round).Nanoseconds())

	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	/*Round2
	// we timeout and prevote
	// a polka happened but we didn't see it!
	*/

	// prevote for nil since we did not receive a proposal in this round.
	ensurePrevoteMatch(t, voteCh, height, round, rs.LockedBlock.Hash())

	// now we receive the precommit from the previous round
	addVotes(cs1, precommit4)

	// receiving that precommit should take us straight to commit
	ensureNewBlock(t, newBlockCh, height)

	ensureNewRound(t, newRoundCh, height+1, 0)
}

func TestStateOutputsBlockPartsStats(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// create dummy peer
	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)
	stateData := cs.GetStateData()

	// 1) new block part
	parts := types.NewPartSetFromData(tmrand.Bytes(100), 10)
	msg := &BlockPartMessage{
		Height: stateData.state.InitialHeight,
		Round:  0,
		Part:   parts.GetPart(0),
	}

	stateData.ProposalBlockParts = types.NewPartSetFromHeader(parts.Header())
	err = stateData.Save()
	require.NoError(t, err)
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: msg, PeerID: peerID, ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	statsMessage := <-cs.statsMsgQueue.ch
	require.Equal(t, msg, statsMessage.Msg, "")
	require.Equal(t, peerID, statsMessage.PeerID, "")

	stateData = cs.GetStateData()

	// sending the same part from different peer
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: msg, PeerID: "peer2", ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	// sending the part with the same height, but different round
	msg.Round = 1
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: msg, PeerID: peerID, ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	// sending the part from the smaller height
	msg.Height = 0
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: msg, PeerID: peerID, ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	// sending the part from the bigger height
	msg.Height = 3
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: msg, PeerID: peerID, ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	select {
	case <-cs.statsMsgQueue.ch:
		t.Errorf("should not output stats message after receiving the known block part!")
	case <-time.After(50 * time.Millisecond):
	}

}

func TestStateOutputVoteStats(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	// create dummy peer
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)

	stateData := cs.GetStateData()
	blockID := stateData.BlockID()

	vote := signVote(ctx, t, vss[1], tmproto.PrecommitType, config.ChainID(), blockID,
		stateData.state.Validators.QuorumType, stateData.state.Validators.QuorumHash,
	)

	voteMessage := &VoteMessage{vote}
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: voteMessage, PeerID: peerID, ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	statsMessage := <-cs.statsMsgQueue.ch
	require.Equal(t, voteMessage, statsMessage.Msg, "")
	require.Equal(t, peerID, statsMessage.PeerID, "")

	// sending the same part from different peer
	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: &VoteMessage{vote}, PeerID: "peer2", ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	// sending the vote for the bigger height
	incrementHeight(vss[1])
	vote = signVote(ctx, t, vss[1], tmproto.PrecommitType, config.ChainID(), blockID,
		stateData.state.Validators.QuorumType, stateData.state.Validators.QuorumHash,
	)

	err = cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{Msg: &VoteMessage{vote}, PeerID: peerID, ReceiveTime: tmtime.Now()})
	require.NoError(t, err)

	select {
	case <-cs.statsMsgQueue.ch:
		t.Errorf("should not output stats message after receiving the known vote or vote from bigger height")
	case <-time.After(50 * time.Millisecond):
	}

}

func TestSignSameVoteTwice(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	stateData := cs.GetStateData()

	randBytes := tmrand.Bytes(crypto.HashSize)
	stateID := types.RandStateID()
	vote := signVote(
		ctx,
		t,
		vss[1],
		tmproto.PrecommitType,
		config.ChainID(),
		types.BlockID{
			Hash:          randBytes,
			PartSetHeader: types.PartSetHeader{Total: 10, Hash: randBytes},
			StateID:       stateID.Hash(),
		},
		stateData.state.Validators.QuorumType,
		stateData.state.Validators.QuorumHash,
	)
	vote2 := signVote(
		ctx,
		t,
		vss[1],
		tmproto.PrecommitType,
		config.ChainID(),
		types.BlockID{
			Hash:          randBytes,
			PartSetHeader: types.PartSetHeader{Total: 10, Hash: randBytes},
			StateID:       stateID.Hash(),
		},
		stateData.state.Validators.QuorumType,
		stateData.state.Validators.QuorumHash,
	)

	require.Equal(t, vote, vote2)
}

// TestStateTimestamp_ProposalNotMatch tests that a validator does not prevote a
// proposed block if the timestamp in the block does not matche the timestamp in the
// corresponding proposal message.
func TestStateTimestamp_ProposalNotMatch(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	propBlock, err := cs1.CreateProposalBlock(ctx)
	require.NoError(t, err)
	round++
	incrementRound(vss[1:]...)

	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := propBlock.BlockID(propBlockParts)

	// Create a proposal with a timestamp that does not match the timestamp of the block.
	proposal := types.NewProposal(vs2.Height, 1, round, -1, blockID, propBlock.Header.Time.Add(time.Millisecond))
	p := proposal.ToProto()
	_, valSet := cs1.GetValidatorSet()
	_, err = vs2.SignProposal(ctx, config.ChainID(), valSet.QuorumType, valSet.QuorumHash, p)
	require.NoError(t, err)
	proposal.Signature = p.Signature
	require.NoError(t, cs1.SetProposalAndBlock(ctx, proposal, propBlockParts, "some peer"))

	startTestRound(ctx, cs1, height, round)
	ensureProposal(t, proposalCh, height, round, blockID)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// ensure that the validator prevotes nil.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], nil)

	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, -1, vss[0], nil, nil)
}

// TestStateTryAddCommitCallsProcessProposal ensures that CurrentRoundState is updated by calling Process Proposal
// before commit received from peer is verified.
//
// Proposer generates a proposal, creates a commit and sends it to otherNode. OtherNode correctly verifies the commit.
//
// This test ensures that a bug "2/3 committed an invalid block" when processing received commits will not reappear.
func TestStateTryAddCommitCallsProcessProposal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	css := makeConsensusState(
		ctx,
		t,
		config,
		2,
		t.Name(),
		newTickerFunc(),
	)
	privvals := []types.PrivValidator{}
	for _, c := range css {
		privvals = append(privvals, c.privValidator.PrivValidator)
	}
	proposer := css[0]
	otherNode := css[1]

	css0StateData := proposer.GetStateData()
	css1StateData := otherNode.GetStateData()

	block, err := sf.MakeBlock(css0StateData.state, 1, &types.Commit{}, kvstore.ProtocolVersion)
	require.NoError(t, err)
	require.NotZero(t, block.Version.App)
	block.CoreChainLockedHeight = 1

	commit, err := factory.MakeCommit(
		ctx,
		block.BlockID(nil),
		block.Height,
		0,
		css0StateData.Votes.Precommits(0),
		css0StateData.Validators,
		privvals,
	)
	require.NoError(t, err)

	proposal := types.NewProposal(
		block.Height,
		block.CoreChainLockedHeight,
		0,
		-1,
		commit.BlockID,
		block.Time)

	parts, err := block.MakePartSet(999999999)
	require.NoError(t, err)

	peerID := css0StateData.Validators.Proposer().NodeAddress.NodeID
	css1StateData.Proposal = proposal
	css1StateData.ProposalBlock = block
	css1StateData.ProposalBlockParts = parts
	css1StateData.updateRoundStep(commit.Round, cstypes.RoundStepPrevote)

	ctx = msgInfoWithCtx(ctx, msgInfo{
		Msg:         &CommitMessage{commit},
		PeerID:      peerID,
		ReceiveTime: time.Time{},
	})

	ctx = dash.ContextWithProTxHash(ctx, otherNode.privValidator.ProTxHash)

	// This is where error "2/3 committed an invalid block" occurred before
	err = otherNode.ctrl.Dispatch(ctx, &TryAddCommitEvent{Commit: commit, PeerID: peerID}, &css1StateData)
	assert.Equal(t, int64(2), css1StateData.Height)
	assert.NoError(t, err)
}

// TestStateTryAddCommitPanicsOnClientError ensures that
// given ABCI client that errors on ProcessProposal,
// when new block is about to be processed,
// then the TryAddCommitEvent causes a panic.
func TestStateTryAddCommitPanicsOnClientError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config := configSetup(t)

	// setup some node and commit
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	logger := consensusLogger(t)

	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)

	// Create a panicking app
	app := clientmocks.NewClient(t)
	app.On("ProcessProposal", mock.Anything, mock.Anything).
		Return(&abci.ResponseProcessProposal{}, abciclient.ErrClientStopped).
		Once()

	// create a new consensus state
	proTxHash, err := privVals[0].GetProTxHash(ctx)
	require.NoError(t, err)
	ctx = dash.ContextWithProTxHash(ctx, proTxHash)
	consensusState := newStateWithConfig(ctx, t, logger, config, state, privVals[0], app)

	stateData := consensusState.GetStateData()

	// create proposal and a block to be processed
	block, err := sf.MakeBlock(state, 1, &types.Commit{}, kvstore.ProtocolVersion)
	require.NoError(t, err)
	require.NotZero(t, block.Version.App)
	block.CoreChainLockedHeight = 1

	commit, err := factory.MakeCommit(
		ctx,
		block.BlockID(nil),
		block.Height,
		0,
		stateData.Votes.Precommits(0),
		state.Validators,
		privVals,
	)
	require.NoError(t, err)

	proposal := types.NewProposal(
		block.Height,
		block.CoreChainLockedHeight,
		0,
		-1,
		commit.BlockID,
		block.Time)

	parts, err := block.MakePartSet(999999999)
	require.NoError(t, err)

	// emulate that the node has received proposal and block
	peerID := stateData.Validators.Proposer().NodeAddress.NodeID
	stateData.Proposal = proposal
	stateData.ProposalBlock = block
	stateData.ProposalBlockParts = parts
	stateData.updateRoundStep(commit.Round, cstypes.RoundStepPrevote)

	// invoke the TryAddCommitEvent to see if it will panic
	ctx = msgInfoWithCtx(ctx, msgInfo{
		Msg:         &CommitMessage{commit},
		PeerID:      peerID,
		ReceiveTime: time.Time{},
	})
	assert.PanicsWithError(t,
		"ABCI client stopped, Tenderdash needs to be restarted: process proposal: ProcessProposal abci method: client has stopped",
		func() {
			_ = consensusState.ctrl.Dispatch(ctx, &TryAddCommitEvent{Commit: commit, PeerID: peerID}, &stateData)
		})
}

// TestStateTimestamp_ProposalMatch tests that a validator prevotes a
// proposed block if the timestamp in the block matches the timestamp in the
// corresponding proposal message.
func TestStateTimestamp_ProposalMatch(t *testing.T) {
	config := configSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	stateData := cs1.GetStateData()
	height, round := stateData.Height, stateData.Round
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	proTxHash, err := cs1.privValidator.GetProTxHash(ctx)
	require.NoError(t, err)
	voteCh := subscribeToVoter(ctx, t, cs1, proTxHash)

	propBlock, err := cs1.CreateProposalBlock(ctx)
	require.NoError(t, err)
	round++
	incrementRound(vss[1:]...)

	propBlock.ProposerProTxHash, err = vs2.GetProTxHash(ctx)
	require.NoError(t, err)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := propBlock.BlockID(propBlockParts)

	// Create a proposal with a timestamp that matches the timestamp of the block.
	proposal := types.NewProposal(vs2.Height, 1, round, -1, blockID, propBlock.Header.Time)
	p := proposal.ToProto()
	_, valSet := cs1.GetValidatorSet()
	_, err = vs2.SignProposal(ctx, config.ChainID(), valSet.QuorumType, valSet.QuorumHash, p)
	require.NoError(t, err)
	proposal.Signature = p.Signature
	require.NoError(t, cs1.SetProposalAndBlock(ctx, proposal, propBlockParts, "some peer"))

	startTestRound(ctx, cs1, height, round)
	ensureProposal(t, proposalCh, height, round, blockID)

	signAddVotes(ctx, t, cs1, tmproto.PrevoteType, config.ChainID(), blockID, vs2, vs3, vs4)

	// ensure that the validator prevotes the block.
	ensurePrevote(t, voteCh, height, round)
	validatePrevote(ctx, t, cs1, round, vss[0], propBlock.Hash())

	ensurePrecommit(t, voteCh, height, round)
	validatePrecommit(ctx, t, cs1, round, 1, vss[0], propBlock.Hash(), propBlock.Hash())
}

// subscribe subscribes test client to the given query and returns a channel with cap = 1.
func subscribe(
	ctx context.Context,
	t *testing.T,
	eventBus *eventbus.EventBus,
	q *tmquery.Query,
) <-chan tmpubsub.Message {
	t.Helper()
	sub, err := eventBus.SubscribeWithArgs(ctx, tmpubsub.SubscribeArgs{
		ClientID: testSubscriber,
		Query:    q,
	})
	require.NoErrorf(t, err, "Failed to subscribe %q to %v: %v", testSubscriber, q, err)
	ch := make(chan tmpubsub.Message)
	go func() {
		for {
			next, err := sub.Next(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				t.Errorf("Subscription for %v unexpectedly terminated: %v", q, err)
				return
			}
			select {
			case ch <- next:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func signAddPrecommitsWithExtension(ctx context.Context,
	t *testing.T,
	cs *State,
	chainID string,
	blockID types.BlockID,
	extensions types.VoteExtensions,
	vss ...*validatorStub) {
	_, valSet := cs.GetValidatorSet()
	votes := make([]*types.Vote, 0, len(vss))

	for _, vs := range vss {
		v, err := vs.signVote(ctx, tmproto.PrecommitType, chainID, blockID, valSet.QuorumType,
			valSet.QuorumHash, extensions.Copy())
		require.NoError(t, err, "failed to sign vote")
		vs.lastVote = v
		votes = append(votes, v)

		protx, _ := vs.GetProTxHash(ctx)
		q, _ := vs.GetPubKey(ctx, valSet.QuorumHash)
		t.Logf("signAddPrecommitsWithExtension: pubkey: %X, sigs %X, val protxhash(%d): %X\n", q.Bytes(), v.VoteExtensions.GetSignatures(), vs.Index, protx)
	}
	addVotes(cs, votes...)
}

// mockProposerApplicationCalls configures mock Application `m` to support calls executed for each round on the proposer.
// If `final` is true, we assume correct votes are generated, so vote extensions shall be processed and block finalized.
func mockProposerApplicationCalls(t *testing.T, m *abcimocks.Application, round int32, final bool) {
	t.Helper()

	roundMatcher := mock.MatchedBy(func(data interface{}) bool {
		t.Helper()
		value := reflect.Indirect(reflect.ValueOf(data))
		roundField := value.FieldByName("Round")
		reqRound := roundField.Int()
		return int64(round) == reqRound
	})

	m.On("PrepareProposal", mock.Anything, roundMatcher).Return(&abci.ResponsePrepareProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize), AppVersion: 1,
	}, nil).Once()

	m.On("ProcessProposal", mock.Anything, roundMatcher).Return(&abci.ResponseProcessProposal{
		AppHash: make([]byte, crypto.DefaultAppHashSize),
		Status:  abci.ResponseProcessProposal_ACCEPT,
	}, nil).Once()

	if final {
		m.On("ExtendVote", mock.Anything, roundMatcher).
			Return(&abci.ResponseExtendVote{}, nil).Once()

		m.On("VerifyVoteExtension", mock.Anything, roundMatcher).
			Return(&abci.ResponseVerifyVoteExtension{
				Status: abci.ResponseVerifyVoteExtension_ACCEPT,
			}, nil).Times(3) // two peer precommits and the complete quorum commit

		m.On("FinalizeBlock", mock.Anything, roundMatcher).
			Return(&abci.ResponseFinalizeBlock{}, nil).
			Once()
	}
}
func TestStateWaitDrainsReceiveRoutine(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs, _ := makeState(ctx, t, makeStateArgs{config: configSetup(t)})
	entered, release := make(chan struct{}), make(chan struct{})
	notified := false
	cs.stopFn = func(*State) bool {
		if !notified {
			close(entered)
			notified = true
		}
		<-release
		return false
	}
	require.NoError(t, cs.Start(ctx))
	<-entered
	cs.Stop()

	waited := make(chan struct{})
	go func() {
		cs.Wait()
		close(waited)
	}()
	select {
	case <-waited:
		t.Error("Wait returned before the consensus receive routine finished")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatal("Wait did not return after the receive routine finished")
	}
}

func TestDirectReceiveRoutineDrainsQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs, _ := makeState(ctx, t, makeStateArgs{})
	cs.receiveRoutine(ctx, func(*State) bool { return true })
	select {
	case _, ok := <-cs.msgInfoQueue.read():
		require.False(t, ok)
	default:
		t.Fatal("receiveRoutine returned before queue was closed")
	}
	require.NoError(t, ctx.Err())
}
