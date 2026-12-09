package types

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/rs/zerolog"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/libs/protoio"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

var (
	ErrInvalidBlockPartSignature = errors.New("error invalid block part signature")
	ErrInvalidBlockPartHash      = errors.New("error invalid block part hash")
)

// Proposal defines a block proposal for the consensus.
// It refers to the block by BlockID field.
// It must be signed by the correct proposer for the given Height/Round
// to be considered valid. It may depend on votes from a previous round,
// a so-called Proof-of-Lock (POL) round, as noted in the POLRound.
// If POLRound >= 0, then BlockID corresponds to the block that is locked in POLRound.
type Proposal struct {
	Type      tmproto.SignedMsgType
	Height    int64     `json:"height,string"`
	Round     int32     `json:"round"`     // there can not be greater than 2_147_483_647 rounds
	POLRound  int32     `json:"pol_round"` // -1 if null.
	BlockID   BlockID   `json:"block_id"`
	Timestamp time.Time `json:"timestamp"`
	Signature []byte    `json:"signature"`

	// dash fields
	CoreChainLockedHeight uint32 `json:"core_height"`
	CoreChainLockUpdate   *CoreChainLock
	// WitnessPartSetHeader equals Block.WitnessPartSetHeader of the proposed
	// block and is signed with the proposal. Decoding keeps it without
	// validating it; consensus ignores it on a proposal received for a height
	// below CONSENSUS_VERSION_3.
	WitnessPartSetHeader *PartSetHeader `json:"witness_part_set_header,omitempty"`
}

// NewProposal returns a new Proposal.
// If there is no POLRound, polRound should be -1.
func NewProposal(height int64, coreChainLockedHeight uint32, round int32, polRound int32, blockID BlockID, ts time.Time) *Proposal {
	return &Proposal{
		Type:      tmproto.ProposalType,
		Height:    height,
		Round:     round,
		BlockID:   blockID,
		POLRound:  polRound,
		Timestamp: tmtime.Canonical(ts),

		CoreChainLockedHeight: coreChainLockedHeight,
	}
}

// ValidateBasic performs basic validation.
func (p *Proposal) ValidateBasic() error {
	if p.Type != tmproto.ProposalType {
		return errors.New("invalid Type")
	}
	if p.Height < 0 {
		return errors.New("negative Height")
	}
	if p.CoreChainLockedHeight == math.MaxUint32 {
		return errors.New("core height not set")
	}
	if p.Round < 0 {
		return errors.New("negative Round")
	}
	if p.POLRound < -1 {
		return errors.New("negative POLRound (exception: -1)")
	}
	if err := p.BlockID.ValidateBasic(); err != nil {
		return fmt.Errorf("wrong BlockID: %w", err)
	}
	// ValidateBasic above would pass even if the BlockID was empty:
	if !p.BlockID.IsComplete() {
		return fmt.Errorf("expected a complete, non-empty BlockID, got: %v", p.BlockID)
	}
	if p.CoreChainLockUpdate != nil {
		err := p.CoreChainLockUpdate.ValidateBasic()
		if err != nil {
			return err
		}
	}
	if len(p.Signature) == 0 {
		return errors.New("signature is missing")
	}

	if len(p.Signature) > SignatureSize {
		return fmt.Errorf("signature is too big (max: %d)", SignatureSize)
	}
	return nil
}

// CheckTimely validates that the block timestamp is 'timely' according to the proposer-based timestamp algorithm.
// To evaluate if a block is timely, its timestamp is compared to the local time of the validator along with the
// configured Precision and MsgDelay parameters.
// Specifically, a proposed block timestamp is considered timely if it is satisfies the following inequalities:
//
// localtime >= proposedBlockTime - Precision
// localtime <= proposedBlockTime + MsgDelay + Precision
//
// For more information on the meaning of 'timely', see the proposer-based timestamp specification:
// https://github.com/dashpay/tenderdash/tree/master/spec/consensus/proposer-based-timestamp
//
// NOTE: by definition, at initial height, recvTime MUST be genesis time.
//
// # Returns
//
// 0: timely
// -1: too early
// 1: too late
func (p *Proposal) CheckTimely(recvTime time.Time, sp SynchronyParams, round int32) int {
	return checkTimely(p.Timestamp, recvTime, sp, round)
}

// String returns a string representation of the Proposal.
//
// 1. height
// 2. round
// 3. block ID
// 4. POL round
// 5. first 6 bytes of signature
// 6. timestamp
//
// See BlockID#String.
func (p *Proposal) String() string {
	if p == nil {
		return "Proposal{nil}"
	}
	return fmt.Sprintf("Proposal{%v/%v (%v, %v) %X @ %s}",
		p.Height,
		p.Round,
		p.BlockID,
		p.POLRound,
		tmbytes.Fingerprint(p.Signature),
		CanonicalTime(p.Timestamp))
}

// MarshalZerologObject implements zerolog.LogObjectMarshaler
func (p *Proposal) MarshalZerologObject(e *zerolog.Event) {
	if p == nil {
		return
	}

	e.Int64("height", p.Height)
	e.Int32("round", p.Round)
	e.Str("block_id", p.BlockID.String())
	e.Int32("pol_round", p.POLRound)
	e.Str("signature", tmbytes.HexBytes(p.Signature).String())
	e.Str("timestamp", CanonicalTime(p.Timestamp))
}

// SetCoreChainLockUpdate sets CoreChainLock to Proposal.CoreChainLockUpdate field
func (p *Proposal) SetCoreChainLockUpdate(coreChainLock *CoreChainLock) {
	p.CoreChainLockUpdate = coreChainLock
}

// ProposalBlockSignBytes returns the proto-encoding of the canonicalized Proposal,
// for signing. Panics if the marshaling fails.
//
// The encoded Protobuf message is varint length-prefixed (using MarshalDelimited)
// for backwards-compatibility with the Amino encoding, due to e.g. hardware
// devices that rely on this encoding.
//
// See CanonicalizeProposal
func ProposalBlockSignBytes(chainID string, p *tmproto.Proposal) []byte {
	pb := CanonicalizeProposal(chainID, p)
	bz, err := protoio.MarshalDelimited(&pb)
	if err != nil {
		panic(err)
	}

	return bz
}

func ProposalBlockSignID(
	chainID string, p *tmproto.Proposal, quorumType btcjson.LLMQType, quorumHash crypto.QuorumHash,
) []byte {
	signBytes := ProposalBlockSignBytes(chainID, p)
	proposalMessageHash := sha256.Sum256(signBytes)

	proposalRequestID := ProposalRequestIDProto(p)

	signID := NewSignItemFromHash(quorumType, quorumHash, proposalRequestID, proposalMessageHash[:]).SignHash

	return signID
}

func ProposalRequestID(p *Proposal) []byte {
	requestIDMessage := []byte("dpproposal")
	heightByteArray := make([]byte, 8)
	binary.LittleEndian.PutUint64(heightByteArray, uint64(p.Height))
	roundByteArray := make([]byte, 4)
	binary.LittleEndian.PutUint32(roundByteArray, uint32(p.Round))

	requestIDMessage = append(requestIDMessage, heightByteArray...)
	requestIDMessage = append(requestIDMessage, roundByteArray...)

	hash := sha256.Sum256(requestIDMessage)
	return hash[:]
}

func ProposalRequestIDProto(p *tmproto.Proposal) []byte {
	requestIDMessage := []byte("dpproposal")
	heightByteArray := make([]byte, 8)
	binary.LittleEndian.PutUint64(heightByteArray, uint64(p.Height))
	roundByteArray := make([]byte, 4)
	binary.LittleEndian.PutUint32(roundByteArray, uint32(p.Round))

	requestIDMessage = append(requestIDMessage, heightByteArray...)
	requestIDMessage = append(requestIDMessage, roundByteArray...)

	hash := sha256.Sum256(requestIDMessage)
	return hash[:]
}

// ToProto converts Proposal to protobuf
func (p *Proposal) ToProto() *tmproto.Proposal {
	if p == nil {
		return &tmproto.Proposal{}
	}
	pb := new(tmproto.Proposal)

	pb.BlockID = p.BlockID.ToProto()
	pb.Type = p.Type
	pb.Height = p.Height
	pb.CoreChainLockedHeight = p.CoreChainLockedHeight
	pb.CoreChainLockUpdate = p.CoreChainLockUpdate.ToProto()
	pb.Round = p.Round
	pb.PolRound = p.POLRound
	pb.Timestamp = p.Timestamp
	pb.Signature = p.Signature
	pb.WitnessPartSetHeader = witnessPartSetHeaderToProto(p.WitnessPartSetHeader)

	return pb
}

// FromProto sets a protobuf Proposal to the given pointer.
// It returns an error if the proposal is invalid.
func ProposalFromProto(pp *tmproto.Proposal) (*Proposal, error) {
	if pp == nil {
		return nil, errors.New("nil proposal")
	}

	p := new(Proposal)

	blockID, err := BlockIDFromProto(&pp.BlockID)
	if err != nil {
		return nil, err
	}

	p.BlockID = *blockID
	p.Type = pp.Type
	p.Height = pp.Height
	p.CoreChainLockedHeight = pp.CoreChainLockedHeight
	p.Round = pp.Round
	p.POLRound = pp.PolRound
	p.Timestamp = pp.Timestamp
	p.Signature = pp.Signature
	p.WitnessPartSetHeader = witnessPartSetHeaderFromProto(pp.WitnessPartSetHeader)

	return p, p.ValidateBasic()
}
