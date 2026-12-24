package types

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	selectproposer "github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/bytes"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/types"
)

//-----------------------------------------------------------------------------
// RoundStepType enum type

// RoundStepType enumerates the state of the consensus state machine
type RoundStepType uint8 // These must be numeric, ordered.

// RoundStepType
const (
	RoundStepNewHeight     = RoundStepType(0x01) // Wait til CommitTime + timeoutCommit
	RoundStepNewRound      = RoundStepType(0x02) // Setup new round and go to RoundStepPropose
	RoundStepPropose       = RoundStepType(0x03) // Did propose, gossip proposal
	RoundStepPrevote       = RoundStepType(0x04) // Did prevote, gossip prevotes
	RoundStepPrevoteWait   = RoundStepType(0x05) // Did receive any +2/3 prevotes, start timeout
	RoundStepPrecommit     = RoundStepType(0x06) // Did precommit, gossip precommits
	RoundStepPrecommitWait = RoundStepType(0x07) // Did receive any +2/3 precommits, start timeout
	RoundStepApplyCommit   = RoundStepType(0x08) // Entered commit state machine
	// NOTE: RoundStepNewHeight acts as RoundStepCommitWait.

	// NOTE: Update IsValid method if you change this!
)

// IsValid returns true if the step is valid, false if unknown/undefined.
func (rs RoundStepType) IsValid() bool {
	return uint8(rs) >= 0x01 && uint8(rs) <= 0x08
}

// String returns a string
func (rs RoundStepType) String() string {
	switch rs {
	case RoundStepNewHeight:
		return "RoundStepNewHeight"
	case RoundStepNewRound:
		return "RoundStepNewRound"
	case RoundStepPropose:
		return "RoundStepPropose"
	case RoundStepPrevote:
		return "RoundStepPrevote"
	case RoundStepPrevoteWait:
		return "RoundStepPrevoteWait"
	case RoundStepPrecommit:
		return "RoundStepPrecommit"
	case RoundStepPrecommitWait:
		return "RoundStepPrecommitWait"
	case RoundStepApplyCommit:
		return "RoundStepApplyCommit"
	default:
		return "RoundStepUnknown(" + strconv.Itoa(int(rs)) + ")" // Cannot panic.
	}
}

//-----------------------------------------------------------------------------

// RoundState defines the internal consensus state.
// NOTE: Not thread safe. Should only be manipulated by functions downstream
// of the cs.receiveRoutine
type RoundState struct {
	Height    int64         `json:"height"` // Height we are working on
	Round     int32         `json:"round"`
	Step      RoundStepType `json:"step"`
	StartTime time.Time     `json:"start_time"`

	// Subjective time when +2/3 precommits for Block at Round were found
	CommitTime          time.Time           `json:"commit_time"`
	Validators          *types.ValidatorSet `json:"validators"`
	ProposerSelector    selectproposer.ProposerSelector
	Proposal            *types.Proposal `json:"proposal"`
	ProposalReceiveTime time.Time       `json:"proposal_receive_time"`
	ProposalBlock       *types.Block    `json:"proposal_block"`
	ProposalBlockParts  *types.PartSet  `json:"proposal_block_parts"`
	LockedRound         int32           `json:"locked_round"`
	LockedBlock         *types.Block    `json:"locked_block"`
	LockedBlockParts    *types.PartSet  `json:"locked_block_parts"`
	Commit              *types.Commit   `json:"commit"`

	// The sidecars of ProposalBlock, LockedBlock and ValidBlock. Each follows
	// the block parts of its slot and is nil while the block has none known.
	ProposalWitness *BlockWitness `json:"proposal_witness,omitempty"`
	LockedWitness   *BlockWitness `json:"locked_witness,omitempty"`
	ValidWitness    *BlockWitness `json:"valid_witness,omitempty"`

	// The variables below starting with "Valid..." derive their name from
	// the algorithm presented in this paper:
	// [The latest gossip on BFT consensus](https://arxiv.org/abs/1807.04938).
	// Therefore, "Valid...":
	//   * means that the block or round that the variable refers to has
	//     received 2/3+ non-`nil` prevotes (a.k.a. a *polka*)
	//   * has nothing to do with whether the Application returned "Accept" in its
	//     response to `ProcessProposal`, or "Reject"

	// Last known round with POL for non-nil valid block.
	ValidRound         int32        `json:"valid_round"`
	ValidBlock         *types.Block `json:"valid_block"`      // Last known block of POL mentioned above.
	ValidBlockRecvTime time.Time    `json:"valid_block_time"` // Receive time of last known block of POL mentioned above.

	// Last known block parts of POL mentioned above.
	ValidBlockParts           *types.PartSet      `json:"valid_block_parts"`
	Votes                     *HeightVoteSet      `json:"votes"`
	CommitRound               int32               `json:"commit_round"`
	LastCommit                *types.Commit       `json:"last_commit"`
	LastValidators            *types.ValidatorSet `json:"last_validators"`
	TriggeredTimeoutPrecommit bool                `json:"triggered_timeout_precommit"`

	// ProposeNextBlockImmediately carries ResponseFinalizeBlock.propose_next_block_immediately
	// from the previous height: round 0 of this height does not wait for
	// transactions (create-empty-blocks-interval) before the propose step.
	// Consumed once and not persisted, so a restart falls back to the configured wait.
	ProposeNextBlockImmediately bool `json:"propose_next_block_immediately"`

	// RoundSkip is the certificate for the highest round of this height that
	// +2/3 of the validators voted to skip because its proposer went silent
	// while they waited for transactions. It is held for peers still in that
	// round even when the node reached a later round by following its votes.
	RoundSkip *types.RoundSkipCertificate `json:"round_skip"`

	// LastBlockSeed is the seed of the previous block, once this node knows
	// it. It is only ever set when state.LastBlockSeedRequired: the block of
	// this height must carry it then.
	LastBlockSeed *types.BlockSeed `json:"last_block_seed"`

	// TxsReported is set once the mempool reported transactions at this
	// height. It does so once per height, so a round entered after that does
	// not wait for transactions: no report would end the wait.
	TxsReported bool `json:"txs_reported"`

	// ProcessedBlockID identifies the successful ProcessProposal behind CurrentRoundState.
	ProcessedBlockID types.BlockID `json:"-"`

	sm.CurrentRoundState `json:"uncommitted_state"`
}

// RoundStateSimple is a compressed version of the RoundState for use in RPC
type RoundStateSimple struct {
	HeightRoundStep   string              `json:"height/round/step"`
	StartTime         time.Time           `json:"start_time"`
	ProposalBlockHash bytes.HexBytes      `json:"proposal_block_hash"`
	LockedBlockHash   bytes.HexBytes      `json:"locked_block_hash"`
	ValidBlockHash    bytes.HexBytes      `json:"valid_block_hash"`
	Votes             json.RawMessage     `json:"height_vote_set"`
	Proposer          types.ValidatorInfo `json:"proposer"`
}

// RoundStateSimple compresses the RoundState to RoundStateSimple
func (rs *RoundState) RoundStateSimple() RoundStateSimple {
	votesJSON, err := rs.Votes.MarshalJSON()
	if err != nil {
		panic(err)
	}

	proposer, err := rs.ProposerSelector.GetProposer(rs.Height, rs.Round)
	if err != nil {
		panic(err)
	}

	proTxHash := proposer.ProTxHash
	idx, _ := rs.Validators.GetByProTxHash(proTxHash)

	return RoundStateSimple{
		HeightRoundStep:   fmt.Sprintf("%d/%d/%d", rs.Height, rs.Round, rs.Step),
		StartTime:         rs.StartTime,
		ProposalBlockHash: rs.ProposalBlock.Hash(),
		LockedBlockHash:   rs.LockedBlock.Hash(),
		ValidBlockHash:    rs.ValidBlock.Hash(),
		Votes:             votesJSON,
		Proposer: types.ValidatorInfo{
			ProTxHash: proTxHash,
			Index:     idx,
		},
	}
}

// NewRoundEvent returns the RoundState with proposer information as an event.
func (rs *RoundState) NewRoundEvent() types.EventDataNewRound {
	proposer, err := rs.ProposerSelector.GetProposer(rs.Height, rs.Round)
	if err != nil {
		panic(fmt.Errorf("failed to get proposer for height/round %d:%d: %v", rs.Height, rs.Round, err))
	}
	proTxHash := proposer.ProTxHash
	idx, _ := rs.Validators.GetByProTxHash(proTxHash)

	return types.EventDataNewRound{
		Height: rs.Height,
		Round:  rs.Round,
		Step:   rs.Step.String(),
		Proposer: types.ValidatorInfo{
			ProTxHash: proTxHash,
			Index:     idx,
		},
	}
}

// BlockID returns the block ID this round state stands behind.
//
// A Proposal's BlockID is the proposer's claim about a block; the block and the
// parts it was assembled from are the block itself. When both are available the
// derived value is returned, because this BlockID reaches a vote signature and a
// claim must not. The Proposal is used only when there is no block to derive
// from, and cs.Proposal is not guaranteed to be set at all.
func (rs *RoundState) BlockID() types.BlockID {
	if rs.ProposalBlock != nil && rs.ProposalBlockParts != nil {
		return rs.ProposalBlock.BlockID(rs.ProposalBlockParts)
	}

	if rs.Proposal != nil && rs.Height == rs.Proposal.Height && rs.Round == rs.Proposal.Round {
		return rs.Proposal.BlockID
	}

	return rs.ProposalBlock.BlockID(rs.ProposalBlockParts)
}

// ProposalBlockHasID reports whether blockID is the complete BlockID of the proposal
// block under its part set: hash, part set header and state ID. An empty slot matches
// no BlockID, not even the zero one.
func (rs *RoundState) ProposalBlockHasID(blockID types.BlockID) bool {
	return rs.ProposalBlock.IsIdentifiedBy(rs.ProposalBlockParts, blockID)
}

// LockedBlockHasID is ProposalBlockHasID for the locked block.
func (rs *RoundState) LockedBlockHasID(blockID types.BlockID) bool {
	return rs.LockedBlock.IsIdentifiedBy(rs.LockedBlockParts, blockID)
}

// ValidBlockHasID is ProposalBlockHasID for the valid block.
func (rs *RoundState) ValidBlockHasID(blockID types.BlockID) bool {
	return rs.ValidBlock.IsIdentifiedBy(rs.ValidBlockParts, blockID)
}

// CompleteProposalEvent returns information about a proposed block as an event.
func (rs *RoundState) CompleteProposalEvent() types.EventDataCompleteProposal {
	return types.EventDataCompleteProposal{
		Height:  rs.Height,
		Round:   rs.Round,
		Step:    rs.Step.String(),
		BlockID: rs.BlockID(),
	}
}

// RoundStateEvent returns the H/R/S of the RoundState as an event.
func (rs *RoundState) RoundStateEvent() types.EventDataRoundState {
	return types.EventDataRoundState{
		Height: rs.Height,
		Round:  rs.Round,
		Step:   rs.Step.String(),
	}
}

// NewRoundStepMessage generates tmcons.NewRoundStep message for the RoundState.
func (rs RoundState) NewRoundStepMessage() *tmcons.NewRoundStep {
	return &tmcons.NewRoundStep{
		Height:                rs.Height,
		Round:                 rs.Round,
		Step:                  uint32(rs.Step),
		SecondsSinceStartTime: int64(time.Since(rs.StartTime).Seconds()),
		LastCommitRound:       rs.LastCommit.GetRound(),
	}
}

// NewValidBlockMessage generates tmcons.NewValidBlock message for the RoundState.
// It names the sidecar the round collects for the block, if any, and which of
// its parts the node holds.
func (rs RoundState) NewValidBlockMessage() *tmcons.NewValidBlock {
	psHeader := rs.ProposalBlockParts.Header()
	msg := &tmcons.NewValidBlock{
		Height:             rs.Height,
		Round:              rs.Round,
		BlockPartSetHeader: psHeader.ToProto(),
		BlockParts:         rs.ProposalBlockParts.BitArray().ToProto(),
		IsCommit: rs.Step == RoundStepApplyCommit ||
			(rs.Commit != nil && rs.Commit.Height == rs.Height && psHeader.Equals(rs.Commit.BlockID.PartSetHeader)),
	}
	if w := rs.ProposalWitness; w != nil && w.Parts != nil {
		witnessHeader := w.Parts.Header()
		pbWitnessHeader := witnessHeader.ToProto()
		msg.WitnessPartSetHeader = &pbWitnessHeader
		msg.WitnessParts = w.Parts.BitArray().ToProto()
	}
	return msg
}

// String returns a string
func (rs *RoundState) String() string {
	return rs.StringIndented("")
}

// StringIndented returns a string
func (rs *RoundState) StringIndented(indent string) string {
	return fmt.Sprintf(`RoundState{
%s  H:%v R:%v S:%v
%s  StartTime:     %v
%s  CommitTime:    %v
%s  Validators:    %v
%s  Proposal:      %v
%s  ProposalBlock: %v %v
%s  LockedRound:   %v
%s  LockedBlock:   %v %v
%s  ValidRound:    %v
%s  ValidBlock:    %v %v
%s  Votes:         %v
%s  LastCommit:    %v
%s  LastValidators:%v
%s}`,
		indent, rs.Height, rs.Round, rs.Step,
		indent, rs.StartTime,
		indent, rs.CommitTime,
		indent, rs.Validators.StringIndented(indent+"  "),
		indent, rs.Proposal,
		indent, rs.ProposalBlockParts.StringShort(), rs.ProposalBlock.StringShort(),
		indent, rs.LockedRound,
		indent, rs.LockedBlockParts.StringShort(), rs.LockedBlock.StringShort(),
		indent, rs.ValidRound,
		indent, rs.ValidBlockParts.StringShort(), rs.ValidBlock.StringShort(),
		indent, rs.Votes.StringIndented(indent+"  "),
		indent, rs.LastCommit.StringIndented(indent+"  "),
		indent, rs.LastValidators.StringIndented(indent+"  "),
		indent)
}

// StringShort returns a string
func (rs *RoundState) StringShort() string {
	return fmt.Sprintf(`RoundState{H:%v R:%v S:%v ST:%v}`,
		rs.Height, rs.Round, rs.Step, rs.StartTime)
}
