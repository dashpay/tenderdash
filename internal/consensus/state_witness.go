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
// names, reusing a complete, validated sidecar already held for blockID and
// header in the valid or locked slot, or resuming parts already collected for
// that assembled block when no verified verdict is held. Nothing changes if
// the assembled block has fixed the sidecar already. The header has been
// checked against its bounds.
func collectProposalWitness(rs *cstypes.RoundState, blockID types.BlockID, header types.PartSetHeader) {
	if w := rs.ProposalWitness; w != nil && w.FromBlock {
		return
	}
	if reused := reusableBlockWitness(rs, blockID, header); reused != nil {
		rs.ProposalWitness = reused
		return
	}
	if w := rs.ProposalWitness; w.Holds(header) {
		if w.Verdict == cstypes.WitnessCollecting && w.Parts != nil &&
			retainedInvalidBlockWitness(rs, blockID, header) == nil {
			mergeRetainedCollectingParts(rs, blockID, header, w.Parts)
		}
		return
	}
	parts := types.NewPartSetFromHeader(header)
	if retainedInvalidBlockWitness(rs, blockID, header) == nil {
		mergeRetainedCollectingParts(rs, blockID, header, parts)
	}
	rs.ProposalWitness = &cstypes.BlockWitness{Header: header, Parts: parts}
}

// adoptBlockWitness points the round's sidecar at the one the assembled
// ProposalBlock commits to: a verified valid sidecar already held for this
// block in the valid or locked slot is reused first, otherwise a block-backed
// invalid verdict retained in those slots for the same block and commitment is
// restored, otherwise parts collected for that header — together with any
// block-backed collecting parts retained for the same block and commitment —
// are kept and any others dropped. A block whose commitment is not valid gets
// the invalid verdict at once, with nothing allocated for it. It reports
// whether it began collecting a sidecar, which peers then have to be told of.
func (s *StateData) adoptBlockWitness() bool {
	block := s.ProposalBlock
	if block == nil || !witnessRulesAt(s, s.Height) {
		s.ProposalWitness = nil
		return false
	}
	header := block.WitnessPartSetHeader
	if err := block.ValidateWitnessCommitment(s.state.ConsensusParams); err != nil {
		var witnessHeader types.PartSetHeader
		if header != nil {
			witnessHeader = *header
		}
		invalid := &cstypes.BlockWitness{
			Header:    witnessHeader,
			Verdict:   cstypes.WitnessInvalid,
			FromBlock: true,
			Fault:     err,
		}
		s.ProposalWitness = invalid
		s.syncBlockWitnessSlots(invalid)
		return false
	}
	if header == nil {
		s.ProposalWitness = nil
		return false
	}
	if s.ProposalBlockParts != nil {
		blockID := block.BlockID(s.ProposalBlockParts)
		if reused := reusableBlockWitness(&s.RoundState, blockID, *header); reused != nil {
			s.updateProposalWitness(reused)
			return false
		}
		if verifiedValidWitness(block, s.ProposalWitness) == nil {
			if invalid := retainedInvalidBlockWitness(&s.RoundState, blockID, *header); invalid != nil {
				s.updateProposalWitness(invalid)
				return false
			}
		}
	}
	w := s.ProposalWitness
	created := !w.Holds(*header)
	if !created {
		adopted := *w
		adopted.FromBlock = true
		if adopted.Verdict == cstypes.WitnessCollecting {
			if adopted.Parts == nil || !adopted.Parts.HasHeader(*header) {
				adopted.Parts = types.NewPartSetFromHeader(*header)
			}
			if s.ProposalBlockParts != nil {
				mergeRetainedCollectingParts(&s.RoundState, block.BlockID(s.ProposalBlockParts), *header, adopted.Parts)
			}
		}
		s.updateProposalWitness(&adopted)
	} else {
		parts := types.NewPartSetFromHeader(*header)
		if s.ProposalBlockParts != nil {
			mergeRetainedCollectingParts(&s.RoundState, block.BlockID(s.ProposalBlockParts), *header, parts)
		}
		adopted := &cstypes.BlockWitness{Header: *header, Parts: parts, FromBlock: true}
		s.ProposalWitness = adopted
		s.syncBlockWitnessSlots(adopted)
	}
	s.validateSidecar()
	return created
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
// same sidecar, and refreshes matching valid and locked slots.
func (s *StateData) updateProposalWitness(w *cstypes.BlockWitness) {
	old := s.ProposalWitness
	if old != nil && s.ValidWitness == old {
		s.ValidWitness = w
	}
	if old != nil && s.LockedWitness == old {
		s.LockedWitness = w
	}
	s.ProposalWitness = w
	s.syncBlockWitnessSlots(w)
}

// syncBlockWitnessSlots propagates a block-backed witness w for ProposalBlock
// to ValidWitness and LockedWitness whenever the slot holds the same block and
// commitment, even across rounds where object identity differs.
func (s *StateData) syncBlockWitnessSlots(w *cstypes.BlockWitness) {
	if w == nil || !witnessRulesAt(s, s.Height) || s.ProposalBlock == nil || s.ProposalBlockParts == nil {
		return
	}
	blockID := s.ProposalBlock.BlockID(s.ProposalBlockParts)
	if s.ValidBlockParts != nil && s.ValidBlockHasID(blockID) {
		s.ValidWitness = refreshSlotWitness(s.ValidBlock, s.ValidWitness, w)
	}
	if s.LockedBlockParts != nil && s.LockedBlockHasID(blockID) {
		s.LockedWitness = refreshSlotWitness(s.LockedBlock, s.LockedWitness, w)
	}
}

// refreshSlotWitness returns candidate when it is a block-backed witness for
// block that upgrades current, and current otherwise. Verified valid and
// invalid verdicts are never downgraded.
func refreshSlotWitness(block *types.Block, current, candidate *cstypes.BlockWitness) *cstypes.BlockWitness {
	if w := verifiedValidWitness(block, candidate); w != nil {
		return w
	}
	if verifiedValidWitness(block, current) != nil {
		return current
	}
	if w := verifiedInvalidWitness(block, candidate); w != nil {
		return w
	}
	if verifiedInvalidWitness(block, current) != nil {
		return current
	}
	if w := retainedCollectingWitness(block, candidate); w != nil {
		if prev := retainedCollectingWitness(block, current); prev != nil {
			mergePartSetParts(w.Parts, prev.Parts)
		}
		return w
	}
	return current
}

// verifiedValidWitness returns w when it is a complete, validated sidecar for
// block's witness commitment.
func verifiedValidWitness(block *types.Block, w *cstypes.BlockWitness) *cstypes.BlockWitness {
	if block == nil || block.WitnessPartSetHeader == nil {
		return nil
	}
	w = blockWitness(block, w)
	if w == nil || !w.FromBlock || w.Verdict != cstypes.WitnessValid ||
		w.Parts == nil || !w.Parts.IsComplete() || !w.Parts.HasHeader(*block.WitnessPartSetHeader) {
		return nil
	}
	return w
}

// verifiedInvalidWitness returns w when it is a block-verified invalid verdict
// for block.
func verifiedInvalidWitness(block *types.Block, w *cstypes.BlockWitness) *cstypes.BlockWitness {
	w = blockWitness(block, w)
	if w == nil || !w.FromBlock || w.Verdict != cstypes.WitnessInvalid {
		return nil
	}
	return w
}

// reusableBlockWitnessForID returns a complete, validated sidecar held in the
// valid or locked slot for blockID, or nil when neither slot holds one.
func reusableBlockWitnessForID(rs *cstypes.RoundState, blockID types.BlockID) *cstypes.BlockWitness {
	if rs.ValidBlockParts != nil && rs.ValidBlockHasID(blockID) {
		if w := verifiedValidWitness(rs.ValidBlock, rs.ValidWitness); w != nil {
			return w
		}
	}
	if rs.LockedBlockParts != nil && rs.LockedBlockHasID(blockID) {
		if w := verifiedValidWitness(rs.LockedBlock, rs.LockedWitness); w != nil {
			return w
		}
	}
	return nil
}

// reusableBlockWitness returns a complete, validated sidecar held in the valid
// or locked slot for blockID and header, or nil when neither slot holds one.
func reusableBlockWitness(rs *cstypes.RoundState, blockID types.BlockID, header types.PartSetHeader) *cstypes.BlockWitness {
	if w := reusableBlockWitnessForID(rs, blockID); w != nil && w.Holds(header) {
		return w
	}
	return nil
}

// retainedInvalidBlockWitness returns a block-backed invalid verdict held in
// the valid or locked slot for blockID and header, or nil when neither slot
// holds one.
func retainedInvalidBlockWitness(
	rs *cstypes.RoundState,
	blockID types.BlockID,
	header types.PartSetHeader,
) *cstypes.BlockWitness {
	if rs.ValidBlockParts != nil && rs.ValidBlockHasID(blockID) &&
		rs.ValidBlock.WitnessPartSetHeader != nil && rs.ValidBlock.WitnessPartSetHeader.Equals(header) {
		if w := verifiedInvalidWitness(rs.ValidBlock, rs.ValidWitness); w != nil && w.Holds(header) {
			return w
		}
	}
	if rs.LockedBlockParts != nil && rs.LockedBlockHasID(blockID) &&
		rs.LockedBlock.WitnessPartSetHeader != nil && rs.LockedBlock.WitnessPartSetHeader.Equals(header) {
		if w := verifiedInvalidWitness(rs.LockedBlock, rs.LockedWitness); w != nil && w.Holds(header) {
			return w
		}
	}
	return nil
}

// retainedCollectingWitness returns w when it is a block-backed collecting
// sidecar for block's witness commitment with parts matching its header.
func retainedCollectingWitness(block *types.Block, w *cstypes.BlockWitness) *cstypes.BlockWitness {
	if block == nil || block.WitnessPartSetHeader == nil {
		return nil
	}
	w = blockWitness(block, w)
	if w == nil || !w.FromBlock || w.Verdict != cstypes.WitnessCollecting ||
		w.Parts == nil || !w.Parts.HasHeader(*block.WitnessPartSetHeader) {
		return nil
	}
	return w
}

// mergeRetainedCollectingParts copies parts from any block-backed
// WitnessCollecting sidecar retained in the valid or locked slot for blockID
// and header into dst.
func mergeRetainedCollectingParts(
	rs *cstypes.RoundState,
	blockID types.BlockID,
	header types.PartSetHeader,
	dst *types.PartSet,
) {
	if dst == nil || !dst.HasHeader(header) {
		return
	}
	for _, parts := range retainedCollectingParts(rs, blockID, header) {
		mergePartSetParts(dst, parts)
	}
}

// retainProposalWitnessParts saves progress made before the block was reassembled.
func retainProposalWitnessParts(rs *cstypes.RoundState) {
	w := rs.ProposalWitness
	if rs.Proposal == nil || w == nil || w.FromBlock || w.Verdict != cstypes.WitnessCollecting ||
		rs.Proposal.WitnessPartSetHeader == nil || !w.Holds(*rs.Proposal.WitnessPartSetHeader) {
		return
	}
	for _, parts := range retainedCollectingParts(rs, rs.Proposal.BlockID, w.Header) {
		mergePartSetParts(parts, w.Parts)
	}
}

// retainedCollectingParts returns the collecting part sets bound to this block and commitment.
func retainedCollectingParts(rs *cstypes.RoundState, blockID types.BlockID, header types.PartSetHeader) [2]*types.PartSet {
	var parts [2]*types.PartSet
	if rs.ValidBlockParts != nil && rs.ValidBlockHasID(blockID) {
		if w := retainedCollectingWitness(rs.ValidBlock, rs.ValidWitness); w != nil && w.Holds(header) {
			parts[0] = w.Parts
		}
	}
	if rs.LockedBlockParts != nil && rs.LockedBlockHasID(blockID) {
		if w := retainedCollectingWitness(rs.LockedBlock, rs.LockedWitness); w != nil && w.Holds(header) {
			parts[1] = w.Parts
		}
	}
	return parts
}

// mergePartSetParts copies any canonically sized parts present in src and
// missing from dst when both share the same header.
func mergePartSetParts(dst, src *types.PartSet) {
	if dst == nil || src == nil || dst == src || !dst.HasHeader(src.Header()) {
		return
	}
	header := dst.Header()
	for i := 0; i < int(src.Total()); i++ {
		if dst.GetPart(i) != nil {
			continue
		}
		if part := src.GetPart(i); part != nil && types.ValidateWitnessPartLength(header, part) == nil {
			_, _ = dst.AddPart(part)
		}
	}
}

// validBlockWitnessForCreate returns a complete, validated sidecar held for
// rs.ValidBlock, checking the valid slot first and then a matching locked slot.
func validBlockWitnessForCreate(rs *cstypes.RoundState) *cstypes.BlockWitness {
	if w := verifiedValidWitness(rs.ValidBlock, rs.ValidWitness); w != nil {
		return w
	}
	if rs.ValidBlock != nil && rs.ValidBlockParts != nil && rs.ValidBlock.WitnessPartSetHeader != nil {
		return reusableBlockWitness(rs, rs.ValidBlock.BlockID(rs.ValidBlockParts), *rs.ValidBlock.WitnessPartSetHeader)
	}
	return nil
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
