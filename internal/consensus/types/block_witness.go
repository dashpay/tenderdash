package types

import (
	"github.com/dashpay/tenderdash/types"
)

// WitnessVerdict is what a node knows of the sidecar of one block.
type WitnessVerdict uint8

const (
	// WitnessCollecting means the sidecar is not yet held and validated: parts
	// are under way, or all are held and the block is not.
	WitnessCollecting WitnessVerdict = iota
	// WitnessValid means the sidecar is held and valid for the block.
	WitnessValid
	// WitnessInvalid means the witness part set header commits to a sidecar
	// that is not valid, or the header itself is not.
	WitnessInvalid
)

func (v WitnessVerdict) String() string {
	switch v {
	case WitnessCollecting:
		return "collecting"
	case WitnessValid:
		return "valid"
	case WitnessInvalid:
		return "invalid"
	default:
		return "unknown"
	}
}

// BlockWitness is the witness part set a node collects for one witness part
// set header, and what it knows of it. A value is never changed once it is in
// a RoundState, which gossip reads concurrently: a change installs a new one.
type BlockWitness struct {
	Header types.PartSetHeader `json:"header"`
	// Parts is nil once collection for Header has stopped without the sidecar.
	Parts   *types.PartSet `json:"parts"`
	Verdict WitnessVerdict `json:"verdict"`
	// FromBlock reports that Header was read from the assembled block, not
	// only from a proposal.
	FromBlock bool `json:"from_block"`
	// Fault says why the verdict is WitnessInvalid.
	Fault error `json:"-"`
}

// Collecting reports whether parts for the header are still accepted.
func (w *BlockWitness) Collecting() bool {
	return w != nil && w.Verdict == WitnessCollecting && w.Parts != nil && !w.Parts.IsComplete()
}

// Holds reports whether w is the sidecar for header, valid or not.
func (w *BlockWitness) Holds(header types.PartSetHeader) bool {
	return w != nil && w.Header.Equals(header)
}

// With returns a copy of w with the verdict and fault given.
func (w *BlockWitness) With(verdict WitnessVerdict, fault error) *BlockWitness {
	c := *w
	c.Verdict, c.Fault = verdict, fault
	if verdict == WitnessInvalid {
		c.Parts = nil
	}
	return &c
}
