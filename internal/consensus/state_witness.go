package consensus

import (
	"errors"
	"fmt"
	"io"

	"github.com/cosmos/gogoproto/proto"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// ErrInvalidCommittedBlock means that +2/3 of the validators committed a block
// whose sidecar is not valid. The node cannot apply the block and stops.
var ErrInvalidCommittedBlock = errors.New("committed block is invalid")

// witnessRulesAt reports whether the rules of segregated witness apply to a
// message for height. Only the parameters of the node's own height are known,
// and messages for other heights are not acted on, so these are the only ones
// read. Below CONSENSUS_VERSION_3 a node sees proposals, blocks and witness
// parts as earlier releases do: it ignores the witness fields and does not
// recognize witness parts.
func witnessRulesAt(stateData *StateData, height int64) bool {
	return height == stateData.Height && stateData.state.ConsensusParams.Version.SegregatedWitnessEnabled()
}

// receivedProposal returns proposal as the rules in force at its height read
// it: without its witness part set header where witnessRulesAt does not hold.
func receivedProposal(stateData *StateData, proposal *types.Proposal) *types.Proposal {
	if proposal == nil || proposal.WitnessPartSetHeader == nil || witnessRulesAt(stateData, proposal.Height) {
		return proposal
	}
	legacy := *proposal
	legacy.WitnessPartSetHeader = nil
	return &legacy
}

// receivedBlockFromBytes decodes a block assembled from parts at the node's
// height, as the rules in force there read it: below CONSENSUS_VERSION_3 its
// witness part set header is skipped unparsed, as earlier releases skip it.
func receivedBlockFromBytes(stateData *StateData, bz []byte) (*types.Block, error) {
	pb := new(tmproto.Block)
	if !witnessRulesAt(stateData, stateData.Height) {
		if err := pb.UnmarshalLegacy(bz); err != nil {
			return nil, err
		}
		return types.BlockFromProto(pb)
	}
	if err := proto.Unmarshal(bz, pb); err != nil {
		return nil, err
	}
	return types.BlockFromProto(pb)
}

// witnessHeadersEqual reports whether two witness part set headers are equal,
// both absent included.
func witnessHeadersEqual(a, b *types.PartSetHeader) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equals(*b)
}

// collectProposalWitness starts collecting the sidecar a verified proposal
// names, unless parts for the same header are under way or the assembled
// block has fixed the sidecar already. The header has been checked against
// its bounds.
func collectProposalWitness(rs *cstypes.RoundState, header types.PartSetHeader) {
	if w := rs.ProposalWitness; w.Holds(header) || (w != nil && w.FromBlock) {
		return
	}
	rs.ProposalWitness = &cstypes.BlockWitness{Header: header, Parts: types.NewPartSetFromHeader(header)}
}

// adoptBlockWitness points the round's sidecar at the one the assembled
// ProposalBlock commits to: the parts collected for that header are kept,
// any others dropped. A block whose commitment is not valid gets the invalid
// verdict at once, with nothing allocated for it.
func (s *StateData) adoptBlockWitness() {
	block := s.ProposalBlock
	header := block.WitnessPartSetHeader
	if err := block.ValidateWitnessCommitment(s.state.ConsensusParams); err != nil {
		var witnessHeader types.PartSetHeader
		if header != nil {
			witnessHeader = *header
		}
		s.ProposalWitness = &cstypes.BlockWitness{
			Header:    witnessHeader,
			Verdict:   cstypes.WitnessInvalid,
			FromBlock: true,
			Fault:     err,
		}
		return
	}
	if header == nil {
		s.ProposalWitness = nil
		return
	}
	w := s.ProposalWitness
	if w.Holds(*header) {
		adopted := *w
		adopted.FromBlock = true
		s.updateProposalWitness(&adopted)
	} else {
		s.ProposalWitness = &cstypes.BlockWitness{Header: *header, Parts: types.NewPartSetFromHeader(*header), FromBlock: true}
	}
	s.validateSidecar()
}

// validateSidecar checks the sidecar against ProposalBlock once both are held,
// whichever arrived last.
func (s *StateData) validateSidecar() {
	w := s.ProposalWitness
	if w == nil || w.Verdict != cstypes.WitnessCollecting || !w.FromBlock || w.Parts == nil || !w.Parts.IsComplete() ||
		s.ProposalBlock == nil || s.ProposalBlock.WitnessPartSetHeader == nil ||
		!w.Header.Equals(*s.ProposalBlock.WitnessPartSetHeader) {
		return
	}
	sidecar, err := io.ReadAll(w.Parts.GetReader())
	if err == nil {
		_, err = types.ValidateWitnessData(s.ProposalBlock.Txs, sidecar, s.state.ConsensusParams.Block.MaxWitnessBytes)
	}
	if err != nil {
		s.updateProposalWitness(w.With(cstypes.WitnessInvalid, fmt.Errorf("read or validate sidecar: %w", err)))
		return
	}
	s.updateProposalWitness(w.With(cstypes.WitnessValid, nil))
}

// updateProposalWitness replaces ProposalWitness with w, a newer value of the
// same sidecar, and so too in the valid and locked slots that share it.
func (s *StateData) updateProposalWitness(w *cstypes.BlockWitness) {
	old := s.ProposalWitness
	if old != nil && s.ValidWitness == old {
		s.ValidWitness = w
	}
	if old != nil && s.LockedWitness == old {
		s.LockedWitness = w
	}
	s.ProposalWitness = w
}

// proposalWitnessFor returns the verdict the round holds for ProposalBlock's
// witness commitment: nil when the block has none and needs none, or when it
// is not held.
func (s *StateData) proposalWitnessFor() *cstypes.BlockWitness {
	return blockWitness(s.ProposalBlock, s.ProposalWitness)
}

// blockWitness returns w when it is the sidecar block commits to, or an
// invalid-commitment verdict recorded for a block missing its witness header.
func blockWitness(block *types.Block, w *cstypes.BlockWitness) *cstypes.BlockWitness {
	if block == nil || w == nil {
		return nil
	}
	if block.WitnessPartSetHeader == nil {
		if w.FromBlock && w.Verdict == cstypes.WitnessInvalid && w.Header.IsZero() {
			return w
		}
		return nil
	}
	if !w.Holds(*block.WitnessPartSetHeader) {
		return nil
	}
	return w
}

var (
	// errSidecarNotHeld means that ProposalBlock has a sidecar that the round
	// does not hold, or has not validated yet.
	errSidecarNotHeld = errors.New("witness sidecar of the block is not held")
	// errSidecarInvalid means that the sidecar of ProposalBlock makes the block
	// invalid.
	errSidecarInvalid = errors.New("witness sidecar of the block is invalid")
)

// blockWitnesses returns the sidecar to process rs.ProposalBlock with. In
// consensus a block with a sidecar is processed only with its valid sidecar,
// never with its witnesses omitted: errSidecarNotHeld until it is held and
// valid, and errSidecarInvalid when it is invalid.
func blockWitnesses(rs *cstypes.RoundState) (sm.BlockWitnesses, error) {
	block := rs.ProposalBlock
	if block == nil {
		return sm.BlockWitnesses{}, nil
	}
	w := blockWitness(block, rs.ProposalWitness)
	if w != nil && w.Verdict == cstypes.WitnessInvalid {
		return sm.BlockWitnesses{}, fmt.Errorf("%w: %w", errSidecarInvalid, w.Fault)
	}
	if block.WitnessPartSetHeader == nil {
		return sm.BlockWitnesses{}, nil
	}
	if w == nil || w.Verdict == cstypes.WitnessCollecting {
		return sm.BlockWitnesses{}, errSidecarNotHeld
	}
	return sm.BlockWitnesses{Parts: w.Parts}, nil
}

// sidecarReady reports whether rs.ProposalBlock has no sidecar, or one the
// round holds and validated.
func sidecarReady(rs *cstypes.RoundState) bool {
	_, err := blockWitnesses(rs)
	return err == nil
}

// haltOnInvalidCommittedBlock stops the node when ProposalBlock, which +2/3
// of the validators committed, has a sidecar found invalid under the block's
// own header. Such a block is never applied, and never processed with its
// witnesses omitted instead.
func (s *StateData) haltOnInvalidCommittedBlock() {
	w := s.proposalWitnessFor()
	if w == nil || w.Verdict != cstypes.WitnessInvalid || !w.FromBlock {
		return
	}
	blockID := s.ProposalBlock.BlockID(s.ProposalBlockParts)
	if !s.commitsTo(blockID) {
		return
	}
	haltOnInvalidCommittedBlock(s.logger, s.Height, blockID, w.Header, w.Fault)
}

// commitsTo reports whether the round holds a verified commit, or +2/3
// precommits of its commit round, for blockID.
func (s *StateData) commitsTo(blockID types.BlockID) bool {
	if s.Commit != nil && s.Commit.Height == s.Height && s.Commit.BlockID.Equals(blockID) {
		return true
	}
	if s.CommitRound < 0 || s.Votes == nil {
		return false
	}
	committed, ok := s.Votes.Precommits(s.CommitRound).TwoThirdsMajority()
	return ok && committed.Equals(blockID)
}

// haltOnInvalidCommittedBlock reports that the signers committed an invalid
// block and panics, which stops consensus. The report names the block and
// the kind of fault, and no byte of the sidecar.
func haltOnInvalidCommittedBlock(
	logger log.Logger,
	height int64,
	blockID types.BlockID,
	witnessHeader types.PartSetHeader,
	fault error,
) {
	kind := witnessFaultKind(fault)
	logger.Error("+2/3 of the validators committed a block whose witness sidecar is invalid; stopping",
		"height", height, "block_id", blockID, "witness_part_set_header", witnessHeader, "fault", kind)
	panic(fmt.Errorf("%w: height %d, block %v, witness part set header %v: %s",
		ErrInvalidCommittedBlock, height, blockID, witnessHeader, kind))
}

// witnessFaultKind names the kind of fault without the details, which can
// quote bytes of the sidecar.
func witnessFaultKind(fault error) string {
	switch {
	case errors.Is(fault, sm.ErrBlockRejected):
		return "the application rejected the block with its witnesses"
	case errors.Is(fault, types.ErrInvalidWitnessCommitment):
		return "invalid witness commitment"
	case errors.Is(fault, types.ErrNonCanonicalWitnessData):
		return "non-canonical sidecar encoding"
	case errors.Is(fault, types.ErrMalformedWitnessPair):
		return "a witness does not match its transaction"
	default:
		return "invalid sidecar"
	}
}
