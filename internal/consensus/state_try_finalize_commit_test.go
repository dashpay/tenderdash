package consensus

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/types"
)

// TestTryFinalizeCommitWaitsForTheCompleteBlockID pins that a quorum is finalized
// only with the block its BlockID names. A held block sharing the header hash but
// built from other bytes is another block, so the node keeps waiting for the
// committed one.
func TestTryFinalizeCommitWaitsForTheCompleteBlockID(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := configSetup(t)
	cfg.Consensus.DontAutoPropose = true
	n := newCommitFixture(ctx, t, cfg, types.BlockPartSizeBytes, 0)
	ctx = dash.ContextWithProTxHash(ctx, n.node.privValidator.ProTxHash)

	stateData := n.node.GetStateData()
	stateData.updateRoundStep(0, cstypes.RoundStepPrecommit)
	n.deliver(ctx, t, &stateData, n.precommit(ctx, t, n.commit.BlockID))
	require.Equal(t, cstypes.RoundStepApplyCommit, stateData.Step, "the quorum waits for the block")

	twin := &types.Block{
		Header:        n.block.Header,
		Data:          n.block.Data,
		CoreChainLock: n.block.CoreChainLock,
		Evidence:      n.block.Evidence,
		LastCommit:    n.block.LastCommit,
	}
	twin.CoreChainLockedHeight = n.block.CoreChainLockedHeight + 1
	twinParts, err := twin.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.Equal(t, n.block.Hash(), twin.Hash(), "the header hash does not cover CoreChainLockedHeight")
	require.False(t, twin.BlockID(twinParts).Equals(n.commit.BlockID))
	stateData.ProposalBlock, stateData.ProposalBlockParts = twin, twinParts

	require.NotPanics(t, func() {
		require.NoError(t, n.node.ctrl.Dispatch(ctx, &TryFinalizeCommitEvent{Height: n.block.Height}, &stateData))
	})
	assert.Equal(t, n.block.Height, stateData.Height, "the height was finalized with another block")
	assert.Equal(t, cstypes.RoundStepApplyCommit, stateData.Step)
	assert.Zero(t, n.node.blockStore.Height(), "a block was stored")
}
