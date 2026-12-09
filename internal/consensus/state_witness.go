package consensus

import (
	"errors"
	"fmt"
	"io"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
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
// recognise witness parts.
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

// receivedBlockFromProto decodes a block assembled from parts at the node's
// height, as the rules in force there read it.
func receivedBlockFromProto(stateData *StateData, pb *tmproto.Block) (*types.Block, error) {
	if witnessRulesAt(stateData, stateData.Height) {
		return types.BlockFromProto(pb)
	}
	return types.ReceivedBlockFromProto(pb)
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
	if header == nil {
		s.ProposalWitness = nil
		return
	}
	w := s.ProposalWitness
	if err := block.ValidateWitnessCommitment(s.state.ConsensusParams); err != nil {
		s.ProposalWitness = &cstypes.BlockWitness{Header: *header, Verdict: cstypes.WitnessInvalid, FromBlock: true, Fault: err}
		return
	}
	if w.Holds(*header) {
		adopted := *w
		adopted.FromBlock = true
		s.ProposalWitness = &adopted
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
		s.ProposalWitness = w.With(cstypes.WitnessInvalid, fmt.Errorf("read or validate sidecar: %w", err))
		return
	}
	s.ProposalWitness = w.With(cstypes.WitnessValid, nil)
}

// proposalWitnessFor returns the verdict the round holds for the sidecar of
// ProposalBlock: nil when the block has none, or when it is not held.
func (s *StateData) proposalWitnessFor() *cstypes.BlockWitness {
	return blockWitness(s.ProposalBlock, s.ProposalWitness)
}

// blockWitness returns w when it is the sidecar block commits to.
func blockWitness(block *types.Block, w *cstypes.BlockWitness) *cstypes.BlockWitness {
	if block == nil || block.WitnessPartSetHeader == nil || !w.Holds(*block.WitnessPartSetHeader) {
		return nil
	}
	return w
}
