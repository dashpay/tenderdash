package blocksync

import (
	"bytes"
	"fmt"
	"time"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/types"
)

// anchorReportInterval is how often block sync reports that the trust anchor
// holds its handover to consensus.
const anchorReportInterval = statusUpdateIntervalSeconds * time.Second

// TrustAnchor is the witness trust anchor an operator configured: a height and
// the header hash at that height. Block sync omits the witnesses of the blocks
// up to and including it, and stops the node unless the block committed at that
// height has that hash. A nil TrustAnchor is no anchor.
type TrustAnchor struct {
	Height int64
	Hash   []byte
}

// WithTrustAnchor sets the witness trust anchor.
func WithTrustAnchor(anchor TrustAnchor) OptionFunc {
	return func(s *Synchronizer) {
		s.anchor = &anchor
	}
}

// covers says height is not above the anchor: block sync omits the witnesses of
// its block, and does not hand over to consensus while it is the next to apply.
func (a *TrustAnchor) covers(height int64) bool {
	return a != nil && height <= a.Height
}

// mustMatch panics when height is the anchor's and hash, the header hash of the
// block committed there, is not. The caller has verified the block and its
// commit: what a peer merely serves must not stop the node.
func (a *TrustAnchor) mustMatch(height int64, hash []byte) {
	if a == nil || height != a.Height || bytes.Equal(hash, a.Hash) {
		return
	}
	panic(fmt.Sprintf("witness trust anchor mismatch at height %d: configured hash %X, committed hash %X; "+
		"the witnesses of the blocks up to it may not have been validated: verify the [witness-trust-anchor] setting, "+
		"wipe this node's data, the application's included, and resync", height, a.Hash, hash))
}

// heldAnchorMismatch compares the anchor of a node whose last applied height is
// at or above it with the header hash the node holds for its height:
// state's LastBlockID at that height, otherwise the stored block. It returns
// nil when they are equal or the node holds neither.
func heldAnchorMismatch(state sm.State, blockStore sm.BlockStore, anchor TrustAnchor) error {
	var held types.BlockID
	if anchor.Height == state.LastBlockHeight {
		held = state.LastBlockID
	} else if blockStore != nil {
		if meta := blockStore.LoadBlockMeta(anchor.Height); meta != nil {
			held = meta.BlockID
		}
	}
	if held.IsNil() || bytes.Equal(held.Hash, anchor.Hash) {
		return nil
	}
	return fmt.Errorf("witness trust anchor at height %d is %X, this node holds %X",
		anchor.Height, anchor.Hash, []byte(held.Hash))
}

// reportHeldHandover reports that the anchor's block is not applied yet: as an
// error once blocks stop arriving or no peer is ahead of this node, which is all
// the operator sees of an anchor height the chain has not reached.
func (s *Synchronizer) reportHeldHandover(st stallState) {
	report := s.logger.Info
	if st.stalledFor > syncTimeout || (st.hasPeers && st.height > st.maxPeerHeight) {
		report = s.logger.Error
	}
	report("block sync does not hand over to consensus before it applies the witness trust anchor",
		"height", st.height,
		"anchor_height", s.anchor.Height,
		"max_peer_height", st.maxPeerHeight,
		"stalled_for", st.stalledFor,
		"setting", "witness-trust-anchor")
}

// startAnchor reports what the anchor does from state on: omit witnesses, or,
// at or below the last applied height, only disagree with the block held there.
func (s *Synchronizer) startAnchor(state sm.State) {
	if s.anchor == nil {
		return
	}
	if s.anchor.covers(state.LastBlockHeight + 1) {
		s.logger.Info("block sync omits witnesses up to the witness trust anchor",
			"height", state.LastBlockHeight,
			"anchor_height", s.anchor.Height)
		return
	}
	if err := heldAnchorMismatch(state, s.applier.store, *s.anchor); err != nil {
		s.logger.Error("witness trust anchor differs from the block this node holds at its height",
			"error", err,
			"setting", "witness-trust-anchor")
	}
}
