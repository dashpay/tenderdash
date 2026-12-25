package consensus

import (
	"errors"
	"fmt"

	"github.com/cosmos/gogoproto/proto"

	"github.com/dashpay/tenderdash/crypto"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/jsontypes"
	"github.com/dashpay/tenderdash/libs/bits"
	tmmath "github.com/dashpay/tenderdash/libs/math"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// ErrUnrecognizedMessage is returned when a consensus proto message carries a
// payload type this build does not know. A peer running a newer version can
// cause this legitimately, so it must stay distinguishable from a message whose
// type we do know and whose contents are invalid.
var ErrUnrecognizedMessage = errors.New("consensus: message not recognized")

// Message defines an interface that the consensus domain types implement. When
// a proto message is received on a consensus p2p Channel, it is wrapped and then
// converted to a Message via MsgFromProtoMsg.
type Message interface {
	ValidateBasic() error

	jsontypes.Tagged
}

func init() {
	jsontypes.MustRegister(&NewRoundStepMessage{})
	jsontypes.MustRegister(&NewValidBlockMessage{})
	jsontypes.MustRegister(&ProposalMessage{})
	jsontypes.MustRegister(&ProposalPOLMessage{})
	jsontypes.MustRegister(&BlockPartMessage{})
	jsontypes.MustRegister(&WitnessPartMessage{})
	jsontypes.MustRegister(&VoteMessage{})
	jsontypes.MustRegister(&HasVoteMessage{})
	jsontypes.MustRegister(&VoteSetMaj23Message{})
	jsontypes.MustRegister(&VoteSetBitsMessage{})
	jsontypes.MustRegister(&CommitMessage{})
	jsontypes.MustRegister(&ProposerHeartbeatMessage{})
	jsontypes.MustRegister(&RoundSkipVoteMessage{})
	jsontypes.MustRegister(&RoundSkipCertificateMessage{})
	jsontypes.MustRegister(&SeedShareMessage{})
	jsontypes.MustRegister(&BlockSeedMessage{})
}

// NewRoundStepMessage is sent for every step taken in the ConsensusState.
// For every height/round/step transition
type NewRoundStepMessage struct {
	Height                int64 `json:",string"`
	Round                 int32
	Step                  cstypes.RoundStepType
	SecondsSinceStartTime int64 `json:",string"`
	LastCommitRound       int32
}

func (*NewRoundStepMessage) TypeTag() string { return "tendermint/NewRoundStepMessage" }

// ValidateBasic performs basic validation.
func (m *NewRoundStepMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if !m.Step.IsValid() {
		return errors.New("invalid Step")
	}

	// NOTE: SecondsSinceStartTime may be negative

	// LastCommitRound will be -1 for the initial height, but we don't know what height this is
	// since it can be specified in genesis. The reactor will have to validate this via
	// ValidateHeight().
	if m.LastCommitRound < -1 {
		return errors.New("invalid LastCommitRound (cannot be < -1)")
	}

	return nil
}

// ErrInvalidNewRoundStepHeight is a round-step announcement whose height and
// last-commit round cannot both be true of this chain.
//
// ValidateBasic cannot catch these, because what makes them wrong is the chain's
// initial height rather than the message alone — so a sender is free to produce
// one, and every rejection has to be as cheap for this node as it was for the
// sender.
var ErrInvalidNewRoundStepHeight = errors.New("invalid height for round step")

// ValidateHeight validates the height given the chain's initial height.
func (m *NewRoundStepMessage) ValidateHeight(initialHeight int64) error {
	if m.Height < initialHeight {
		return fmt.Errorf("%w: %v is lower than initial height %v",
			ErrInvalidNewRoundStepHeight, m.Height, initialHeight)
	}
	if m.Height == initialHeight && m.LastCommitRound != -1 {
		return fmt.Errorf("%w: LastCommitRound %v must be -1 for initial height %v",
			ErrInvalidNewRoundStepHeight, m.LastCommitRound, initialHeight)
	}
	if m.Height > initialHeight && m.LastCommitRound < 0 {
		return fmt.Errorf("%w: LastCommitRound can only be negative for initial height %v",
			ErrInvalidNewRoundStepHeight, initialHeight)
	}
	return nil
}

// String returns a string representation.
func (m *NewRoundStepMessage) String() string {
	return fmt.Sprintf("[NewRoundStep H:%v R:%v S:%v LCR:%v]",
		m.Height, m.Round, m.Step, m.LastCommitRound)
}

// NewValidBlockMessage is sent when a validator observes a valid block B in some round r,
// i.e., there is a Proposal for block B and 2/3+ prevotes for the block B in the round r.
// In case the block is also committed, then IsCommit flag is set to true.
type NewValidBlockMessage struct {
	Height             int64 `json:",string"`
	Round              int32
	BlockPartSetHeader types.PartSetHeader
	BlockParts         *bits.BitArray
	IsCommit           bool
	// The witness part set header and parts of the block's sidecar, nil when
	// the block has none or the sender does not know it yet.
	WitnessPartSetHeader *types.PartSetHeader
	WitnessParts         *bits.BitArray
}

func (*NewValidBlockMessage) TypeTag() string { return "tendermint/NewValidBlockMessage" }

// ValidateBasic performs basic validation.
func (m *NewValidBlockMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if err := m.BlockPartSetHeader.ValidateBasic(); err != nil {
		return fmt.Errorf("wrong BlockPartSetHeader: %w", err)
	}
	if m.BlockParts.Size() == 0 {
		return errors.New("empty blockParts")
	}
	if m.BlockParts.Size() != int(m.BlockPartSetHeader.Total) {
		return fmt.Errorf("blockParts bit array size %d not equal to BlockPartSetHeader.Total %d",
			m.BlockParts.Size(),
			m.BlockPartSetHeader.Total)
	}
	if m.BlockParts.Size() > int(types.MaxBlockPartsCount) {
		return fmt.Errorf("blockParts bit array is too big: %d, max: %d", m.BlockParts.Size(), types.MaxBlockPartsCount)
	}
	return m.validateWitnessParts()
}

// validateWitnessParts checks that the witness fields are absent together, or
// name a part set and which of its parts the sender holds.
func (m *NewValidBlockMessage) validateWitnessParts() error {
	header := m.WitnessPartSetHeader
	if header == nil {
		if m.WitnessParts != nil {
			return errors.New("witnessParts without witnessPartSetHeader")
		}
		return nil
	}
	if len(header.Hash) != crypto.HashSize {
		return fmt.Errorf("witnessPartSetHeader hash has %d bytes, want %d", len(header.Hash), crypto.HashSize)
	}
	if header.Total == 0 || header.Total > types.MaxBlockPartsCount {
		return fmt.Errorf("witnessPartSetHeader total %d, want 1 to %d", header.Total, types.MaxBlockPartsCount)
	}
	if m.WitnessParts.Size() != int(header.Total) {
		return fmt.Errorf("witnessParts bit array size %d not equal to WitnessPartSetHeader.Total %d",
			m.WitnessParts.Size(), header.Total)
	}
	return nil
}

// String returns a string representation.
func (m *NewValidBlockMessage) String() string {
	return fmt.Sprintf("[ValidBlockMessage H:%v R:%v BP:%v BA:%v IsCommit:%v]",
		m.Height, m.Round, m.BlockPartSetHeader, m.BlockParts, m.IsCommit)
}

// ProposalMessage is sent when a new block is proposed.
type ProposalMessage struct {
	Proposal *types.Proposal
}

func (*ProposalMessage) TypeTag() string { return "tendermint/Proposal" }

// ValidateBasic performs basic validation.
func (m *ProposalMessage) ValidateBasic() error {
	return m.Proposal.ValidateBasic()
}

// String returns a string representation.
func (m *ProposalMessage) String() string {
	return fmt.Sprintf("[Proposal %v]", m.Proposal)
}

// ProposalPOLMessage is sent when a previous proposal is re-proposed.
type ProposalPOLMessage struct {
	Height           int64 `json:",string"`
	ProposalPOLRound int32
	ProposalPOL      *bits.BitArray
}

func (*ProposalPOLMessage) TypeTag() string { return "tendermint/ProposalPOL" }

// ValidateBasic performs basic validation.
func (m *ProposalPOLMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.ProposalPOLRound < 0 {
		return errors.New("negative ProposalPOLRound")
	}
	if m.ProposalPOL.Size() == 0 {
		return errors.New("empty ProposalPOL bit array")
	}
	if m.ProposalPOL.Size() > types.MaxVotesCount {
		return fmt.Errorf("proposalPOL bit array is too big: %d, max: %d", m.ProposalPOL.Size(), types.MaxVotesCount)
	}
	return nil
}

// String returns a string representation.
func (m *ProposalPOLMessage) String() string {
	return fmt.Sprintf("[ProposalPOL H:%v POLR:%v POL:%v]", m.Height, m.ProposalPOLRound, m.ProposalPOL)
}

// BlockPartMessage is sent when gossipping a piece of the proposed block.
type BlockPartMessage struct {
	Height int64 `json:",string"`
	Round  int32
	Part   *types.Part
}

func (*BlockPartMessage) TypeTag() string { return "tendermint/BlockPart" }

// ValidateBasic performs basic validation.
func (m *BlockPartMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if err := m.Part.ValidateBasic(); err != nil {
		return fmt.Errorf("wrong Part: %w", err)
	}
	return nil
}

// String returns a string representation.
func (m *BlockPartMessage) String() string {
	return fmt.Sprintf("[BlockPart H:%v R:%v P:%v]", m.Height, m.Round, m.Part)
}

// WitnessPartMessage is sent when gossipping a part of a block's witness
// sidecar. It exists only from CONSENSUS_VERSION_3 on.
type WitnessPartMessage struct {
	Height int64 `json:",string"`
	Round  int32
	Part   *types.Part
}

func (*WitnessPartMessage) TypeTag() string { return "tendermint/WitnessPart" }

// ValidateBasic performs basic validation.
func (m *WitnessPartMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if err := m.Part.ValidateBasic(); err != nil {
		return fmt.Errorf("wrong Part: %w", err)
	}
	return nil
}

// String returns a string representation.
func (m *WitnessPartMessage) String() string {
	return fmt.Sprintf("[WitnessPart H:%v R:%v P:%v]", m.Height, m.Round, m.Part)
}

// VoteMessage is sent when voting for a proposal (or lack thereof).
type VoteMessage struct {
	Vote *types.Vote
}

func (*VoteMessage) TypeTag() string { return "tendermint/Vote" }

// ValidateBasic checks whether the vote within the message is well-formed.
func (m *VoteMessage) ValidateBasic() error {
	return m.Vote.ValidateBasic()
}

// String returns a string representation.
func (m *VoteMessage) String() string {
	return fmt.Sprintf("[Vote %v]", m.Vote)
}

// HasVoteMessage is sent to indicate that a particular vote has been received.
type HasVoteMessage struct {
	Height int64 `json:",string"`
	Round  int32
	Type   tmproto.SignedMsgType
	Index  int32
}

func (*HasVoteMessage) TypeTag() string { return "tendermint/HasVote" }

// ValidateBasic performs basic validation.
func (m *HasVoteMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if !types.IsVoteTypeValid(m.Type) {
		return errors.New("invalid Type")
	}
	if m.Index < 0 {
		return errors.New("negative Index")
	}
	return nil
}

// String returns a string representation.
func (m *HasVoteMessage) String() string {
	return fmt.Sprintf("[HasVote VI:%v V:{%v/%02d/%v}]", m.Index, m.Height, m.Round, m.Type)
}

// CommitMessage is sent when commit is constructed after having 2/3rds of approving precommit messages for a proposal.
type CommitMessage struct {
	Commit *types.Commit
}

func (*CommitMessage) TypeTag() string { return "tendermint/Commit" }

// ValidateBasic performs basic validation.
func (m *CommitMessage) ValidateBasic() error {
	return m.Commit.ValidateBasic()
}

// HasCommitMessage is sent to indicate that a particular commit has been received.
type HasCommitMessage struct {
	Height int64
	Round  int32
}

func (*HasCommitMessage) TypeTag() string { return "tendermint/HasCommit" }

// ValidateBasic performs basic validation.
func (m *HasCommitMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	return nil
}

// String returns a string representation.
func (m *HasCommitMessage) String() string {
	return fmt.Sprintf("[HasCommit C:{%02d/%02d}]", m.Height, m.Round)
}

// ProposerHeartbeatMessage carries a heartbeat from the proposer of a round
// that waits for transactions.
type ProposerHeartbeatMessage struct {
	Heartbeat *types.ProposerHeartbeat
}

func (*ProposerHeartbeatMessage) TypeTag() string { return "tendermint/ProposerHeartbeat" }

// ValidateBasic performs basic validation.
func (m *ProposerHeartbeatMessage) ValidateBasic() error {
	return m.Heartbeat.ValidateBasic()
}

// String returns a string representation.
func (m *ProposerHeartbeatMessage) String() string {
	return fmt.Sprintf("[ProposerHeartbeat %v]", m.Heartbeat)
}

// RoundSkipVoteMessage carries a validator's vote to skip a round whose
// proposer went silent.
type RoundSkipVoteMessage struct {
	Vote *types.RoundSkipVote
}

func (*RoundSkipVoteMessage) TypeTag() string { return "tendermint/RoundSkipVote" }

// ValidateBasic performs basic validation.
func (m *RoundSkipVoteMessage) ValidateBasic() error {
	return m.Vote.ValidateBasic()
}

// String returns a string representation.
func (m *RoundSkipVoteMessage) String() string {
	return fmt.Sprintf("[RoundSkipVote %v]", m.Vote)
}

// RoundSkipCertificateMessage carries the proof that +2/3 of the validators
// voted to skip a round.
type RoundSkipCertificateMessage struct {
	Certificate *types.RoundSkipCertificate
}

func (*RoundSkipCertificateMessage) TypeTag() string { return "tendermint/RoundSkipCertificate" }

// ValidateBasic performs basic validation.
func (m *RoundSkipCertificateMessage) ValidateBasic() error {
	return m.Certificate.ValidateBasic()
}

// String returns a string representation.
func (m *RoundSkipCertificateMessage) String() string {
	return fmt.Sprintf("[RoundSkipCertificate %v]", m.Certificate)
}

// SeedShareMessage carries a validator's share of the seed of a committed block.
type SeedShareMessage struct {
	Share *types.SeedShare
}

func (*SeedShareMessage) TypeTag() string { return "tendermint/SeedShare" }

// ValidateBasic performs basic validation.
func (m *SeedShareMessage) ValidateBasic() error { return m.Share.ValidateBasic() }

// String returns a string representation.
func (m *SeedShareMessage) String() string { return fmt.Sprintf("[SeedShare %v]", m.Share) }

// BlockSeedMessage carries the seed of a committed block, and the quorum that
// signed it.
type BlockSeedMessage struct {
	Seed       *types.BlockSeed
	QuorumHash crypto.QuorumHash
}

func (*BlockSeedMessage) TypeTag() string { return "tendermint/BlockSeed" }

// ValidateBasic performs basic validation.
func (m *BlockSeedMessage) ValidateBasic() error {
	if len(m.QuorumHash) != crypto.QuorumHashSize {
		return fmt.Errorf("quorum hash has %d bytes, expected %d", len(m.QuorumHash), crypto.QuorumHashSize)
	}
	return m.Seed.ValidateBasic()
}

// String returns a string representation.
func (m *BlockSeedMessage) String() string { return fmt.Sprintf("[BlockSeed %v]", m.Seed) }

func (m *BlockSeedMessage) toProto() *tmcons.BlockSeed {
	return &tmcons.BlockSeed{Seed: *m.Seed.ToProto(), QuorumHash: m.QuorumHash}
}

// VoteSetMaj23Message is sent to indicate that a given BlockID has seen +2/3 votes.
type VoteSetMaj23Message struct {
	Height  int64 `json:",string"`
	Round   int32
	Type    tmproto.SignedMsgType
	BlockID types.BlockID
}

func (*VoteSetMaj23Message) TypeTag() string { return "tendermint/VoteSetMaj23" }

// ValidateBasic performs basic validation.
func (m *VoteSetMaj23Message) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if !types.IsVoteTypeValid(m.Type) {
		return errors.New("invalid Type")
	}
	if err := m.BlockID.ValidateBasic(); err != nil {
		return fmt.Errorf("wrong BlockID: %w", err)
	}

	return nil
}

// String returns a string representation.
func (m *VoteSetMaj23Message) String() string {
	return fmt.Sprintf("[VSM23 %v/%02d/%v %v]", m.Height, m.Round, m.Type, m.BlockID)
}

// VoteSetBitsMessage is sent to communicate the bit-array of votes seen for the
// BlockID.
type VoteSetBitsMessage struct {
	Height  int64 `json:",string"`
	Round   int32
	Type    tmproto.SignedMsgType
	BlockID types.BlockID
	Votes   *bits.BitArray
}

func (*VoteSetBitsMessage) TypeTag() string { return "tendermint/VoteSetBits" }

// ValidateBasic performs basic validation.
func (m *VoteSetBitsMessage) ValidateBasic() error {
	if m.Height < 0 {
		return errors.New("negative Height")
	}
	if m.Round < 0 {
		return errors.New("negative Round")
	}
	if !types.IsVoteTypeValid(m.Type) {
		return errors.New("invalid Type")
	}
	if err := m.BlockID.ValidateBasic(); err != nil {
		return fmt.Errorf("wrong BlockID: %w", err)
	}

	// NOTE: Votes.Size() can be zero if the node does not have any
	if m.Votes.Size() > types.MaxVotesCount {
		return fmt.Errorf("votes bit array is too big: %d, max: %d", m.Votes.Size(), types.MaxVotesCount)
	}

	return nil
}

// String returns a string representation.
func (m *VoteSetBitsMessage) String() string {
	return fmt.Sprintf("[VSB %v/%02d/%v %v %v]", m.Height, m.Round, m.Type, m.BlockID, m.Votes)
}

// MsgToProto takes a consensus message type and returns the proto defined
// consensus message.
//
// TODO: This needs to be removed, but WALToProto depends on this.
func MsgToProto(msg Message) (*tmcons.Message, error) {
	if msg == nil {
		return nil, errors.New("consensus: message is nil")
	}
	var pb tmcons.Message

	switch msg := msg.(type) {
	case *NewRoundStepMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_NewRoundStep{
				NewRoundStep: &tmcons.NewRoundStep{
					Height:                msg.Height,
					Round:                 msg.Round,
					Step:                  uint32(msg.Step),
					SecondsSinceStartTime: msg.SecondsSinceStartTime,
					LastCommitRound:       msg.LastCommitRound,
				},
			},
		}
	case *NewValidBlockMessage:
		pbPartSetHeader := msg.BlockPartSetHeader.ToProto()
		pbBits := msg.BlockParts.ToProto()
		nvb := &tmcons.NewValidBlock{
			Height:             msg.Height,
			Round:              msg.Round,
			BlockPartSetHeader: pbPartSetHeader,
			BlockParts:         pbBits,
			IsCommit:           msg.IsCommit,
		}
		if msg.WitnessPartSetHeader != nil {
			witnessHeader := msg.WitnessPartSetHeader.ToProto()
			nvb.WitnessPartSetHeader = &witnessHeader
			nvb.WitnessParts = msg.WitnessParts.ToProto()
		}
		pb = tmcons.Message{Sum: &tmcons.Message_NewValidBlock{NewValidBlock: nvb}}
	case *ProposalMessage:
		pbP := msg.Proposal.ToProto()
		pb = tmcons.Message{
			Sum: &tmcons.Message_Proposal{
				Proposal: &tmcons.Proposal{
					Proposal: *pbP,
				},
			},
		}
	case *ProposalPOLMessage:
		pbBits := msg.ProposalPOL.ToProto()
		pb = tmcons.Message{
			Sum: &tmcons.Message_ProposalPol{
				ProposalPol: &tmcons.ProposalPOL{
					Height:           msg.Height,
					ProposalPolRound: msg.ProposalPOLRound,
					ProposalPol:      *pbBits,
				},
			},
		}
	case *BlockPartMessage:
		parts, err := msg.Part.ToProto()
		if err != nil {
			return nil, fmt.Errorf("msg to proto error: %w", err)
		}
		pb = tmcons.Message{
			Sum: &tmcons.Message_BlockPart{
				BlockPart: &tmcons.BlockPart{
					Height: msg.Height,
					Round:  msg.Round,
					Part:   *parts,
				},
			},
		}
	case *WitnessPartMessage:
		part, err := msg.Part.ToProto()
		if err != nil {
			return nil, fmt.Errorf("msg to proto error: %w", err)
		}
		pb = tmcons.Message{
			Sum: &tmcons.Message_WitnessPart{
				WitnessPart: &tmcons.WitnessPart{
					Height: msg.Height,
					Round:  msg.Round,
					Part:   *part,
				},
			},
		}
	case *VoteMessage:
		vote := msg.Vote.ToProto()
		pb = tmcons.Message{
			Sum: &tmcons.Message_Vote{
				Vote: &tmcons.Vote{
					Vote: vote,
				},
			},
		}
	case *HasVoteMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_HasVote{
				HasVote: &tmcons.HasVote{
					Height: msg.Height,
					Round:  msg.Round,
					Type:   msg.Type,
					Index:  msg.Index,
				},
			},
		}
	case *CommitMessage:
		commit := msg.Commit.ToProto()
		pb = tmcons.Message{
			Sum: &tmcons.Message_Commit{
				Commit: &tmcons.Commit{
					Commit: commit,
				},
			},
		}
	case *HasCommitMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_HasCommit{
				HasCommit: &tmcons.HasCommit{
					Height: msg.Height,
					Round:  msg.Round,
				},
			},
		}
	case *VoteSetMaj23Message:
		bi := msg.BlockID.ToProto()
		pb = tmcons.Message{
			Sum: &tmcons.Message_VoteSetMaj23{
				VoteSetMaj23: &tmcons.VoteSetMaj23{
					Height:  msg.Height,
					Round:   msg.Round,
					Type:    msg.Type,
					BlockID: bi,
				},
			},
		}
	case *VoteSetBitsMessage:
		bi := msg.BlockID.ToProto()
		bits := msg.Votes.ToProto()

		vsb := &tmcons.Message_VoteSetBits{
			VoteSetBits: &tmcons.VoteSetBits{
				Height:  msg.Height,
				Round:   msg.Round,
				Type:    msg.Type,
				BlockID: bi,
			},
		}

		if bits != nil {
			vsb.VoteSetBits.Votes = *bits
		}

		pb = tmcons.Message{
			Sum: vsb,
		}

	case *ProposerHeartbeatMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_ProposerHeartbeat{
				ProposerHeartbeat: &tmcons.ProposerHeartbeat{
					Heartbeat: *msg.Heartbeat.ToProto(),
				},
			},
		}

	case *RoundSkipVoteMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_RoundSkipVote{
				RoundSkipVote: &tmcons.RoundSkipVote{
					Vote: *msg.Vote.ToProto(),
				},
			},
		}

	case *RoundSkipCertificateMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_RoundSkipCertificate{
				RoundSkipCertificate: &tmcons.RoundSkipCertificate{
					Certificate: *msg.Certificate.ToProto(),
				},
			},
		}

	case *SeedShareMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_SeedShare{SeedShare: &tmcons.SeedShare{Share: *msg.Share.ToProto()}},
		}

	case *BlockSeedMessage:
		pb = tmcons.Message{
			Sum: &tmcons.Message_BlockSeed{BlockSeed: msg.toProto()},
		}

	default:
		return nil, fmt.Errorf("consensus: message not recognized: %T", msg)
	}

	return &pb, nil
}

// MsgFromProtoMsg takes a consensus proto message and returns the native go type.
func MsgFromProtoMsg(msg *tmcons.Message) (Message, error) {
	switch msg := msg.Sum.(type) {
	case *tmcons.Message_NewRoundStep:
		return MsgFromProto(msg.NewRoundStep)
	case *tmcons.Message_NewValidBlock:
		return MsgFromProto(msg.NewValidBlock)
	case *tmcons.Message_Proposal:
		return MsgFromProto(msg.Proposal)
	case *tmcons.Message_ProposalPol:
		return MsgFromProto(msg.ProposalPol)
	case *tmcons.Message_BlockPart:
		return MsgFromProto(msg.BlockPart)
	case *tmcons.Message_WitnessPart:
		return MsgFromProto(msg.WitnessPart)
	case *tmcons.Message_Vote:
		return MsgFromProto(msg.Vote)
	case *tmcons.Message_HasVote:
		return MsgFromProto(msg.HasVote)
	case *tmcons.Message_Commit:
		return MsgFromProto(msg.Commit)
	case *tmcons.Message_HasCommit:
		return MsgFromProto(msg.HasCommit)
	case *tmcons.Message_VoteSetMaj23:
		return MsgFromProto(msg.VoteSetMaj23)
	case *tmcons.Message_VoteSetBits:
		return MsgFromProto(msg.VoteSetBits)
	case *tmcons.Message_ProposerHeartbeat:
		return MsgFromProto(msg.ProposerHeartbeat)
	case *tmcons.Message_RoundSkipVote:
		return MsgFromProto(msg.RoundSkipVote)
	case *tmcons.Message_RoundSkipCertificate:
		return MsgFromProto(msg.RoundSkipCertificate)
	case *tmcons.Message_SeedShare:
		return MsgFromProto(msg.SeedShare)
	case *tmcons.Message_BlockSeed:
		return MsgFromProto(msg.BlockSeed)
	default:
		return nil, fmt.Errorf("%w: %T", ErrUnrecognizedMessage, msg)
	}
}

// MsgFromProto ...
func MsgFromProto(msg proto.Message) (Message, error) {
	if msg == nil {
		return nil, errors.New("consensus: nil message")
	}
	var pb Message

	switch msg := msg.(type) {
	case *tmcons.NewRoundStep:
		rs, err := tmmath.SafeConvertUint8(int64(msg.Step))
		// deny message based on possible overflow
		if err != nil {
			return nil, fmt.Errorf("denying message due to possible overflow: %w", err)
		}
		pb = &NewRoundStepMessage{
			Height:                msg.Height,
			Round:                 msg.Round,
			Step:                  cstypes.RoundStepType(rs),
			SecondsSinceStartTime: msg.SecondsSinceStartTime,
			LastCommitRound:       msg.LastCommitRound,
		}
	case *tmcons.NewValidBlock:
		pbPartSetHeader, err := types.PartSetHeaderFromProto(&msg.BlockPartSetHeader)
		if err != nil {
			return nil, fmt.Errorf("parts header to proto error: %w", err)
		}

		pbBits := new(bits.BitArray)
		err = pbBits.FromProto(msg.BlockParts)
		if err != nil {
			return nil, fmt.Errorf("parts to proto error: %w", err)
		}

		nvb := &NewValidBlockMessage{
			Height:             msg.Height,
			Round:              msg.Round,
			BlockPartSetHeader: *pbPartSetHeader,
			BlockParts:         pbBits,
			IsCommit:           msg.IsCommit,
		}
		if msg.WitnessPartSetHeader != nil {
			if nvb.WitnessPartSetHeader, err = types.PartSetHeaderFromProto(msg.WitnessPartSetHeader); err != nil {
				return nil, fmt.Errorf("witness parts header to proto error: %w", err)
			}
		}
		if msg.WitnessParts != nil {
			nvb.WitnessParts = new(bits.BitArray)
			if err = nvb.WitnessParts.FromProto(msg.WitnessParts); err != nil {
				return nil, fmt.Errorf("witness parts to proto error: %w", err)
			}
		}
		pb = nvb
	case *tmcons.Proposal:
		pbP, err := types.ProposalFromProto(&msg.Proposal)
		if err != nil {
			return nil, fmt.Errorf("proposal msg to proto error: %w", err)
		}

		pb = &ProposalMessage{
			Proposal: pbP,
		}
	case *tmcons.ProposalPOL:
		pbBits := new(bits.BitArray)
		err := pbBits.FromProto(&msg.ProposalPol)
		if err != nil {
			return nil, fmt.Errorf("proposal PoL to proto error: %w", err)
		}
		pb = &ProposalPOLMessage{
			Height:           msg.Height,
			ProposalPOLRound: msg.ProposalPolRound,
			ProposalPOL:      pbBits,
		}
	case *tmcons.BlockPart:
		parts, err := types.PartFromProto(&msg.Part)
		if err != nil {
			return nil, fmt.Errorf("blockpart msg to proto error: %w", err)
		}
		pb = &BlockPartMessage{
			Height: msg.Height,
			Round:  msg.Round,
			Part:   parts,
		}
	case *tmcons.WitnessPart:
		part, err := types.PartFromProto(&msg.Part)
		if err != nil {
			return nil, fmt.Errorf("witness part msg to proto error: %w", err)
		}
		pb = &WitnessPartMessage{
			Height: msg.Height,
			Round:  msg.Round,
			Part:   part,
		}
	case *tmcons.Vote:
		// Vote validation will be handled in the vote message ValidateBasic
		// call below.
		vote, err := types.VoteFromProto(msg.Vote)
		if err != nil {
			return nil, fmt.Errorf("vote msg to proto error: %w", err)
		}

		pb = &VoteMessage{
			Vote: vote,
		}
	case *tmcons.HasVote:
		pb = &HasVoteMessage{
			Height: msg.Height,
			Round:  msg.Round,
			Type:   msg.Type,
			Index:  msg.Index,
		}
	case *tmcons.Commit:
		commit, err := types.CommitFromProto(msg.Commit)
		if err != nil {
			return nil, fmt.Errorf("commit msg to proto error: %w", err)
		}

		pb = &CommitMessage{
			Commit: commit,
		}
	case *tmcons.HasCommit:
		pb = &HasCommitMessage{
			Height: msg.Height,
			Round:  msg.Round,
		}
	case *tmcons.VoteSetMaj23:
		bi, err := types.BlockIDFromProto(&msg.BlockID)
		if err != nil {
			return nil, fmt.Errorf("voteSetMaj23 msg to proto error: %w", err)
		}
		pb = &VoteSetMaj23Message{
			Height:  msg.Height,
			Round:   msg.Round,
			Type:    msg.Type,
			BlockID: *bi,
		}
	case *tmcons.VoteSetBits:
		bi, err := types.BlockIDFromProto(&msg.BlockID)
		if err != nil {
			return nil, fmt.Errorf("block ID to proto error: %w", err)
		}
		bits := new(bits.BitArray)
		err = bits.FromProto(&msg.Votes)
		if err != nil {
			return nil, fmt.Errorf("votes to proto error: %w", err)
		}

		pb = &VoteSetBitsMessage{
			Height:  msg.Height,
			Round:   msg.Round,
			Type:    msg.Type,
			BlockID: *bi,
			Votes:   bits,
		}
	case *tmcons.ProposerHeartbeat:
		hb, err := types.ProposerHeartbeatFromProto(&msg.Heartbeat)
		if err != nil {
			return nil, fmt.Errorf("%w: proposer heartbeat: %w", errMalformedLivenessMessage, err)
		}
		pb = &ProposerHeartbeatMessage{
			Heartbeat: hb,
		}
	case *tmcons.RoundSkipVote:
		vote, err := types.RoundSkipVoteFromProto(&msg.Vote)
		if err != nil {
			return nil, fmt.Errorf("%w: round skip vote: %w", errMalformedLivenessMessage, err)
		}
		pb = &RoundSkipVoteMessage{
			Vote: vote,
		}
	case *tmcons.RoundSkipCertificate:
		certificate, err := types.RoundSkipCertificateFromProto(&msg.Certificate)
		if err != nil {
			return nil, fmt.Errorf("%w: round skip certificate: %w", errMalformedLivenessMessage, err)
		}
		pb = &RoundSkipCertificateMessage{
			Certificate: certificate,
		}
	case *tmcons.SeedShare:
		share, err := types.SeedShareFromProto(&msg.Share)
		if err != nil {
			return nil, fmt.Errorf("%w: seed share: %w", errMalformedLivenessMessage, err)
		}
		pb = &SeedShareMessage{Share: share}
	case *tmcons.BlockSeed:
		seed, err := types.BlockSeedFromProto(&msg.Seed)
		if err != nil {
			return nil, fmt.Errorf("%w: block seed: %w", errMalformedLivenessMessage, err)
		}
		pb = &BlockSeedMessage{Seed: seed, QuorumHash: msg.QuorumHash}
	default:
		return nil, fmt.Errorf("%w: %T", ErrUnrecognizedMessage, msg)
	}

	if err := pb.ValidateBasic(); err != nil {
		switch pb.(type) {
		case *ProposerHeartbeatMessage, *RoundSkipVoteMessage, *RoundSkipCertificateMessage,
			*SeedShareMessage, *BlockSeedMessage:
			return nil, fmt.Errorf("%w: %w", errMalformedLivenessMessage, err)
		}
		return nil, err
	}

	return pb, nil
}

// errMalformedLivenessMessage is returned for a proposer heartbeat, round skip
// vote or certificate, seed share or block seed from a peer that cannot be
// decoded or fails its basic checks. Any peer can send one for nothing, so it is
// floodable (see isPeerFloodableError).
var errMalformedLivenessMessage = errors.New("malformed liveness message")

// WALToProto takes a WAL message and return a proto walMessage and error.
func WALToProto(msg WALMessage) (*tmcons.WALMessage, error) {
	var pb tmcons.WALMessage

	switch msg := msg.(type) {
	case types.EventDataRoundState:
		pb = tmcons.WALMessage{
			Sum: &tmcons.WALMessage_EventDataRoundState{
				EventDataRoundState: &tmproto.EventDataRoundState{
					Height: msg.Height,
					Round:  msg.Round,
					Step:   msg.Step,
				},
			},
		}
	case msgInfo:
		consMsg, err := MsgToProto(msg.Msg)
		if err != nil {
			return nil, err
		}
		pb = tmcons.WALMessage{
			Sum: &tmcons.WALMessage_MsgInfo{
				MsgInfo: &tmcons.MsgInfo{
					Msg:    *consMsg,
					PeerID: string(msg.PeerID),
				},
			},
		}

	case timeoutInfo:
		pb = tmcons.WALMessage{
			Sum: &tmcons.WALMessage_TimeoutInfo{
				TimeoutInfo: &tmcons.TimeoutInfo{
					Duration: msg.Duration,
					Height:   msg.Height,
					Round:    msg.Round,
					Step:     uint32(msg.Step),
				},
			},
		}

	case EndHeightMessage:
		pb = tmcons.WALMessage{
			Sum: &tmcons.WALMessage_EndHeight{
				EndHeight: &tmcons.EndHeight{
					Height: msg.Height,
				},
			},
		}

	default:
		return nil, fmt.Errorf("to proto: wal message not recognized: %T", msg)
	}

	return &pb, nil
}

// WALFromProto takes a proto wal message and return a consensus walMessage and
// error.
func WALFromProto(msg *tmcons.WALMessage) (WALMessage, error) {
	if msg == nil {
		return nil, errors.New("nil WAL message")
	}

	var pb WALMessage

	switch msg := msg.Sum.(type) {
	case *tmcons.WALMessage_EventDataRoundState:
		pb = types.EventDataRoundState{
			Height: msg.EventDataRoundState.Height,
			Round:  msg.EventDataRoundState.Round,
			Step:   msg.EventDataRoundState.Step,
		}

	case *tmcons.WALMessage_MsgInfo:
		walMsg, err := MsgFromProtoMsg(&msg.MsgInfo.Msg)
		if err != nil {
			return nil, fmt.Errorf("msgInfo from proto error: %w", err)
		}
		pb = msgInfo{
			Msg:    walMsg,
			PeerID: types.NodeID(msg.MsgInfo.PeerID),
		}

	case *tmcons.WALMessage_TimeoutInfo:
		tis, err := tmmath.SafeConvertUint8(int64(msg.TimeoutInfo.Step))
		// deny message based on possible overflow
		if err != nil {
			return nil, fmt.Errorf("denying message due to possible overflow: %w", err)
		}

		pb = timeoutInfo{
			Duration: msg.TimeoutInfo.Duration,
			Height:   msg.TimeoutInfo.Height,
			Round:    msg.TimeoutInfo.Round,
			Step:     cstypes.RoundStepType(tis),
		}

		return pb, nil

	case *tmcons.WALMessage_EndHeight:
		pb := EndHeightMessage{
			Height: msg.EndHeight.Height,
		}

		return pb, nil

	default:
		return nil, fmt.Errorf("from proto: wal message not recognized: %T", msg)
	}

	return pb, nil
}
