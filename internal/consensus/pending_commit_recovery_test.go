package consensus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

func TestPendingCommitPreservesDownloadAcrossRounds(t *testing.T) {
	for _, commitRound := range []int32{0, 2} {
		t.Run(fmt.Sprintf("commit_round_%d", commitRound), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := configSetup(t)
			cfg.Consensus.DontAutoPropose = true
			n := newCommitFixture(ctx, t, cfg, multiPartBlockPartSize, commitRound)
			stateData := n.node.GetStateData()
			stateData.Proposal = types.NewProposal(n.block.Height, n.block.CoreChainLockedHeight,
				0, -1, n.commit.BlockID, n.block.Time)
			partial := types.NewPartSetFromHeader(n.commit.BlockID.PartSetHeader)
			added, err := partial.AddPart(n.parts.GetPart(0))
			require.NoError(t, err)
			require.True(t, added)
			stateData.ProposalBlockParts = partial
			stateData.updateRoundStep(0, cstypes.RoundStepPrecommitWait)
			ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
			commitCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &CommitMessage{n.commit}, PeerID: n.peerID})
			require.NoError(t, n.node.ctrl.Dispatch(commitCtx,
				&TryAddCommitEvent{Commit: n.commit, PeerID: n.peerID}, &stateData))

			// Receiving a commit does not cancel timeouts already queued for the round.
			stateData.updateRoundStep(commitRound, cstypes.RoundStepPrecommitWait)
			n.node.handleTimeout(ctx, timeoutInfo{
				Height: stateData.Height, Round: commitRound, Step: cstypes.RoundStepPrecommitWait,
			}, &stateData)
			require.Equal(t, commitRound+1, stateData.Round)
			require.Same(t, partial, stateData.ProposalBlockParts)
			assert.Equal(t, uint32(1), stateData.ProposalBlockParts.Count())
			assert.Same(t, n.commit, stateData.Commit)
			assert.Nil(t, stateData.Proposal)

			for i := 1; i < int(n.parts.Total()); i++ {
				msg := &BlockPartMessage{Height: n.block.Height, Round: commitRound, Part: n.parts.GetPart(i)}
				partCtx := msgInfoWithCtx(ctx, msgInfo{Msg: msg, PeerID: n.peerID})
				require.NoError(t, n.node.ctrl.Dispatch(partCtx,
					&AddProposalBlockPartEvent{Msg: msg, PeerID: n.peerID}, &stateData))
			}
			assert.Equal(t, n.block.Height+1, stateData.Height)
		})
	}
}

func TestPendingCommitAnnouncesDownloadTarget(t *testing.T) {
	for _, commitRound := range []int32{0, 2} {
		t.Run(fmt.Sprintf("commit_round_%d", commitRound), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := configSetup(t)
			cfg.Consensus.DontAutoPropose = true
			n := newCommitFixture(ctx, t, cfg, multiPartBlockPartSize, commitRound)
			stateData := n.node.GetStateData()
			staleID := factory.MakeBlockID()
			stateData.Proposal = types.NewProposal(n.block.Height, n.block.CoreChainLockedHeight,
				0, -1, staleID, n.block.Time)
			stateData.ProposalBlockParts = types.NewPartSetFromHeader(staleID.PartSetHeader)
			stateData.updateRoundStep(0, cstypes.RoundStepPrevote)

			// A sender may already have observed a later round from this receiver.
			peer := NewPeerState(log.NewNopLogger(), "receiver")
			peer.PRS.Height = stateData.Height
			peer.PRS.Round = commitRound + 1
			peer.PRS.ProposalBlockPartSetHeader = staleID.PartSetHeader
			peer.PRS.ProposalBlockParts = stateData.ProposalBlockParts.BitArray()
			announcements := 0
			n.node.emitter.AddListener(types.EventValidBlockValue, func(data eventemitter.EventData) error {
				rs := data.(*cstypes.RoundState)
				msg, err := MsgFromProto(rs.NewValidBlockMessage())
				require.NoError(t, err)
				validBlock := msg.(*NewValidBlockMessage)
				require.True(t, validBlock.IsCommit)
				peer.ApplyNewValidBlockMessage(validBlock)
				announcements++
				return nil
			})
			ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
			ctx = msgInfoWithCtx(ctx, msgInfo{Msg: &CommitMessage{n.commit}, PeerID: n.peerID})
			require.NoError(t, n.node.ctrl.Dispatch(ctx,
				&TryAddCommitEvent{Commit: n.commit, PeerID: n.peerID}, &stateData))
			require.Equal(t, 1, announcements)

			prs := peer.GetRoundState()
			assert.True(t, prs.ProposalBlockPartSetHeader.Equals(n.commit.BlockID.PartSetHeader))
			sender := cstypes.RoundState{
				Height: n.block.Height, Round: prs.Round, ProposalBlockParts: n.parts,
			}
			assert.True(t, shouldBlockPartsBeGossiped(sender, prs, true))
			gossiper := &msgGossiper{}
			assert.NoError(t, gossiper.ensurePeerPartSetHeader(n.commit.BlockID.PartSetHeader, prs.ProposalBlockPartSetHeader))
			assert.True(t, n.parts.BitArray().Sub(prs.ProposalBlockParts).IsFull())
		})
	}
}

func TestPendingCommitAppliesRetainedFutureRoundBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configSetup(t)
	cfg.Consensus.DontAutoPropose = true
	n := newCommitFixture(ctx, t, cfg, types.BlockPartSizeBytes, 2)
	stateData := n.node.GetStateData()
	stateData.ProposalBlock = n.block
	stateData.ProposalBlockParts = n.parts
	stateData.updateRoundStep(0, cstypes.RoundStepPrevote)
	ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
	ctx = msgInfoWithCtx(ctx, msgInfo{Msg: &CommitMessage{n.commit}, PeerID: n.peerID})
	require.NoError(t, n.node.ctrl.Dispatch(ctx,
		&TryAddCommitEvent{Commit: n.commit, PeerID: n.peerID}, &stateData))
	assert.Equal(t, n.block.Height+1, stateData.Height)
}

// TestPendingCommitAppliesItsBlockWhileLockedOnAHashTwin covers a node locked on a
// block that shares the committed block's header hash but not its bytes. The
// commit arrives before the committed block; once all of its parts are in, the
// commit must be applied rather than the block traded for the locked one.
func TestPendingCommitAppliesItsBlockWhileLockedOnAHashTwin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configSetup(t)
	cfg.Consensus.DontAutoPropose = true
	n := newCommitFixture(ctx, t, cfg, multiPartBlockPartSize, 0)

	locked := &types.Block{
		Header:        n.block.Header,
		Data:          n.block.Data,
		CoreChainLock: n.block.CoreChainLock,
		Evidence:      n.block.Evidence,
		LastCommit:    n.block.LastCommit,
	}
	locked.CoreChainLockedHeight = n.block.CoreChainLockedHeight + 1
	lockedParts, err := locked.MakePartSet(multiPartBlockPartSize)
	require.NoError(t, err)
	require.Equal(t, n.block.Hash(), locked.Hash())
	require.False(t, lockedParts.HasHeader(n.commit.BlockID.PartSetHeader))

	stateData := n.node.GetStateData()
	stateData.LockedRound = 0
	stateData.LockedBlock = locked
	stateData.LockedBlockParts = lockedParts
	stateData.updateRoundStep(0, cstypes.RoundStepPrecommit)
	ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
	commitCtx := msgInfoWithCtx(ctx, msgInfo{Msg: &CommitMessage{n.commit}, PeerID: n.peerID})
	require.NoError(t, n.node.ctrl.Dispatch(commitCtx,
		&TryAddCommitEvent{Commit: n.commit, PeerID: n.peerID}, &stateData))
	require.Same(t, n.commit, stateData.Commit)

	for i := 0; i < int(n.parts.Total()); i++ {
		msg := &BlockPartMessage{Height: n.block.Height, Round: 0, Part: n.parts.GetPart(i)}
		partCtx := msgInfoWithCtx(ctx, msgInfo{Msg: msg, PeerID: n.peerID})
		require.NoError(t, n.node.ctrl.Dispatch(partCtx,
			&AddProposalBlockPartEvent{Msg: msg, PeerID: n.peerID}, &stateData))
	}
	require.Equal(t, n.block.Height+1, stateData.Height, "the commit was not applied")
	stored := n.node.blockStore.LoadBlock(n.block.Height)
	require.NotNil(t, stored)
	assert.Equal(t, n.block.CoreChainLockedHeight, stored.CoreChainLockedHeight, "the committed block was stored")
}

func TestPendingCommitTargetSurvivesRoundStepAnnouncements(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed_propose_%t", delayed), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := configSetup(t)
			cfg.Consensus.DontAutoPropose = false
			n := newCommitFixture(ctx, t, cfg, multiPartBlockPartSize, 0)
			stateData := n.node.GetStateData()
			ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)
			ctx = msgInfoWithCtx(ctx, msgInfo{Msg: &CommitMessage{n.commit}, PeerID: n.peerID})
			require.NoError(t, n.node.ctrl.Dispatch(ctx,
				&TryAddCommitEvent{Commit: n.commit, PeerID: n.peerID}, &stateData))
			require.Same(t, n.commit, stateData.Commit)
			parts := stateData.ProposalBlockParts

			// Choose this node's next proposer round so the delayed case exercises the clock wait.
			nextRound := int32(1)
			for ; nextRound <= int32(stateData.Validators.Size()); nextRound++ {
				proposer, err := stateData.ProposerSelector.GetProposer(stateData.Height, nextRound)
				require.NoError(t, err)
				if proposer.ProTxHash.Equal(n.node.privValidator.ProTxHash) {
					break
				}
			}
			require.LessOrEqual(t, nextRound, int32(stateData.Validators.Size()))
			lastBlockTime := stateData.state.LastBlockTime
			if delayed {
				stateData.state.LastBlockTime = time.Now().Add(time.Hour)
			}

			peer := NewPeerState(log.NewNopLogger(), "receiver")
			peer.PRS.Height = stateData.Height
			peer.PRS.Round = stateData.Round
			peer.PRS.Step = stateData.Step
			steps := 0
			n.node.emitter.AddListener(types.EventNewRoundStepValue, func(data eventemitter.EventData) error {
				msg, err := MsgFromProto(data.(*cstypes.RoundState).NewRoundStepMessage())
				require.NoError(t, err)
				peer.ApplyNewRoundStepMessage(msg.(*NewRoundStepMessage))
				steps++
				return nil
			})
			n.node.emitter.AddListener(types.EventValidBlockValue, func(data eventemitter.EventData) error {
				msg, err := MsgFromProto(data.(*cstypes.RoundState).NewValidBlockMessage())
				require.NoError(t, err)
				peer.ApplyNewValidBlockMessage(msg.(*NewValidBlockMessage))
				return nil
			})
			assertDownloadTarget := func() {
				t.Helper()
				prs := peer.GetRoundState()
				assert.True(t, prs.ProposalBlockPartSetHeader.Equals(n.commit.BlockID.PartSetHeader))
				assert.NotNil(t, prs.ProposalBlockParts)
				sender := cstypes.RoundState{Height: n.block.Height, Round: nextRound, ProposalBlockParts: n.parts}
				assert.True(t, shouldBlockPartsBeGossiped(sender, prs, true))
				assert.True(t, n.parts.BitArray().Sub(prs.ProposalBlockParts).IsFull())
				assert.Same(t, parts, stateData.ProposalBlockParts)
			}
			require.NoError(t, n.node.ctrl.Dispatch(ctx,
				&EnterNewRoundEvent{Height: stateData.Height, Round: nextRound}, &stateData))
			assertDownloadTarget()
			if delayed {
				require.Equal(t, cstypes.RoundStepNewRound, stateData.Step)
				stateData.state.LastBlockTime = lastBlockTime
				require.NoError(t, n.node.ctrl.Dispatch(ctx,
					&EnterProposeEvent{Height: stateData.Height, Round: nextRound}, &stateData))
				assertDownloadTarget()
			}
			require.Equal(t, cstypes.RoundStepPropose, stateData.Step)
			require.Positive(t, steps)
		})
	}
}
