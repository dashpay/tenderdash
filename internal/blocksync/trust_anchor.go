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
// up to and including it, and stops the node if the block committed at that
// height, or already held, has another hash. A nil TrustAnchor is no anchor.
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
		"the witnesses of the blocks up to it may not have been validated: first check the height and hash configured in "+
		"[witness-trust-anchor] against a trusted source and correct them if they are wrong, "+
		"then wipe this node's data, the application's included, and resync", height, a.Hash, hash))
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
	return fmt.Errorf("witness trust anchor mismatch at height %d: configured hash %X, held hash %X; "+
		"this node is already at or past that height: check the height and hash configured in [witness-trust-anchor] "+
		"against a trusted source, and correct or remove the anchor if it is wrong; "+
		"if it is right, this node holds another chain", anchor.Height, anchor.Hash, []byte(held.Hash))
}

// reportHeldHandover reports that the anchor holds the handover to consensus: as
// an error while no peer has reached the anchor height, which may be mistyped,
// or once blocks stopped arriving.
func (s *Synchronizer) reportHeldHandover(st stallState) {
	report, msg := s.logger.Info, "block sync does not hand over to consensus before it applies the witness trust anchor"
	switch {
	case st.hasPeers && st.maxPeerHeight < s.anchor.Height:
		report, msg = s.logger.Error, "no peer has reached the witness trust anchor height, "+
			"block sync does not hand over to consensus before; check the configured height"
	case st.stalledFor > syncTimeout:
		report = s.logger.Error
	}
	report(msg,
		"height", st.height,
		"anchor_height", s.anchor.Height,
		"max_peer_height", st.maxPeerHeight,
		"stalled_for", st.stalledFor,
		"setting", "witness-trust-anchor")
}

// startAnchor reports what the anchor does from state on: omit witnesses, or,
// at or below the last applied height, stop the node if it holds another block
// there. Omission must not apply to a chain the operator did not pin.
func (s *Synchronizer) startAnchor(state sm.State) {
	if s.anchor == nil {
		return
	}
	if s.anchor.covers(state.LastBlockHeight + 1) {
		s.logger.Info("block sync omits witnesses up to the witness trust anchor",
			"height", state.LastBlockHeight,
			"anchor_height", s.anchor.Height,
			"anchor_hash", fmt.Sprintf("%X", s.anchor.Hash))
		return
	}
	if err := heldAnchorMismatch(state, s.applier.store, *s.anchor); err != nil {
		panic(err)
	}
}
