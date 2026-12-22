package consensus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmrequire "github.com/dashpay/tenderdash/internal/test/require"
	"github.com/dashpay/tenderdash/libs/log"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

func TestIsValidForPrevote(t *testing.T) {
	valSet, _ := factory.MockValidatorSet()
	now := time.Now()
	defState := sm.State{
		Validators: valSet,
	}
	testCases := []struct {
		state      sm.State
		rs         cstypes.RoundState
		replayMode bool
		wantErr    string
	}{
		{
			// invalid proposal-block
			state: defState,
			rs: cstypes.RoundState{
				Validators: valSet,
			},
			wantErr: "proposal-block is nil",
		},
		{
			// invalid proposal
			state: defState,
			rs: cstypes.RoundState{
				ProposalBlock: &types.Block{},
				Validators:    valSet,
			},
			wantErr: "proposal is nil",
		},
		{
			// timestamps is not equal
			state: defState,
			rs: cstypes.RoundState{
				ProposalBlock: &types.Block{
					Header: types.Header{Time: now},
				},
				Proposal:   &types.Proposal{Timestamp: now.Add(time.Second)},
				Validators: valSet,
			},
			wantErr: "proposal timestamp not equal",
		},
		{
			// proposal is not timely
			state: sm.State{
				InitialHeight: 1000,
				LastBlockTime: now.Add(time.Second),
			},
			rs: cstypes.RoundState{
				Height: 1000,
				ProposalBlock: &types.Block{
					Header: types.Header{Time: now},
				},
				LockedRound: -1,
				Proposal: &types.Proposal{
					Timestamp: now,
					POLRound:  -1,
				},
				Validators: valSet,
			},
			wantErr: "proposal is not timely",
		},
		{
			// valid
			state: sm.State{
				InitialHeight: 1000,
				LastBlockTime: now,
			},
			rs: cstypes.RoundState{
				Height: 1000,
				ProposalBlock: &types.Block{
					Header: types.Header{Time: now},
				},
				LockedRound: -1,
				Proposal: &types.Proposal{
					Timestamp: now,
					POLRound:  -1,
				},
				Validators: valSet,
			},
			wantErr: "",
		},
		{
			// in replay, the WAL time shows the proposal was received too early
			state: sm.State{InitialHeight: 1},
			rs: cstypes.RoundState{
				Height:              1000,
				ProposalBlock:       &types.Block{Header: types.Header{Time: now.Add(time.Hour)}},
				Proposal:            &types.Proposal{Timestamp: now.Add(time.Hour), POLRound: -1},
				ProposalReceiveTime: now,
				LockedRound:         -1,
				Validators:          valSet,
			},
			replayMode: true,
			wantErr:    "proposal is not timely",
		},
		{
			// in replay, a WAL time later than the window is no proof of a late
			// receipt: the WAL dates a message by when it was handled
			state: sm.State{InitialHeight: 1},
			rs: cstypes.RoundState{
				Height:              1000,
				ProposalBlock:       &types.Block{Header: types.Header{Time: now}},
				Proposal:            &types.Proposal{Timestamp: now, POLRound: -1},
				ProposalReceiveTime: now.Add(time.Hour),
				LockedRound:         -1,
				Validators:          valSet,
			},
			replayMode: true,
			wantErr:    "",
		},
	}
	for i, tc := range testCases {
		t.Run(fmt.Sprintf("test-case #%d", i), func(t *testing.T) {
			stateData := StateData{
				state:      tc.state,
				RoundState: tc.rs,
				replayMode: tc.replayMode,
			}
			selector, err := selectproposer.NewHeightRoundProposerSelector(valSet.Copy(), tc.rs.Height, tc.rs.Round, nil, nil)
			require.NoError(t, err)
			stateData.ProposerSelector = selector
			if stateData.ProposalBlock != nil {
				stateData.ProposalBlock.ProposerProTxHash = valSet.Proposer().ProTxHash
			}
			tmrequire.Error(t, tc.wantErr, stateData.isValidForPrevote())
		})
	}
}

// TestIsValidForPrevoteExemptsOnlyTheValidBlockFromTimeliness pins which proposal
// skips the timeliness check: the valid block itself, found timely in an earlier
// round. A block sharing its header hash but not its bytes is another block and
// must be timely on its own.
func TestIsValidForPrevoteExemptsOnlyTheValidBlockFromTimeliness(t *testing.T) {
	valSet, _ := factory.MockValidatorSet()
	proposed := time.Now().Add(-time.Hour)
	header := *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: 1, Time: proposed})
	valid := &types.Block{Header: header, LastCommit: &types.Commit{}}
	validParts, err := valid.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	twinHeader := header
	twinHeader.CoreChainLockedHeight = 2
	twin := &types.Block{Header: twinHeader, LastCommit: &types.Commit{},
		CoreChainLock: &types.CoreChainLock{CoreBlockHeight: 2, CoreBlockHash: make([]byte, 32), Signature: make([]byte, 96)}}
	twinParts, err := twin.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.Equal(t, valid.Hash(), twin.Hash(), "the header hash does not cover CoreChainLockedHeight")

	for name, tc := range map[string]struct {
		validBlock    *types.Block
		validParts    *types.PartSet
		proposal      *types.Block
		proposalParts *types.PartSet
		wantErr       error
	}{
		"the valid block":                 {validBlock: valid, validParts: validParts, proposal: valid, proposalParts: validParts},
		"a block sharing its header hash": {validBlock: valid, validParts: validParts, proposal: twin, proposalParts: twinParts, wantErr: errPrevoteProposalNotTimely},
		"no valid block":                  {proposal: valid, proposalParts: validParts, wantErr: errPrevoteProposalNotTimely},
	} {
		t.Run(name, func(t *testing.T) {
			stateData := StateData{
				state: sm.State{InitialHeight: 1, LastCoreChainLockedBlockHeight: 1},
				RoundState: cstypes.RoundState{
					Height:              10,
					Round:               1,
					ProposalBlock:       tc.proposal,
					ProposalBlockParts:  tc.proposalParts,
					Proposal:            &types.Proposal{Height: 10, Round: 1, POLRound: 0, Timestamp: proposed},
					ProposalReceiveTime: time.Now(),
					ValidRound:          0,
					ValidBlock:          tc.validBlock,
					ValidBlockParts:     tc.validParts,
					LockedRound:         -1,
					Votes:               cstypes.NewHeightVoteSet("test-chain", 10, valSet),
				},
			}

			err := stateData.isValidForPrevote()

			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// TestIsValidForPrevoteReproposalTimeliness pins when an untimely re-proposal of a
// block that is not this node's valid block skips the timeliness check: only when the
// node holds +2/3 prevotes for exactly that block in the POL round, an earlier round
// of this height. Skipping it does not release a lock on another block.
func TestIsValidForPrevoteReproposalTimeliness(t *testing.T) {
	const (
		chainID = "test-chain"
		height  = int64(10)
		round   = int32(3)
	)
	ctx := context.Background()
	valSet, privVals := factory.MockValidatorSet()
	proposed := time.Now().Add(-time.Hour)
	block := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: height, CoreChainLockedHeight: 1, Time: proposed}),
		LastCommit: &types.Commit{},
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := block.BlockID(parts)

	otherParts, otherState := blockID, blockID
	otherParts.PartSetHeader.Hash = tmrand.Bytes(crypto.HashSize)
	otherState.StateID = tmrand.Bytes(crypto.HashSize)

	for name, tc := range map[string]struct {
		polRound  int32
		voteRound int32
		voted     types.BlockID
		voters    int
		early     bool // received before the timestamp instead of an hour after it
		initial   bool // at the initial height, with another genesis time
		locked    bool // on another block, in a round after the POL round
		wantErr   error
	}{
		"polka for the block in the POL round":        {polRound: 1, voteRound: 1, voted: blockID, voters: len(privVals)},
		"received too early":                          {polRound: 1, voteRound: 1, voted: blockID, voters: len(privVals), early: true},
		"received too early without a polka":          {polRound: 1, early: true, wantErr: errPrevoteProposalNotTimely},
		"initial height":                              {polRound: 1, voteRound: 1, voted: blockID, voters: len(privVals), initial: true},
		"initial height without a polka":              {polRound: 1, initial: true, wantErr: errPrevoteProposalNotTimely},
		"locked on another block since":               {polRound: 1, voteRound: 1, voted: blockID, voters: len(privVals), locked: true},
		"no prevotes in the POL round":                {polRound: 1, wantErr: errPrevoteProposalNotTimely},
		"prevotes short of a majority":                {polRound: 1, voteRound: 1, voted: blockID, voters: 1, wantErr: errPrevoteProposalNotTimely},
		"polka for nil":                               {polRound: 1, voteRound: 1, voters: len(privVals), wantErr: errPrevoteProposalNotTimely},
		"polka for another part set":                  {polRound: 1, voteRound: 1, voted: otherParts, voters: len(privVals), wantErr: errPrevoteProposalNotTimely},
		"polka for another state ID":                  {polRound: 1, voteRound: 1, voted: otherState, voters: len(privVals), wantErr: errPrevoteProposalNotTimely},
		"polka in a round other than the POL round":   {polRound: 1, voteRound: 2, voted: blockID, voters: len(privVals), wantErr: errPrevoteProposalNotTimely},
		"polka in the current round as the POL round": {polRound: round, voteRound: round, voted: blockID, voters: len(privVals), wantErr: errPrevoteProposalNotTimely},
		"no POL round despite a polka":                {polRound: -1, voteRound: 1, voted: blockID, voters: len(privVals), wantErr: errPrevoteProposalNotTimely},
	} {
		t.Run(name, func(t *testing.T) {
			votes := cstypes.NewHeightVoteSet(chainID, height, valSet)
			votes.SetRound(round)
			for i, privVal := range privVals[:tc.voters] {
				vote, err := factory.MakeVote(ctx, privVal, valSet, chainID, int32(i), height, tc.voteRound,
					int(tmproto.PrevoteType), tc.voted)
				require.NoError(t, err)
				added, err := votes.AddVote(vote)
				require.NoError(t, err)
				require.True(t, added)
			}
			stateData := StateData{
				state: sm.State{InitialHeight: 1, LastCoreChainLockedBlockHeight: 1},
				RoundState: cstypes.RoundState{
					Height:              height,
					Round:               round,
					ProposalBlock:       block,
					ProposalBlockParts:  parts,
					Proposal:            &types.Proposal{Height: height, Round: round, POLRound: tc.polRound, BlockID: blockID, Timestamp: proposed},
					ProposalReceiveTime: time.Now(),
					ValidRound:          -1,
					LockedRound:         -1,
					Votes:               votes,
				},
			}
			if tc.early {
				stateData.ProposalReceiveTime = proposed.Add(-time.Hour)
			}
			if tc.initial {
				stateData.state.InitialHeight = height
				stateData.state.LastBlockTime = proposed.Add(-time.Hour)
			}
			if tc.locked {
				stateData.LockedRound = tc.polRound + 1
				stateData.LockedBlock = &types.Block{Header: *factory.MakeHeader(t, &types.Header{Height: height}), LastCommit: &types.Commit{}}
			}

			err := stateData.isValidForPrevote()

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			p := prevoter{logger: log.NewNopLogger()}
			require.Equal(t, !tc.locked, p.shouldVoteBeSent(stateData.RoundState))
		})
	}
}

// newReadyToApplyCommitStateData wraps the round state readyToApplyCommit reads in the
// minimal StateData it needs to run.
func newReadyToApplyCommitStateData(chainID string, rs cstypes.RoundState) StateData {
	return StateData{
		logger:     log.NewNopLogger(),
		metrics:    NopMetrics(),
		state:      sm.State{ChainID: chainID},
		RoundState: rs,
	}
}

// TestReadyToApplyCommitUsesTheCommitBlockID pins which block a peer-sent commit is
// checked against. The threshold signature only ever covers the commit's own
// BlockID, so verifying it against a proposal we happen to hold rejects the very
// commit the network produced and leaves a lagging node stuck (dashpay/tenderdash#1414).
// A commit for a block other than ours is catch-up traffic: it is adopted like a
// commit that arrived before any proposal. Only a signature that fails against
// the commit's own BlockID is forgery, and it must surface as
// types.ErrInvalidCommitSignature, the one class that evicts the sender.
func TestReadyToApplyCommitUsesTheCommitBlockID(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		chainID = "verify-commit-block-id"
		height  = int64(10)
		round   = int32(0)
	)

	valSet, privVals := factory.MockValidatorSet()
	// Real blocks with real part sets: whether the round state holds the block a
	// commit names is the question readyToApplyCommit answers, so a placeholder
	// block would make every answer vacuous.
	makeBlock := func(coreChainLockedHeight uint32) (*types.Block, *types.PartSet, types.BlockID) {
		block := &types.Block{
			Header:     *factory.MakeHeader(t, &types.Header{Height: height, CoreChainLockedHeight: coreChainLockedHeight}),
			LastCommit: &types.Commit{},
		}
		require.NotNil(t, block.Hash(), "a block without a LastCommit hashes to nil, making every comparison vacuous")
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		return block, parts, block.BlockID(parts)
	}
	committedBlock, committedParts, committedBlockID := makeBlock(1)
	ourBlock, ourParts, ourBlockID := makeBlock(2)
	require.False(t, ourBlockID.Equals(committedBlockID))

	makeCommit := func(t *testing.T, blockID types.BlockID, forged bool) *types.Commit {
		t.Helper()
		voteSet := types.NewVoteSet(chainID, height, round, tmproto.PrecommitType, valSet)
		commit, err := factory.MakeCommit(ctx, blockID, height, round, voteSet, valSet, privVals)
		require.NoError(t, err)
		if forged {
			// Flip a bit so the failure is the verification itself rather than a
			// malformed-length rejection.
			commit.ThresholdBlockSignature[0] ^= 0xFF
		}
		return commit
	}

	testCases := []struct {
		name                string
		noProposal          bool
		ignoreProposalBlock bool
		proposalBlockID     types.BlockID
		commitBlockID       types.BlockID
		forged              bool
		wantVerified        bool
		wantAdopted         bool
	}{
		{
			name:            "genuine commit for our proposal",
			proposalBlockID: committedBlockID,
			commitBlockID:   committedBlockID,
			wantVerified:    true,
		},
		{
			name:          "commit before proposal is adopted",
			noProposal:    true,
			commitBlockID: committedBlockID,
			wantAdopted:   true,
		},
		{
			name:                "commit for a future round is verified and adopted",
			ignoreProposalBlock: true,
			proposalBlockID:     ourBlockID,
			commitBlockID:       committedBlockID,
			wantVerified:        true,
			wantAdopted:         true,
		},
		{
			name:            "genuine commit for another block is adopted",
			proposalBlockID: ourBlockID,
			commitBlockID:   committedBlockID,
			wantAdopted:     true,
		},
		{
			// The part set header alone agrees, which is the one combination a
			// stale proposal can hide behind: the round is already collecting the
			// committed block's parts, so any test of the header is satisfied
			// while the proposal still names another block by hash and state ID.
			name: "proposal sharing only the part set header is dropped",
			proposalBlockID: types.BlockID{
				Hash:          ourBlockID.Hash,
				PartSetHeader: committedBlockID.PartSetHeader,
				StateID:       ourBlockID.StateID,
			},
			commitBlockID: committedBlockID,
			wantAdopted:   true,
		},
		{
			name:            "forged commit for our proposal evicts",
			proposalBlockID: committedBlockID,
			commitBlockID:   committedBlockID,
			forged:          true,
		},
		{
			name:            "forged commit for another block evicts",
			proposalBlockID: ourBlockID,
			commitBlockID:   committedBlockID,
			forged:          true,
		},
		{
			// The future-round fast path short-circuits straight to EnterNewRound on
			// success, so a forgery must be refused before adoptCommit touches
			// anything.
			name:                "forged commit for a future round evicts",
			ignoreProposalBlock: true,
			proposalBlockID:     ourBlockID,
			commitBlockID:       committedBlockID,
			forged:              true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				proposal      *types.Proposal
				proposalBlock *types.Block
				parts         *types.PartSet
			)
			if !tc.noProposal {
				proposal = types.NewProposal(height, 1, round, -1, tc.proposalBlockID, time.Now())
				proposalBlock, parts = ourBlock, ourParts
				if tc.proposalBlockID.Hash.Equal(committedBlockID.Hash) {
					proposalBlock, parts = committedBlock, committedParts
				}
				if !parts.HasHeader(tc.proposalBlockID.PartSetHeader) {
					// Retargeted parts cannot carry a block assembled from another set.
					proposalBlock = nil
					parts = types.NewPartSetFromHeader(tc.proposalBlockID.PartSetHeader)
				}
			}
			stateData := newReadyToApplyCommitStateData(chainID, cstypes.RoundState{
				Height:             height,
				Round:              round,
				Proposal:           proposal,
				ProposalBlock:      proposalBlock,
				ProposalBlockParts: parts,
				Validators:         valSet,
			})
			commit := makeCommit(t, tc.commitBlockID, tc.forged)

			verified, err := stateData.readyToApplyCommit(commit, "peer", tc.ignoreProposalBlock, nil)

			assert.Equal(t, tc.wantVerified, verified)
			if !tc.forged {
				require.NoError(t, err, "an honest peer relaying the block the network committed must not fail verification")
			} else {
				require.Error(t, err)
				assert.ErrorAs(t, err, &types.ErrInvalidCommitSignature{},
					"a forged threshold signature must stay evictable")
			}

			if !tc.wantAdopted {
				assert.Same(t, proposal, stateData.Proposal, "our proposal must survive")
				assert.Same(t, proposalBlock, stateData.ProposalBlock, "our proposal block must survive")
				if !tc.wantVerified {
					assert.Nil(t, stateData.Commit, "a commit that failed verification must not be stored")
				}
				return
			}

			assert.Same(t, commit, stateData.Commit, "the commit must be kept until its block arrives")
			assert.True(t, stateData.ProposalBlockParts.HasHeader(commit.BlockID.PartSetHeader),
				"the part set must be ready for the committed block")
			assert.Nil(t, stateData.ProposalBlock, "the block we proposed cannot be the committed one")
			assert.Nil(t, stateData.Proposal, "a proposal the network did not commit must not block the real one")
		})
	}
}

// Verifying against the commit's own BlockID makes ValidatorSet.verifyCommit's
// BlockID guard tautological, so the free rejection of a mismatched commit is
// gone and every peer commit costs a pairing. The verification budget is now the
// only bound on that work, and it must refuse the commit rather than let it
// through unverified.
func TestReadyToApplyCommitIsRefusedWhenBudgetIsExhausted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		chainID = "verify-commit-budget"
		height  = int64(10)
		round   = int32(0)
	)

	valSet, privVals := factory.MockValidatorSet()
	blockID := factory.MakeBlockID()
	voteSet := types.NewVoteSet(chainID, height, round, tmproto.PrecommitType, valSet)
	commit, err := factory.MakeCommit(ctx, blockID, height, round, voteSet, valSet, privVals)
	require.NoError(t, err)

	stateData := newReadyToApplyCommitStateData(chainID, cstypes.RoundState{
		Height:     height,
		Round:      round,
		Validators: valSet,
	})

	budget := newVerificationBudget(300)
	drainVerificationBudget(budget)

	verified, err := stateData.readyToApplyCommit(commit, "peer", false, budget)

	assert.False(t, verified)
	require.ErrorIs(t, err, types.ErrVerificationBudgetExhausted,
		"a commit must be refused rather than verified once the budget is spent")
	assert.Nil(t, stateData.Commit, "a commit that was never verified must not be parked")
}

// TestReadyToApplyCommitWithRetargetedProposalBlockParts pins commit handling when a
// +2/3 prevote majority has already pointed ProposalBlockParts at the committed
// block while leaving Proposal untouched (addVoteUpdateValidBlockMw). The part
// set header then matches the commit even though the Proposal describes a block
// the network dropped, and answering either question from the other one strands
// the node: a surviving stale Proposal rejects the committed block's last part on
// its core chain lock height, and a Proposal consulted instead of the assembled
// block rejects the very commit that block satisfies. Both leave a parked
// StateData.Commit that no later message can retry (dashpay/tenderdash#1414).
func TestReadyToApplyCommitWithRetargetedProposalBlockParts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		chainID = "retargeted-proposal-block-parts"
		height  = int64(10)
		round   = int32(0)
		// Small enough that the committed block spans several parts, so a partially
		// gossiped part set is representable.
		partSize = uint32(64)
	)

	valSet, privVals := factory.MockValidatorSet()
	committedBlock := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: height}),
		LastCommit: &types.Commit{},
	}
	committedParts, err := committedBlock.MakePartSet(partSize)
	require.NoError(t, err)
	require.Greater(t, committedParts.Total(), uint32(1), "a single-part block cannot show a partially received part set")
	committedBlockID := committedBlock.BlockID(committedParts)
	staleBlockID := factory.MakeBlockID()

	voteSet := types.NewVoteSet(chainID, height, round, tmproto.PrecommitType, valSet)
	commit, err := factory.MakeCommit(ctx, committedBlockID, height, round, voteSet, valSet, privVals)
	require.NoError(t, err)

	// A part set retargeted to the committed block, holding what has arrived so far.
	partiallyReceived := func(t *testing.T) *types.PartSet {
		t.Helper()
		parts := types.NewPartSetFromHeader(committedBlockID.PartSetHeader)
		added, err := parts.AddPart(committedParts.GetPart(0))
		require.NoError(t, err)
		require.True(t, added)
		return parts
	}

	testCases := []struct {
		name string
		// proposalFor is the block our Proposal describes, nil for no proposal.
		proposalFor  *types.BlockID
		blockArrived bool
		ignoreBlock  bool
		wantVerified bool
		wantProposal bool
	}{
		{
			name:        "stale proposal is dropped once the parts target the committed block",
			proposalFor: &staleBlockID,
		},
		{
			name:         "assembled block outweighs a stale proposal",
			proposalFor:  &staleBlockID,
			blockArrived: true,
			wantVerified: true,
			wantProposal: true,
		},
		{
			name:         "assembled block is accepted without any proposal",
			blockArrived: true,
			wantVerified: true,
		},
		{
			name:         "proposal for the committed block survives a part set it does not match",
			proposalFor:  &committedBlockID,
			ignoreBlock:  true,
			wantVerified: true,
			wantProposal: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				proposal    *types.Proposal
				receiveTime time.Time
			)
			if tc.proposalFor != nil {
				receiveTime = time.Now()
				proposal = types.NewProposal(height, 1, round, -1, *tc.proposalFor, receiveTime)
			}
			var (
				block *types.Block
				parts = partiallyReceived(t)
			)
			switch {
			case tc.blockArrived:
				block, parts = committedBlock, committedParts
			case tc.ignoreBlock:
				// A commit for a future round reaches adoptCommit while the part set
				// still tracks the block of an earlier round.
				parts = types.NewPartSetFromHeader(staleBlockID.PartSetHeader)
			}
			stateData := newReadyToApplyCommitStateData(chainID, cstypes.RoundState{
				Height:              height,
				Round:               round,
				Proposal:            proposal,
				ProposalReceiveTime: receiveTime,
				ProposalBlock:       block,
				ProposalBlockParts:  parts,
				Validators:          valSet,
			})

			verified, err := stateData.readyToApplyCommit(commit, "peer", tc.ignoreBlock, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantVerified, verified,
				"the assembled block, not a proposal that outlived its own block, decides whether the commit is ours")

			if tc.wantProposal {
				assert.Same(t, proposal, stateData.Proposal, "a proposal for the committed block must survive")
				assert.Equal(t, receiveTime, stateData.ProposalReceiveTime,
					"dropping the receive time of a surviving proposal loses its timeliness")
			} else {
				assert.Nil(t, stateData.Proposal, "a proposal for a block the network dropped must not survive")
				assert.True(t, stateData.ProposalReceiveTime.IsZero(), "the receive time belongs to the dropped proposal")
			}

			if tc.ignoreBlock {
				assert.Same(t, commit, stateData.Commit, "a future-round commit is kept until its block arrives")
				assert.True(t, stateData.ProposalBlockParts.HasHeader(commit.BlockID.PartSetHeader),
					"the part set must be ready for the committed block")
				return
			}
			if tc.wantVerified {
				assert.Nil(t, stateData.Commit,
					"the caller parks a verified commit only once the block passed validation")
				return
			}
			assert.Same(t, commit, stateData.Commit, "the commit must be kept until its block arrives")
			assert.Same(t, parts, stateData.ProposalBlockParts, "a part set already collecting the committed block must be kept")
			assert.Equal(t, uint32(1), stateData.ProposalBlockParts.Count(), "no received part may be discarded")
		})
	}
}

func TestUpdateValidBlockWitnessPreference(t *testing.T) {
	h := newWitnessHarness(t.Context(), t)
	p := h.propose(nil, nil)
	header := *p.block.WitnessPartSetHeader
	collecting := &cstypes.BlockWitness{
		Header: header, Parts: types.NewPartSetFromHeader(header), Verdict: cstypes.WitnessCollecting, FromBlock: true,
	}
	verified := &cstypes.BlockWitness{
		Header: header, Parts: p.witnessParts, Verdict: cstypes.WitnessValid, FromBlock: true,
	}
	locked := *verified

	for _, tc := range []struct {
		name                   string
		proposal, locked, want *cstypes.BlockWitness
	}{
		{"neither slot has a witness", nil, nil, nil},
		{"no candidate keeps incomplete proposal", collecting, nil, collecting},
		{"incomplete locked copy is ignored", nil, collecting, nil},
		{"verified proposal wins over locked copy", verified, &locked, verified},
		{"locked copy replaces incomplete proposal", collecting, &locked, &locked},
		{"locked copy fills missing proposal witness", nil, &locked, &locked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := h.sd
			s.ProposalBlock, s.ProposalBlockParts, s.ProposalWitness = p.block, p.parts, tc.proposal
			s.LockedBlock, s.LockedBlockParts, s.LockedWitness = p.block, p.parts, tc.locked

			require.True(t, s.updateValidBlock())
			require.Same(t, tc.want, s.ValidWitness)
			require.Same(t, tc.proposal, s.ProposalWitness)
			require.Same(t, tc.locked, s.LockedWitness)
		})
	}
}

// TestValidBlockRecvTimeIsNeverZero pins the one field updateValidBlock copies
// out of the proposal state rather than deriving. ProposalReceiveTime is cleared
// whenever a proposal stops describing the block the round is collecting, so it
// is zero whenever no live proposal dates the block the round holds. A zero
// reaching ValidBlockRecvTime is not a neutral value: the proposal timeliness
// rule reads it, and a block dated to the zero time is not timely, so this node
// would refuse to propose the very block it holds as valid.
func TestValidBlockRecvTimeIsNeverZero(t *testing.T) {
	block := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10}),
		LastCommit: &types.Commit{},
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	stateData := newReadyToApplyCommitStateData("valid-block-recv-time", cstypes.RoundState{
		Height:             block.Height,
		Round:              0,
		ProposalBlock:      block,
		ProposalBlockParts: parts,
	})
	require.True(t, stateData.ProposalReceiveTime.IsZero(), "no proposal accompanied this block")

	before := tmtime.Now()
	require.True(t, stateData.updateValidBlock())

	assert.False(t, stateData.ValidBlockRecvTime.IsZero(),
		"a block held without a proposal must still be dated when this node learned it")
	assert.False(t, stateData.ValidBlockRecvTime.Before(before),
		"the fallback must be the time the block was learned, not an older stamp")
}

// TestRetargetToNeverLeavesABlockOverAnEmptyPartSet pins the invariant that
// couples the two: an assembled block exists only because its part set completed,
// so a block that outlives the set it came from reads as held over a set with
// nothing in it. holdsProposalBlock would then be true with zero parts collected,
// and every consumer downstream of it assumes a complete part set.
func TestRetargetToNeverLeavesABlockOverAnEmptyPartSet(t *testing.T) {
	block := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10}),
		LastCommit: &types.Commit{},
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := block.BlockID(parts)

	// The same block, reachable by another route, while the round collects a
	// different part set: the one combination that separates the two guards.
	elsewhere := factory.MakeBlockID()
	stateData := newReadyToApplyCommitStateData("retarget-invariant", cstypes.RoundState{
		Height:             block.Height,
		ProposalBlock:      block,
		ProposalBlockParts: types.NewPartSetFromHeader(elsewhere.PartSetHeader),
	})
	require.True(t, stateData.ProposalBlock.IsIdentifiedBy(parts, blockID))
	require.False(t, stateData.ProposalBlockParts.HasHeader(blockID.PartSetHeader))

	stateData.retargetTo(blockID, retargetOnParkCommit)

	require.Equal(t, uint32(0), stateData.ProposalBlockParts.Count(), "the part set was replaced")
	assert.Nil(t, stateData.ProposalBlock, "the block must not outlive the part set it came from")
	assert.False(t, stateData.holdsProposalBlock(blockID),
		"holding a block must never be reported over a part set with nothing in it")
}

// TestValidBlockIsDatedByAProposalForThatBlock pins which receive time may date a
// valid block. A polka can make a block valid while the round holds a proposal
// for a different one; that proposal's receive time measures the arrival of
// something else, and it is dropped as stale one statement later.
func TestValidBlockIsDatedByAProposalForThatBlock(t *testing.T) {
	block := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10}),
		LastCommit: &types.Commit{},
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	otherBlock := factory.MakeBlockID()
	staleReceiveTime := tmtime.Now().Add(-time.Hour)
	stateData := newReadyToApplyCommitStateData("valid-block-dating", cstypes.RoundState{
		Height:              block.Height,
		Proposal:            types.NewProposal(block.Height, 1, 0, -1, otherBlock, tmtime.Now()),
		ProposalReceiveTime: staleReceiveTime,
		ProposalBlock:       block,
		ProposalBlockParts:  parts,
	})

	before := tmtime.Now()
	require.True(t, stateData.updateValidBlock())

	assert.NotEqual(t, staleReceiveTime, stateData.ValidBlockRecvTime,
		"a proposal for another block does not date this one")
	assert.False(t, stateData.ValidBlockRecvTime.Before(before),
		"the fallback must be the time this node learned the block")

	// The other direction, or the rule above would be satisfied by never reading
	// ProposalReceiveTime at all: a proposal that does name the block dates it.
	dated := newReadyToApplyCommitStateData("valid-block-dating", cstypes.RoundState{
		Height:              block.Height,
		Proposal:            types.NewProposal(block.Height, 1, 0, -1, block.BlockID(parts), tmtime.Now()),
		ProposalReceiveTime: staleReceiveTime,
		ProposalBlock:       block,
		ProposalBlockParts:  parts,
	})
	require.True(t, dated.updateValidBlock())
	assert.Equal(t, staleReceiveTime, dated.ValidBlockRecvTime,
		"the receive time of a proposal for this block is what dates it")
}

// TestRetargetToDropsABlockThatDisagreesWithTheKeptPartSet covers the branch that
// runs when the part set already carries the target header. Its sibling -- the
// header differing -- is the common case; this one fires only when the round
// holds a block that did not come from the parts it is collecting, and dropping
// it is what keeps holdsProposalBlock from reporting a block the completing part
// set will not produce.
func TestRetargetToDropsABlockThatDisagreesWithTheKeptPartSet(t *testing.T) {
	held := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: 1}),
		LastCommit: &types.Commit{},
	}
	target := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: 2}),
		LastCommit: &types.Commit{},
	}
	targetParts, err := target.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	targetID := target.BlockID(targetParts)
	require.False(t, held.IsIdentifiedBy(nil, targetID))

	// Collecting the target's parts while holding some other block.
	stateData := newReadyToApplyCommitStateData("kept-part-set", cstypes.RoundState{
		Height:             10,
		ProposalBlock:      held,
		ProposalBlockParts: types.NewPartSetFromHeader(targetID.PartSetHeader),
	})
	require.True(t, stateData.ProposalBlockParts.HasHeader(targetID.PartSetHeader),
		"the part set is kept, so only the block criterion can act")

	stateData.retargetTo(targetID, retargetOnParkCommit)

	assert.Nil(t, stateData.ProposalBlock, "a block that is not the target's must not survive the retarget")
	assert.False(t, stateData.holdsProposalBlock(targetID))
}

// TestCommitForALockedBlockStillDropsAStaleProposal covers the fifth writer of the
// round state's block slots. replaceProposalBlockOnLockedBlock installs the locked
// block and its parts wholesale, which satisfies holdsProposalBlock and returns
// before the retarget runs -- so it is the one place that repoints the round state
// without reconsidering the Proposal, the inconsistency this series removes
// everywhere else (dashpay/tenderdash#1414).
func TestCommitForALockedBlockStillDropsAStaleProposal(t *testing.T) {
	locked := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: 1}),
		LastCommit: &types.Commit{},
	}
	lockedParts, err := locked.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	lockedID := locked.BlockID(lockedParts)

	stale := types.NewProposal(10, 7, 0, -1, factory.MakeBlockID(), tmtime.Now())
	stateData := newReadyToApplyCommitStateData("locked-block-commit", cstypes.RoundState{
		Height:              10,
		Proposal:            stale,
		ProposalReceiveTime: tmtime.Now(),
		LockedBlock:         locked,
		LockedBlockParts:    lockedParts,
	})

	stateData.replaceProposalBlockOnLockedBlock(lockedID)

	require.True(t, stateData.holdsProposalBlock(lockedID),
		"the locked block satisfies the commit, which is what makes the retarget be skipped")
	assert.Nil(t, stateData.Proposal,
		"a proposal naming another block must not survive the round being repointed")
	assert.True(t, stateData.ProposalReceiveTime.IsZero(),
		"the receive time goes with the proposal it measures")
}

// TestCommitReusesTheLockedBlockOnlyForItsCompleteBlockID pins when a commit is
// served from the locked block. The header hash does not cover every byte of the
// block, so a block sharing it can still be another block: one the round state
// already holds must not be swapped for the locked block and then discarded.
func TestCommitReusesTheLockedBlockOnlyForItsCompleteBlockID(t *testing.T) {
	header := *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: 1})
	locked := &types.Block{Header: header, LastCommit: &types.Commit{}}
	lockedParts, err := locked.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	lockedID := locked.BlockID(lockedParts)

	other := header
	other.CoreChainLockedHeight = 2
	committed := &types.Block{Header: other, LastCommit: &types.Commit{}}
	committedParts, err := committed.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	committedID := committed.BlockID(committedParts)
	require.Equal(t, locked.Hash(), committed.Hash(), "the header hash does not cover CoreChainLockedHeight")
	require.False(t, lockedID.Equals(committedID))

	otherStateID := lockedID
	otherStateID.StateID = committedID.StateID

	otherHash := lockedID
	otherHash.Hash = factory.RandomHash()

	// A twin differing only outside the header: same hash, same state ID, other bytes.
	bodyTwin := &types.Block{Header: header, LastCommit: &types.Commit{},
		CoreChainLock: &types.CoreChainLock{CoreBlockHeight: 1, CoreBlockHash: make([]byte, 32), Signature: make([]byte, 96)}}
	bodyTwinParts, err := bodyTwin.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	bodyTwinID := bodyTwin.BlockID(bodyTwinParts)
	require.Equal(t, lockedID.Hash, bodyTwinID.Hash)
	require.Equal(t, lockedID.StateID, bodyTwinID.StateID)
	require.False(t, lockedID.PartSetHeader.Equals(bodyTwinID.PartSetHeader))

	for name, tc := range map[string]struct {
		blockID    types.BlockID
		heldBlock  *types.Block
		heldParts  *types.PartSet
		wantLocked bool
	}{
		"complete match":         {blockID: lockedID, wantLocked: true},
		"other part set header":  {blockID: committedID, heldBlock: committed, heldParts: committedParts},
		"other state ID":         {blockID: otherStateID},
		"only hash":              {blockID: otherHash, heldBlock: committed, heldParts: committedParts},
		"only part set header":   {blockID: bodyTwinID, heldBlock: bodyTwin, heldParts: bodyTwinParts},
		"other block, none held": {blockID: committedID},
	} {
		t.Run(name, func(t *testing.T) {
			stateData := newReadyToApplyCommitStateData("locked-block-id", cstypes.RoundState{
				Height:             10,
				LockedBlock:        locked,
				LockedBlockParts:   lockedParts,
				ProposalBlock:      tc.heldBlock,
				ProposalBlockParts: tc.heldParts,
			})

			stateData.replaceProposalBlockOnLockedBlock(tc.blockID)

			if tc.wantLocked {
				assert.Same(t, locked, stateData.ProposalBlock)
				assert.Same(t, lockedParts, stateData.ProposalBlockParts)
				return
			}
			assert.Same(t, tc.heldBlock, stateData.ProposalBlock, "the locked block replaced the held block")
			assert.Same(t, tc.heldParts, stateData.ProposalBlockParts, "the locked parts replaced the held parts")
		})
	}
}

// TestRetargetToRestartsTheGossipClockOnlyWhenTheSetIsReplaced pins when the
// block-gossip latency clock restarts. There is one such clock, so restarting it
// on a retarget that keeps the part set would discard the time a fetch already
// under way has spent, and the histogram would report less than the block took.
func TestRetargetToRestartsTheGossipClockOnlyWhenTheSetIsReplaced(t *testing.T) {
	target := &types.Block{
		Header:     *factory.MakeHeader(t, &types.Header{Height: 10, CoreChainLockedHeight: 1}),
		LastCommit: &types.Commit{},
	}
	targetParts, err := target.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	targetID := target.BlockID(targetParts)

	stateData := newReadyToApplyCommitStateData("gossip-clock", cstypes.RoundState{
		Height:             10,
		ProposalBlockParts: types.NewPartSetFromHeader(targetID.PartSetHeader),
	})
	started := time.Now().Add(-time.Hour)
	stateData.metrics.blockGossipStart = started

	// The set already carries the target header: the fetch is under way.
	stateData.retargetTo(targetID, retargetOnParkCommit)
	assert.Equal(t, started, stateData.metrics.blockGossipStart,
		"a retarget that keeps the part set is not starting to fetch anything")

	// A different block: the parts collected so far are discarded, so the fetch
	// genuinely begins again here.
	stateData.retargetTo(factory.MakeBlockID(), retargetOnPolka)
	assert.True(t, stateData.metrics.blockGossipStart.After(started),
		"replacing the part set starts a new fetch, and the clock must follow it")
}
