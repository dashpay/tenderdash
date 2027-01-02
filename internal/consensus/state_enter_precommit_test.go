package consensus

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// enterPrecommit repoints ProposalBlockParts when the round prevoted for a block
// we do not hold. The Proposal it leaves behind describes the block we do hold,
// which the round has just moved past, so it is stale for the same reason and by
// the same criterion as at every other retarget.
func TestEnterPrecommitDropsProposalForABlockTheRoundMovedPast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configSetup(t)

	n := newCommitFixture(ctx, t, cfg, types.BlockPartSizeBytes, 0)
	stateData := n.node.GetStateData()
	ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)

	// The round prevotes for a block this node does not hold.
	chosen := factory.MakeBlockID()
	for _, vote := range n.prevote(ctx, t, chosen) {
		voteCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &VoteMessage{vote}, PeerID: n.peerID})
		require.NoError(t, n.node.ctrl.Dispatch(voteCtx, &AddVoteEvent{Vote: vote, PeerID: n.peerID}, &stateData))
	}

	// We hold a different block, complete, with the proposal that brought it.
	receiveTime := tmtime.Now()
	stateData.Proposal = types.NewProposal(
		n.block.Height, n.block.CoreChainLockedHeight, 0, -1, n.block.BlockID(n.parts), n.block.Time)
	stateData.ProposalReceiveTime = receiveTime
	stateData.ProposalBlock = n.block
	stateData.ProposalBlockParts = n.parts
	stateData.updateRoundStep(0, cstypes.RoundStepPrevote)

	precommitCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &CommitMessage{n.commit}, PeerID: n.peerID})
	require.NoError(t, n.node.ctrl.Dispatch(precommitCtx,
		&EnterPrecommitEvent{Height: n.block.Height, Round: 0}, &stateData))

	require.True(t, stateData.ProposalBlockParts.HasHeader(chosen.PartSetHeader),
		"the part set must be repointed at the block the round prevoted for")
	assert.Nil(t, stateData.Proposal, "a proposal for a block the round moved past must not survive the retarget")
	assert.True(t, stateData.ProposalReceiveTime.IsZero(), "the receive time belongs to the dropped proposal")
}

// Peers choose which votes to send a validator by the step it last announced.
// One that enters precommit without saying so is still sent the prevotes it no
// longer needs ahead of the precommits that would finish the height.
func TestEnterPrecommitAnnouncesStepToPeers(t *testing.T) {
	testCases := []struct {
		name     string
		nilPolka bool
	}{
		{name: "polka for the proposal block"},
		{name: "polka for nil", nilPolka: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			n := newCommitFixture(ctx, t, configSetup(t), types.BlockPartSizeBytes, 0)
			stateData := n.node.GetStateData()
			ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)

			var blockID types.BlockID
			if !tc.nilPolka {
				blockID = n.block.BlockID(n.parts)
				stateData.Proposal = types.NewProposal(
					n.block.Height, n.block.CoreChainLockedHeight, 0, -1, blockID, n.block.Time)
				stateData.ProposalBlock = n.block
				stateData.ProposalBlockParts = n.parts
			}
			stateData.updateRoundStep(0, cstypes.RoundStepPrevote)

			// A peer's view of this node, which it updates from our round steps.
			ps := NewPeerState(log.NewNopLogger(), "peer")
			ps.PRS.Height, ps.PRS.Round, ps.PRS.Step = stateData.Height, stateData.Round, stateData.Step
			var announced []cstypes.RoundStepType
			n.node.emitter.AddListener(types.EventNewRoundStepValue, func(data eventemitter.EventData) error {
				rs := data.(*cstypes.RoundState)
				announced = append(announced, rs.Step)
				msg, err := MsgFromProto(rs.NewRoundStepMessage())
				require.NoError(t, err)
				ps.ApplyNewRoundStepMessage(msg.(*NewRoundStepMessage))
				return nil
			})

			prevotes := n.prevote(ctx, t, blockID)
			for _, vote := range prevotes {
				voteCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &VoteMessage{vote}, PeerID: n.peerID})
				require.NoError(t, n.node.ctrl.Dispatch(voteCtx, &AddVoteEvent{Vote: vote, PeerID: n.peerID}, &stateData))
			}
			require.Equal(t, cstypes.RoundStepPrecommit, stateData.Step)
			require.Equal(t, []cstypes.RoundStepType{cstypes.RoundStepPrecommit}, announced)

			// The peer holds every vote of the round and knows of none we have.
			peerVotes := cstypes.NewHeightVoteSet(stateData.state.ChainID, stateData.Height, stateData.Validators)
			for _, vote := range append(prevotes, n.precommit(ctx, t, blockID)...) {
				added, err := peerVotes.AddVote(vote)
				require.NoError(t, err)
				require.True(t, added)
			}
			gossiper := msgGossiper{ps: ps, logger: log.NewNopLogger()}
			peerRS := cstypes.RoundState{Height: stateData.Height, Votes: peerVotes}
			vote, ok := gossiper.pickVoteForGossip(peerRS, ps.GetRoundState())
			require.True(t, ok)
			require.Equal(t, tmproto.PrecommitType, vote.Type, "the peer must offer precommits first")
		})
	}
}
