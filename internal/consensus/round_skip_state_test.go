package consensus

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	tmpubsub "github.com/dashpay/tenderdash/internal/pubsub"
	sf "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// signRoundSkipVote returns vs's vote to skip round at height, as a peer would
// send it.
func signRoundSkipVote(
	ctx context.Context,
	t *testing.T,
	cs *State,
	vs *validatorStub,
	height int64,
	round int32,
) *types.RoundSkipVote {
	t.Helper()
	stateData := cs.GetStateData()
	proTxHash, err := vs.GetProTxHash(ctx)
	require.NoError(t, err)
	pb := &tmproto.RoundSkipVote{
		Height:             height,
		Round:              round,
		ValidatorProTxHash: proTxHash,
		ValidatorIndex:     vs.Index,
	}
	require.NoError(t, vs.SignRoundSkipVote(ctx, stateData.state.ChainID,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash, pb))
	vote, err := types.RoundSkipVoteFromProto(pb)
	require.NoError(t, err)
	return vote
}

// deliverRoundSkipVote does with a peer's skip vote what the reactor does: it
// queues the vote for the consensus goroutine, which counts it and applies the
// certificate the vote completes.
func deliverRoundSkipVote(ctx context.Context, t *testing.T, cs *State, vote *types.RoundSkipVote) {
	t.Helper()
	wanted, err := cs.roundSkips.wanted(vote)
	require.NoError(t, err)
	require.True(t, wanted)
	require.NoError(t, cs.sendMessage(ctx, &RoundSkipVoteMessage{Vote: vote}, "peer"))
}

// roundSkipTest is a four-validator CONSENSUS_VERSION_2 consensus state whose
// first validator is this node; the other three are stubs that send nothing
// unless the test does.
type roundSkipTest struct {
	cs           *State
	vss          []*validatorStub
	chainID      string
	newRoundCh   <-chan tmpubsub.Message
	proposalCh   <-chan tmpubsub.Message
	ownSkipVotes chan *types.RoundSkipVote
	heartbeats   chan *types.ProposerHeartbeat
	silences     *syncCounter
}

// newRoundSkipTest builds the state and commits height 1, which this node
// proposes, so the test starts with the node waiting at height 2, where the
// proposers of rounds 0, 1 and 2 are stubs 1, 2 and 3 and round 3 is the
// node's. wrap, if set, wraps the node's signer.
func newRoundSkipTest(
	ctx context.Context,
	t *testing.T,
	name string,
	wrap func(types.PrivValidator) types.PrivValidator,
) *roundSkipTest {
	t.Helper()
	baseConfig := configSetup(t)
	config, err := ResetConfig(t, name)
	require.NoError(t, err)
	config.Consensus.CreateEmptyBlocks = false

	params := factory.ConsensusParams(func(c *types.ConsensusParams) {
		c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		c.Timeout.Vote = 50 * time.Millisecond
		c.Timeout.VoteDelta = 5 * time.Millisecond
		c.Timeout.ProposerHeartbeat = 50 * time.Millisecond
		c.Timeout.ProposerSilence = 300 * time.Millisecond
	})
	state, privVals := makeGenesisState(ctx, t, baseConfig, genesisStateArgs{
		Validators: 4,
		Params:     params,
	})
	pv := privVals[0]
	if wrap != nil {
		pv = wrap(pv)
	}
	cs := newStateWithConfig(ctx, t, log.NewNopLogger(), config, state, pv, NewCounterApplication())
	test := &roundSkipTest{
		cs:           cs,
		vss:          make([]*validatorStub, len(privVals)),
		chainID:      config.ChainID(),
		newRoundCh:   subscribe(ctx, t, cs.eventBus, types.EventQueryNewRound),
		proposalCh:   subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal),
		ownSkipVotes: make(chan *types.RoundSkipVote, 10),
		heartbeats:   make(chan *types.ProposerHeartbeat, 1000),
		silences:     &syncCounter{},
	}
	cs.metrics.ProposerSilences = test.silences
	for i, privVal := range privVals {
		test.vss[i] = newValidatorStub(privVal, int32(i), state.InitialHeight)
	}
	cs.emitter.AddListener(roundSkipVoteEventName, func(data eventemitter.EventData) error {
		test.ownSkipVotes <- data.(*types.RoundSkipVote)
		return nil
	})
	cs.emitter.AddListener(proposerHeartbeatEventName, func(data eventemitter.EventData) error {
		test.heartbeats <- data.(*types.ProposerHeartbeat)
		return nil
	})

	startTestRound(ctx, cs, 1, 0)
	ensureNewRound(t, test.newRoundCh, 1, 0)
	ensureNewProposal(t, test.proposalCh, 1, 0)
	rs := cs.GetRoundState()
	signAddVotes(ctx, t, cs, tmproto.PrecommitType, test.chainID, rs.BlockID(), test.vss[1:]...)
	ensureNewRound(t, test.newRoundCh, 2, 0)
	return test
}

// ownSkipVote waits for the skip vote this node casts for round.
func (test *roundSkipTest) ownSkipVote(t *testing.T, round int32) *types.RoundSkipVote {
	t.Helper()
	select {
	case vote := <-test.ownSkipVotes:
		require.Equal(t, int64(2), vote.Height)
		require.Equal(t, round, vote.Round)
		return vote
	case <-time.After(5 * time.Second):
		t.Fatalf("no skip vote for silent round %d", round)
		return nil
	}
}

// completeSkip has the stubs other than silent vote to skip round, which
// completes the certificate together with this node's vote.
func (test *roundSkipTest) completeSkip(ctx context.Context, t *testing.T, round int32, silent int) {
	t.Helper()
	for i := 1; i < len(test.vss); i++ {
		if i != silent {
			deliverRoundSkipVote(ctx, t, test.cs, signRoundSkipVote(ctx, t, test.cs, test.vss[i], 2, round))
		}
	}
	ensureNewRound(t, test.newRoundCh, 2, round+1)
}

func TestStateRoundSkip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_test", nil)

	// Height 2: the proposers of rounds 0, 1 and 2 are stubs, which send no
	// heartbeats. In each round this node votes to skip, two validators other
	// than the silent proposer join it, and the certificate moves it on.
	for round, silent := range []int{1, 2, 3} {
		round := int32(round)
		test.ownSkipVote(t, round)
		test.completeSkip(ctx, t, round, silent)

		stateData := test.cs.GetStateData()
		require.NotNil(t, stateData.RoundSkip)
		assert.Equal(t, round, stateData.RoundSkip.Round)
	}

	// Round 3 is this node's. It keeps waiting, now as the proposer, and
	// announces itself; no block is made before there is something to propose.
	deadline := time.After(5 * time.Second)
	for heard := false; !heard; {
		select {
		case hb := <-test.heartbeats:
			heard = hb.Height == 2 && hb.Round == 3
		case <-deadline:
			t.Fatal("no heartbeat from the proposer of round 3")
		}
	}
	stateData := test.cs.GetStateData()
	assert.Equal(t, int32(3), stateData.Round)
	assert.Equal(t, cstypes.RoundStepNewRound, stateData.Step)
	ensureNoNewEventOnChannel(t, test.proposalCh)

	checkTxsRange(ctx, t, test.cs, 0, 1)
	ensureNewProposal(t, test.proposalCh, 2, 3)
}

func TestStateRoundSkipVoteRequiresReadyValidatorSet(t *testing.T) {
	t.Run("ready validator votes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cs, _ := newWaitingRoundSkipState(ctx, t)
		stateData := cs.GetStateData()
		require.True(t, stateData.Validators.HasPublicKeys)

		started, votes := handleTestProposerSilence(ctx, t, cs, &stateData)
		require.True(t, started)
		require.Len(t, votes, 1)
		assert.Equal(t, stateData.Height, votes[0].Height)
		assert.Equal(t, stateData.Round, votes[0].Round)
		assert.Equal(t, cs.privValidator.ProTxHash, votes[0].ValidatorProTxHash)
		_, local := stateData.Validators.GetByProTxHash(cs.privValidator.ProTxHash)
		assert.NoError(t, votes[0].Verify(stateData.state.ChainID, stateData.Validators.QuorumType,
			stateData.Validators.QuorumHash, local.PubKey))
	})

	t.Run("unready validator waits for peers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cs, privVals := newWaitingRoundSkipState(ctx, t)
		ctx = dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash)
		stateData := cs.GetStateData()
		height, round, vals := stateData.Height, stateData.Round, stateData.Validators
		chainID := stateData.state.ChainID
		proposer := stateData.ProposerSelector.MustGetProposer(height, round)
		proposerIndex, _ := vals.GetByProTxHash(proposer.ProTxHash)
		localIndex, _ := vals.GetByProTxHash(cs.privValidator.ProTxHash)

		block, err := sf.MakeBlock(stateData.state, height, stateData.LastCommit, kvstore.ProtocolVersion)
		require.NoError(t, err)
		block.CoreChainLockedHeight = stateData.state.LastCoreChainLockedBlockHeight
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		proposal := makeProposal(height, round, -1, block, parts)
		pb := proposal.ToProto()
		_, err = privVals[proposerIndex].SignProposal(ctx, chainID, vals.QuorumType, vals.QuorumHash, pb)
		require.NoError(t, err)
		proposal.Signature = pb.Signature
		require.True(t, proposer.PubKey.VerifySignatureDigest(
			types.ProposalBlockSignID(chainID, pb, vals.QuorumType, vals.QuorumHash), proposal.Signature))

		// Keep the proposer's correct share while another member's share is missing.
		readyVals := vals.Copy()
		vals.HasPublicKeys = false
		vals.Validators[localIndex].PubKey = nil
		require.NoError(t, vals.ValidateBasic())
		require.Error(t, vals.ValidatePublicKeys())
		require.Nil(t, stateData.Commit)
		require.NoError(t, cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{
			Msg: &ProposalMessage{Proposal: proposal}, PeerID: "proposer", ReceiveTime: tmtime.Now(),
		}))
		require.Nil(t, stateData.Proposal, "the unready set needs a matching commit")
		require.True(t, waitingRound(&stateData), "the rejected proposal leaves the node waiting")

		started, ownVotes := handleTestProposerSilence(ctx, t, cs, &stateData)
		assert.False(t, started, "an unready validator must not start signing a skip vote")
		assert.Empty(t, ownVotes, "an unready validator must not broadcast its own skip vote")

		var peerVotes []*types.RoundSkipVote
		for i, pv := range privVals {
			index := int32(i)
			if index != localIndex && index != proposerIndex {
				peerVotes = append(peerVotes, signRoundSkipVote(ctx, t, cs,
					newValidatorStub(pv, index, height), height, round))
			}
		}
		peerVote := peerVotes[0]
		require.NoError(t, cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{
			Msg: &RoundSkipVoteMessage{Vote: peerVote}, PeerID: "peer", ReceiveTime: tmtime.Now(),
		}))
		assert.Same(t, peerVote, cs.roundSkips.voteOf(height, round, peerVote.ValidatorProTxHash))

		cert, err := types.RecoverRoundSkipCertificate(chainID, readyVals, peerVotes)
		require.NoError(t, err)
		require.NoError(t, cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{
			Msg: &RoundSkipCertificateMessage{Certificate: cert}, PeerID: "peer", ReceiveTime: tmtime.Now(),
		}))
		assert.Same(t, cert, stateData.RoundSkip)
		assert.Equal(t, height, stateData.Height)
		assert.Equal(t, round+1, stateData.Round)
	})
}

// newWaitingRoundSkipState applies the first commit and lets the controller
// enter the next round. The test drives consensus inputs synchronously.
func newWaitingRoundSkipState(ctx context.Context, t *testing.T) (*State, []types.PrivValidator) {
	t.Helper()
	params := factory.ConsensusParams(func(c *types.ConsensusParams) {
		c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		c.Timeout.ProposerHeartbeat = 50 * time.Millisecond
		c.Timeout.ProposerSilence = 300 * time.Millisecond
	})
	css := makeConsensusStateWithParams(ctx, t, 7, "round_skip_readiness", newTickerFunc(), params,
		func(cfg *config.Config) { cfg.Consensus.CreateEmptyBlocks = false })
	n := commitFixtureFromStates(ctx, t, css, types.BlockPartSizeBytes, 0)
	cs := css[0]
	t.Cleanup(cs.liveness.stop)
	ctx = dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash)
	stateData := cs.GetStateData()
	stateData.ProposalBlock = n.block
	stateData.ProposalBlockParts = n.parts
	require.NoError(t, cs.msgDispatcher.dispatch(ctx, &stateData, msgInfo{
		Msg: &CommitMessage{Commit: n.commit}, PeerID: "peer", ReceiveTime: tmtime.Now(),
	}))
	require.NoError(t, stateData.Save())
	require.Equal(t, n.block.Height+1, stateData.Height)
	require.True(t, waitingRound(&stateData))
	require.True(t, stateData.isValidator(cs.privValidator.ProTxHash))
	require.False(t, stateData.isProposer(cs.privValidator.ProTxHash))
	return cs, n.privVals
}

func handleTestProposerSilence(
	ctx context.Context, t *testing.T, cs *State, stateData *StateData,
) (bool, []*types.RoundSkipVote) {
	t.Helper()
	var votes []*types.RoundSkipVote
	cs.emitter.AddListener(roundSkipVoteEventName, func(data eventemitter.EventData) error {
		votes = append(votes, data.(*types.RoundSkipVote))
		return nil
	})
	require.NoError(t, stateData.Save())
	cs.followLiveness(ctx)
	select {
	case silence := <-cs.liveness.silent():
		require.True(t, cs.liveness.current(silence))
		cs.handleProposerSilence(ctx, stateData, silence)
	case <-time.After(5 * time.Second):
		t.Fatal("no proposer-silence report for the waiting round")
	}

	// The handler marks the signer busy before launching it. Its result is
	// then handled synchronously so a missing broadcast cannot be a race.
	started := cs.roundSkipSigner.busy.Load()
	if started {
		select {
		case signed := <-cs.roundSkipSigner.signed():
			require.NoError(t, signed.err)
			cs.handleSignedRoundSkipVote(ctx, stateData, signed)
		case <-time.After(5 * time.Second):
			t.Fatal("no result from the round skip signer")
		}
	}
	return started, votes
}

// The mempool reports transactions once per height. A validator that heard the
// report in a round, and is then moved on by that round's certificate, has no
// report left to end a wait in the next round, so the next round must not wait.
func TestStateRoundSkipAfterTxsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_txs_reported_test", nil)

	// Round 0: its proposer is silent and this node votes to skip it.
	test.ownSkipVote(t, 0)
	// A transaction arrives before the certificate does: the node hears the
	// height's one report and steps into the propose step of round 0.
	checkTxsRange(ctx, t, test.cs, 0, 1)
	require.Eventually(t, func() bool {
		stateData := test.cs.GetStateData()
		return stateData.Round == 0 && stateData.Step >= cstypes.RoundStepPropose
	}, 3*time.Second, 10*time.Millisecond, "the node did not act on the transaction")

	// The certificate moves it to round 1, which must not wait for a report
	// that has already come.
	test.completeSkip(ctx, t, 0, 1)
	require.Eventually(t, func() bool {
		stateData := test.cs.GetStateData()
		return stateData.Round == 1 && stateData.Step >= cstypes.RoundStepPropose
	}, 3*time.Second, 10*time.Millisecond, "round 1 waits for transactions the mempool already reported")
}

// Skip votes do not stop validators from voting, so a late proposal can win a
// polka in the round they skip, before or after the certificate for that round
// reaches a node. A node that has the polka but none of the block's parts has
// no valid block, and the certificate drops the download. The next round must
// not wait for transactions, whether the polka was recorded before it began or
// while it waits: they may exist only in the proposed block, and a waiting
// proposer would keep announcing itself with nothing to propose.
func TestStateRoundSkipAfterAPolkaWithoutItsBlock(t *testing.T) {
	for _, certificateFirst := range []bool{false, true} {
		name := "polka first"
		if certificateFirst {
			name = "certificate first"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			test := newRoundSkipTest(ctx, t, "consensus_round_skip_after_polka_test", nil)

			// Round 0: its proposer is silent and this node votes to skip it.
			test.ownSkipVote(t, 0)
			if certificateFirst {
				test.completeSkip(ctx, t, 0, 1)
				require.Equal(t, cstypes.RoundStepNewRound, test.cs.GetStateData().Step, "round 1 waits")
			}
			// The proposal of round 0 comes late, and the other three validators
			// prevote its block. This node hears their prevotes, but none of the
			// block's parts, and no transaction reaches its mempool.
			blockID := factory.MakeBlockID()
			for _, vs := range test.vss[1:] {
				vs.Height, vs.Round = 2, 0
			}
			signAddVotes(ctx, t, test.cs, tmproto.PrevoteType, test.chainID, blockID, test.vss[1:]...)
			require.Eventually(t, func() bool {
				polRound, polBlockID := test.cs.GetStateData().Votes.POLInfo()
				return polRound == 0 && polBlockID.Equals(blockID)
			}, 3*time.Second, 10*time.Millisecond, "the polka was not recorded")
			require.Equal(t, int32(-1), test.cs.GetStateData().ValidRound,
				"the block is not complete, so it is not valid yet")
			if !certificateFirst {
				test.completeSkip(ctx, t, 0, 1)
			}

			require.Eventually(t, func() bool {
				stateData := test.cs.GetStateData()
				return stateData.Round == 1 && stateData.Step >= cstypes.RoundStepPropose
			}, 3*time.Second, 10*time.Millisecond, "round 1 waits for transactions though round 0 has a polka")
		})
	}
}

// A proposer can send its proposal and withhold the block's parts. The
// proposal stops the silence watch, so a node waiting for transactions takes
// it as the end of the wait and enters the propose step, whose timeout moves
// the round on: with no transaction in its mempool, nothing else would.
func TestStateWaitingRoundTakesAProposalWithoutItsBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_bare_proposal_test", nil)

	// Round 0 is skipped, and round 1, whose proposer is stub 2, waits.
	test.ownSkipVote(t, 0)
	test.completeSkip(ctx, t, 0, 1)
	stateData := test.cs.GetStateData()
	require.Equal(t, cstypes.RoundStepNewRound, stateData.Step)

	// Stub 2 sends a signed proposal for round 1, and none of its block's parts.
	proposal := types.NewProposal(2, stateData.state.LastCoreChainLockedBlockHeight, 1, -1,
		factory.MakeBlockID(), tmtime.Now())
	pb := proposal.ToProto()
	_, err := test.vss[2].SignProposal(ctx, test.chainID,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash, pb)
	require.NoError(t, err)
	proposal.Signature = pb.Signature
	require.NoError(t, test.cs.sendMessage(ctx, &ProposalMessage{Proposal: proposal}, "peer"))

	// The propose timeout runs out with the block incomplete, and the node
	// prevotes.
	require.Eventually(t, func() bool {
		stateData := test.cs.GetStateData()
		return stateData.Round == 1 && stateData.Proposal != nil && stateData.Step >= cstypes.RoundStepPrevote
	}, 3*time.Second, 10*time.Millisecond, "the proposal ended the silence watch with no timeout running")
}

// Whether a node waits after a round skip depends on what it has seen, and a
// validator that saw a lock, a polka or a transaction report goes on to vote
// in the round by itself. Its prevote ends the wait of the others, whether it
// reaches them while they wait or before the certificate moves them into the
// round. Round 0 keeps waiting: a validator with transactions prevotes there
// too, and the mempool hands the transactions on.
func TestStateRoundAfterASkipFollowsAValidatorThatPrevotes(t *testing.T) {
	inRound := func(t *testing.T, test *roundSkipTest, round int32) {
		t.Helper()
		require.Eventually(t, func() bool {
			stateData := test.cs.GetStateData()
			return stateData.Round == round && stateData.Step >= cstypes.RoundStepPropose
		}, 3*time.Second, 10*time.Millisecond, "round %d waits for transactions after a validator prevoted in it", round)
	}

	t.Run("prevote while the round waits", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		test := newRoundSkipTest(ctx, t, "consensus_round_skip_prevote_wakes_test", nil)

		// Round 0 is skipped, and round 1, whose proposer is stub 2, waits.
		test.ownSkipVote(t, 0)
		test.completeSkip(ctx, t, 0, 1)
		require.Equal(t, cstypes.RoundStepNewRound, test.cs.GetStateData().Step, "round 1 waits")

		// Stub 3 could not wait in round 1, and prevotes nil there.
		test.vss[3].Height, test.vss[3].Round = 2, 1
		signAddVotes(ctx, t, test.cs, tmproto.PrevoteType, test.chainID, types.BlockID{}, test.vss[3])
		inRound(t, test, 1)
	})

	t.Run("prevote before the round began", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		test := newRoundSkipTest(ctx, t, "consensus_round_skip_early_prevote_test", nil)

		// Stub 3 enters round 1 first, and its prevote there arrives while
		// this node still waits in round 0.
		test.ownSkipVote(t, 0)
		test.vss[3].Height, test.vss[3].Round = 2, 1
		signAddVotes(ctx, t, test.cs, tmproto.PrevoteType, test.chainID, types.BlockID{}, test.vss[3])
		require.Eventually(t, func() bool {
			return !test.cs.GetStateData().Votes.Prevotes(1).BitArray().IsEmpty()
		}, 3*time.Second, 10*time.Millisecond, "the prevote was not recorded")
		require.Equal(t, cstypes.RoundStepNewRound, test.cs.GetStateData().Step, "round 0 still waits")

		test.completeSkip(ctx, t, 0, 1)
		inRound(t, test, 1)
	})

	t.Run("round 0 waits on", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		test := newRoundSkipTest(ctx, t, "consensus_round_zero_prevote_test", nil)

		test.vss[3].Height, test.vss[3].Round = 2, 0
		signAddVotes(ctx, t, test.cs, tmproto.PrevoteType, test.chainID, types.BlockID{}, test.vss[3])
		require.Eventually(t, func() bool {
			return !test.cs.GetStateData().Votes.Prevotes(0).BitArray().IsEmpty()
		}, 3*time.Second, 10*time.Millisecond, "the prevote was not recorded")
		// The node goes on watching the proposer, and votes to skip it.
		test.ownSkipVote(t, 0)
		stateData := test.cs.GetStateData()
		assert.Equal(t, int32(0), stateData.Round)
		assert.Equal(t, cstypes.RoundStepNewRound, stateData.Step, "round 0 waits for transactions")
	})
}

// A node takes a proposal for round 0 while it waits out the start of a
// height, as it does once it has started, or switched to consensus from block
// sync. Round 0 must not then wait for transactions: the proposal keeps the
// silence watch off, so a proposer that withheld the block's parts would hold
// the round with no timeout running.
func TestStateRoundZeroTakesAProposalFromBeforeItBegan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newRoundSkipTest(ctx, t, "consensus_round_zero_early_proposal_test", nil)

	// The node starts again with height 1 committed, and finds height 2
	// waiting to begin round 0. It is not run: the test drives it.
	config, err := ResetConfig(t, "consensus_round_zero_early_proposal_restart_test")
	require.NoError(t, err)
	config.Consensus.CreateEmptyBlocks = false
	node := newStateWithConfigAndBlockStore(ctx, t, log.NewNopLogger(), config, test.cs.GetStateData().state,
		test.cs.privValidator.PrivValidator, NewCounterApplication(), test.cs.blockStore)
	ctx = dash.ContextWithProTxHash(ctx, node.privValidator.ProTxHash)
	stateData := node.GetStateData()
	require.Equal(t, int64(2), stateData.Height)
	require.Equal(t, cstypes.RoundStepNewHeight, stateData.Step)

	// Stub 1, the proposer of round 0, sends its signed proposal, and none of
	// the block's parts. No transaction reaches the node's mempool.
	proposal := types.NewProposal(2, stateData.state.LastCoreChainLockedBlockHeight, 0, -1,
		factory.MakeBlockID(), tmtime.Now())
	pb := proposal.ToProto()
	_, err = test.vss[1].SignProposal(ctx, test.chainID,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash, pb)
	require.NoError(t, err)
	proposal.Signature = pb.Signature
	require.NoError(t, node.msgDispatcher.dispatch(ctx, &stateData,
		msgInfo{Msg: &ProposalMessage{Proposal: proposal}, PeerID: "peer"}))
	require.NotNil(t, stateData.Proposal, "the proposal was not taken")
	require.Equal(t, cstypes.RoundStepNewHeight, stateData.Step)

	require.NoError(t, node.ctrl.Dispatch(ctx, &EnterNewRoundEvent{Height: 2}, &stateData))
	require.Equal(t, cstypes.RoundStepPropose, stateData.Step,
		"round 0 waits for transactions with its proposal in hand")

	// The propose timeout runs out with the block incomplete, and the node
	// prevotes.
	node.handleTimeout(ctx, timeoutInfo{Height: 2, Round: 0, Step: cstypes.RoundStepPropose}, &stateData)
	assert.Equal(t, cstypes.RoundStepPrevote, stateData.Step)
}

// A proposer that sends one more heartbeat after this validator voted to skip
// it, and then goes silent again, gets the same vote again: broadcast, not
// signed a second time.
func TestStateRoundSkipVoteNotSignedTwice(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signer := &countingSkipVoteSigner{}
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_vote_once_test", func(pv types.PrivValidator) types.PrivValidator {
		signer.PrivValidator = pv
		return signer
	})

	first := test.ownSkipVote(t, 0)

	// The silent proposer of round 0, stub 1, sends one heartbeat.
	stateData := test.cs.GetStateData()
	proposer := test.vss[1]
	proTxHash, err := proposer.GetProTxHash(ctx)
	require.NoError(t, err)
	pb := &tmproto.ProposerHeartbeat{
		Height:            2,
		Round:             0,
		Sequence:          1,
		ProposerProTxHash: proTxHash,
		Timestamp:         tmtime.Now(),
	}
	require.NoError(t, proposer.SignProposerHeartbeat(ctx, stateData.state.ChainID,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash, pb))
	hb, err := types.ProposerHeartbeatFromProto(pb)
	require.NoError(t, err)
	relay, err := test.cs.liveness.heard(hb)
	require.NoError(t, err)
	require.True(t, relay)

	again := test.ownSkipVote(t, 0)
	assert.Same(t, first, again, "the vote cast before is broadcast again")
	assert.Equal(t, int32(1), signer.skipVotes.Load(), "the vote is not signed twice")
}

// A broadcast skip vote can be lost on its way to peers, so while the round
// stays silent the vote goes out again every silence timeout: the same vote,
// not signed again.
func TestStateRoundSkipVoteSentAgainWhileSilent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signer := &countingSkipVoteSigner{}
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_vote_resent_test", func(pv types.PrivValidator) types.PrivValidator {
		signer.PrivValidator = pv
		return signer
	})

	first := test.ownSkipVote(t, 0)
	for i := 0; i < 2; i++ {
		again := test.ownSkipVote(t, 0)
		assert.Same(t, first, again, "resend %d", i+1)
	}
	assert.Equal(t, int32(1), signer.skipVotes.Load(), "the vote is not signed again")

	// The certificate moves the node on, and ends the resending with the
	// round.
	test.completeSkip(ctx, t, 0, 1)
	vote := test.ownSkipVote(t, 1)
	assert.Equal(t, int32(1), vote.Round)
}

// A peer's heartbeats and skip votes reach the consensus goroutine through the
// peer scheduler, and each that is news goes back to the reactor to be relayed,
// naming the peer it came from.
func TestStateLivenessMessagesFromPeers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newRoundSkipTest(ctx, t, "consensus_liveness_from_peers_test", nil)
	relays := make(chan livenessRelay, 10)
	test.cs.emitter.AddListener(livenessRelayEventName, func(data eventemitter.EventData) error {
		relays <- data.(livenessRelay)
		return nil
	})
	nextRelay := func() livenessRelay {
		t.Helper()
		select {
		case relay := <-relays:
			return relay
		case <-time.After(5 * time.Second):
			t.Fatal("nothing relayed")
			return livenessRelay{}
		}
	}

	// The proposer of round 0, stub 1, sends a heartbeat.
	stateData := test.cs.GetStateData()
	proTxHash, err := test.vss[1].GetProTxHash(ctx)
	require.NoError(t, err)
	pb := &tmproto.ProposerHeartbeat{
		Height:            2,
		Round:             0,
		Sequence:          1,
		ProposerProTxHash: proTxHash,
		Timestamp:         tmtime.Now(),
	}
	require.NoError(t, test.vss[1].SignProposerHeartbeat(ctx, stateData.state.ChainID,
		stateData.Validators.QuorumType, stateData.Validators.QuorumHash, pb))
	hb, err := types.ProposerHeartbeatFromProto(pb)
	require.NoError(t, err)
	require.NoError(t, test.cs.sendMessage(ctx, &ProposerHeartbeatMessage{Heartbeat: hb}, "peer-a"))

	relay := nextRelay()
	assert.Equal(t, types.NodeID("peer-a"), relay.from)
	require.IsType(t, &ProposerHeartbeatMessage{}, relay.msg)
	assert.Same(t, hb, relay.msg.(*ProposerHeartbeatMessage).Heartbeat)

	// Stub 2 votes to skip round 0.
	vote := signRoundSkipVote(ctx, t, test.cs, test.vss[2], 2, 0)
	require.NoError(t, test.cs.sendMessage(ctx, &RoundSkipVoteMessage{Vote: vote}, "peer-b"))

	relay = nextRelay()
	assert.Equal(t, types.NodeID("peer-b"), relay.from)
	require.IsType(t, &RoundSkipVoteMessage{}, relay.msg)
	assert.Same(t, vote, relay.msg.(*RoundSkipVoteMessage).Vote)
	assert.NotNil(t, test.cs.roundSkips.voteOf(2, 0, vote.ValidatorProTxHash), "the vote was counted")
}

// A skip vote whose signing fails is tried again after another silence
// timeout, rather than never.
func TestStateRoundSkipVoteRetriedAfterSigningFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signer := &countingSkipVoteSigner{}
	signer.failures.Store(1)
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_vote_retry_test", func(pv types.PrivValidator) types.PrivValidator {
		signer.PrivValidator = pv
		return signer
	})

	test.ownSkipVote(t, 0)
	assert.Equal(t, int32(2), signer.skipVotes.Load(), "one failed attempt, then the vote")
	assert.Equal(t, float64(1), test.silences.count(), "the retry is not another silent round")
}

// A signer that does not answer holds up this validator's skip vote, not the
// consensus goroutine: the others' votes still move the node on. It is asked
// for one vote at a time, and its late answer for a round the node left is
// dropped; the next silent round gets its vote once it answers again.
func TestStateRoundSkipVoteSignedOffTheConsensusGoroutine(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signer := &stalledSkipVoteSigner{release: make(chan struct{})}
	test := newRoundSkipTest(ctx, t, "consensus_round_skip_stalled_signer_test", func(pv types.PrivValidator) types.PrivValidator {
		signer.PrivValidator = pv
		return signer
	})

	require.Eventually(t, func() bool { return signer.skipVotes.Load() == 1 }, 5*time.Second, 10*time.Millisecond,
		"the silence of round 0 asks for a vote")
	for _, vs := range test.vss[1:] {
		deliverRoundSkipVote(ctx, t, test.cs, signRoundSkipVote(ctx, t, test.cs, vs, 2, 0))
	}
	ensureNewRound(t, test.newRoundCh, 2, 1)

	// Round 1 goes silent too, while the signer still works on round 0.
	silence := test.cs.GetStateData().state.ConsensusParams.Timeout.TimeoutParamsOrDefaults().ProposerSilenceTimeout(1)
	time.Sleep(3 * silence)
	assert.Equal(t, int32(1), signer.skipVotes.Load(), "one vote at a time")

	// The vote for round 0 comes back after the node left the round, and is
	// not broadcast: the first own vote out is round 1's.
	close(signer.release)
	test.ownSkipVote(t, 1)
	assert.Equal(t, int32(2), signer.skipVotes.Load())
}

// stalledSkipVoteSigner signs skip votes once release is closed, and counts
// them.
type stalledSkipVoteSigner struct {
	types.PrivValidator
	release   chan struct{}
	skipVotes atomic.Int32
}

func (pv *stalledSkipVoteSigner) SignRoundSkipVote(
	ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	vote *tmproto.RoundSkipVote,
) error {
	pv.skipVotes.Add(1)
	<-pv.release
	return pv.PrivValidator.SignRoundSkipVote(ctx, chainID, quorumType, quorumHash, vote)
}

// countingSkipVoteSigner counts the skip votes it is asked to sign, and fails
// the first failures of them.
type countingSkipVoteSigner struct {
	types.PrivValidator
	skipVotes atomic.Int32
	failures  atomic.Int32
}

func (pv *countingSkipVoteSigner) SignRoundSkipVote(
	ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	vote *tmproto.RoundSkipVote,
) error {
	pv.skipVotes.Add(1)
	if pv.failures.Add(-1) >= 0 {
		return errors.New("signer busy")
	}
	return pv.PrivValidator.SignRoundSkipVote(ctx, chainID, quorumType, quorumHash, vote)
}
