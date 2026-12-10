package types_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/types"
)

func TestRoundStateBlockHasID(t *testing.T) {
	makeBlock := func(coreHeight uint32) (*types.Block, *types.PartSet, types.BlockID) {
		block := &types.Block{
			Header:     *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: coreHeight}),
			LastCommit: &types.Commit{},
		}
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		id := block.BlockID(parts)
		require.False(t, id.IsNil())
		return block, parts, id
	}
	proposal, proposalParts, proposalID := makeBlock(1)
	locked, lockedParts, lockedID := makeBlock(2)
	valid, validParts, validID := makeBlock(3)

	rs := cstypes.RoundState{
		ProposalBlock: proposal, ProposalBlockParts: proposalParts,
		LockedBlock: locked, LockedBlockParts: lockedParts,
		ValidBlock: valid, ValidBlockParts: validParts,
	}

	assert.True(t, rs.ProposalBlockHasID(proposalID))
	assert.True(t, rs.LockedBlockHasID(lockedID))
	assert.True(t, rs.ValidBlockHasID(validID))

	// Each slot is identified by its own block only.
	assert.False(t, rs.ProposalBlockHasID(lockedID))
	assert.False(t, rs.LockedBlockHasID(validID))
	assert.False(t, rs.ValidBlockHasID(proposalID))

	// The part set header is part of the identity.
	otherParts := proposalID
	otherParts.PartSetHeader.Total++
	assert.False(t, rs.ProposalBlockHasID(otherParts))

	// An empty slot has no ID, not even the zero one.
	empty := cstypes.RoundState{}
	assert.False(t, empty.ProposalBlockHasID(proposalID))
	assert.False(t, empty.LockedBlockHasID(types.BlockID{}))
	assert.False(t, empty.ValidBlockHasID(types.BlockID{}))
}
