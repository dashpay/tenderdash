package state

import (
	"errors"
	"fmt"
	"io"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// ErrWitnessesMissing is returned by ProcessProposal for a block that has a
// witness sidecar when the caller supplies neither the sidecar nor Omitted.
var ErrWitnessesMissing = errors.New("witness sidecar of the block not supplied")

// BlockWitnesses is the witness sidecar that ProcessProposal sends with a
// block. The zero value supplies none, which suits a block without a sidecar.
type BlockWitnesses struct {
	// Parts is the complete witness part set of the block.
	Parts *types.PartSet
	// Omitted processes a block that has a sidecar without it, with
	// witnesses_omitted. Consensus never sets it.
	Omitted bool
}

// proposalWitnessFields are the witness fields of a RequestProcessProposal.
type proposalWitnessFields struct {
	witnesses [][]byte
	omitted   bool
	header    *tmproto.PartSetHeader
}

// proposalWitnesses checks w against block under params, the consensus
// parameters in force at its height, and returns the witness fields of its
// RequestProcessProposal. Below CONSENSUS_VERSION_3 they are empty, whatever
// the block carries. An invalid sidecar returns ErrInvalidBlock.
func proposalWitnesses(block *types.Block, w BlockWitnesses, params types.ConsensusParams) (proposalWitnessFields, error) {
	header := block.WitnessPartSetHeader
	if !params.Version.SegregatedWitnessEnabled() || header == nil {
		if w.Parts != nil {
			return proposalWitnessFields{}, errors.New("witness sidecar supplied for a block without one")
		}
		return proposalWitnessFields{}, nil
	}
	pb := header.ToProto()
	switch {
	case w.Parts != nil && w.Omitted:
		return proposalWitnessFields{}, errors.New("witness sidecar both supplied and omitted")
	case w.Omitted:
		return proposalWitnessFields{omitted: true, header: &pb}, nil
	case w.Parts == nil:
		return proposalWitnessFields{}, ErrWitnessesMissing
	case !w.Parts.IsComplete() || !w.Parts.HasHeader(*header):
		return proposalWitnessFields{}, fmt.Errorf("witness parts %v do not match the block's witness part set header %v",
			w.Parts.Header(), *header)
	}
	for i := range int(w.Parts.Total()) {
		if err := types.ValidateWitnessPartLength(*header, w.Parts.GetPart(i)); err != nil {
			return proposalWitnessFields{}, ErrInvalidBlock{err}
		}
	}
	sidecar, err := io.ReadAll(w.Parts.GetReader())
	if err != nil {
		return proposalWitnessFields{}, fmt.Errorf("read witness sidecar: %w", err)
	}
	wd, err := types.ValidateWitnessData(block.Txs, sidecar, params.Block.MaxWitnessBytes)
	if err != nil {
		return proposalWitnessFields{}, ErrInvalidBlock{err}
	}
	return proposalWitnessFields{witnesses: wd, header: &pb}, nil
}

// makeWitnessParts checks the witnesses that PrepareProposal returned for the
// included transactions txs under params, and returns the part set of the
// sidecar built from them, or nil when no witness is set.
func makeWitnessParts(txs types.Txs, witnesses types.WitnessData, params types.ConsensusParams) (*types.PartSet, error) {
	hasWitness := false
	for i, tx := range txs {
		witness := witnesses[i]
		if !params.Version.SegregatedWitnessEnabled() {
			if len(witness) != 0 {
				return nil, fmt.Errorf("transaction %d: %w", i, types.ErrWitnessesForbidden)
			}
			continue
		}
		if err := types.ValidateWitnessPair(tx, witness); err != nil {
			return nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		hasWitness = hasWitness || len(witness) != 0
	}
	if !hasWitness {
		return nil, nil
	}
	sidecar := witnesses.Encode()
	if size := int64(len(sidecar)); size > params.Block.MaxWitnessBytes {
		return nil, fmt.Errorf("sidecar of %d bytes exceeds the maximum %d", size, params.Block.MaxWitnessBytes)
	}
	return types.MakeWitnessPartSet(sidecar)
}
