package consensus

import (
	"context"
	"errors"
	"time"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// AddWitnessPartEvent carries a part of a block's sidecar.
type AddWitnessPartEvent struct {
	Msg        *WitnessPartMessage
	PeerID     types.NodeID
	FromReplay bool
}

// GetType returns AddWitnessPartType event-type
func (e *AddWitnessPartEvent) GetType() EventType {
	return AddWitnessPartType
}

// AddWitnessPartAction adds a part to the sidecar the round collects. A
// sidecar that becomes held and valid re-evaluates whatever waited for the
// block, as the last block part does.
type AddWitnessPartAction struct {
	logger log.Logger
	// blockParts shares its invalid-proof budget and its parked commits.
	blockParts *AddProposalBlockPartAction
}

// Execute ...
func (c *AddWitnessPartAction) Execute(ctx context.Context, stateEvent StateEvent) error {
	event := stateEvent.Data.(*AddWitnessPartEvent)
	stateData := stateEvent.StateData
	commitNotExist := stateData.Commit == nil
	validated, err := c.addWitnessPart(ctx, stateEvent.Ctrl, stateData, event.Msg, event.PeerID, event.FromReplay)
	if err != nil || !validated {
		return err
	}
	commitRejected := !commitNotExist && stateData.Commit == nil && stateData.Height == event.Msg.Height
	if commitNotExist || commitRejected {
		return stateEvent.Ctrl.Dispatch(ctx, &ProposalCompletedEvent{
			Height:     event.Msg.Height,
			FromReplay: event.FromReplay,
		}, stateData)
	}
	return nil
}

// addWitnessPart adds msg's part to the sidecar under way and reports whether
// the part made the sidecar of the held block valid.
func (c *AddWitnessPartAction) addWitnessPart(
	ctx context.Context,
	ctrl *Controller,
	stateData *StateData,
	msg *WitnessPartMessage,
	peerID types.NodeID,
	fromReplay bool,
) (bool, error) {
	part := msg.Part
	w := stateData.ProposalWitness
	if stateData.Height != msg.Height || !w.Collecting() {
		c.blockParts.metrics.WitnessGossipPartsReceived.With("matches_current", "false").Add(1)
		c.logger.Debug("received a witness part when we are not expecting any",
			"height", stateData.Height, "msg_height", msg.Height, "msg_round", msg.Round,
			"index", part.Index, "peer", peerID)
		return false, nil
	}

	// Check 1, position and Merkle proof, costs a leaf hash, so a sender whose
	// proofs keep failing is refused as for block parts.
	partSize := len(part.Bytes)
	budget := c.blockParts.partProofBudget
	if !budget.allow(peerID, fromReplay, partSize) {
		c.blockParts.metrics.BlockPartProofDrops.Add(1)
		c.logger.Debug("dropping witness part from a peer over its invalid-proof budget",
			"peer", peerID, "height", msg.Height, "index", part.Index)
		return false, nil
	}
	if err := types.VerifyWitnessPart(w.Header, part); err != nil {
		budget.chargeFailure(peerID, fromReplay, partSize)
		c.blockParts.metrics.WitnessGossipPartsReceived.With("matches_current", "false").Add(1)
		return false, err
	}
	// A part that passes check 1 and breaks the fixed cut shows that the
	// header commits to a non-canonical sidecar: that is no fault of the sender.
	if err := types.ValidateWitnessPartLength(w.Header, part); err != nil {
		c.logger.Info("witness part set header commits to a non-canonical cut; no longer collecting its parts",
			"height", msg.Height, "witness_part_set_header", w.Header, "index", part.Index,
			"from_block", w.FromBlock, "error", err)
		stateData.updateProposalWitness(w.With(cstypes.WitnessInvalid, err))
		stateData.haltOnInvalidCommittedBlock()
		if !w.FromBlock && stateData.Proposal != nil {
			// The proposal is invalid; nothing is concluded about a block until
			// one is assembled with this header.
			stateData.Proposal = nil
			stateData.ProposalReceiveTime = time.Time{}
		}
		return false, stateData.Save()
	}
	added, err := w.Parts.AddPart(part)
	if err != nil {
		if errors.Is(err, types.ErrPartSetInvalidProof) {
			budget.chargeFailure(peerID, fromReplay, partSize)
		}
		return false, err
	}
	if !added {
		return false, nil
	}
	budget.accepted(peerID, fromReplay, partSize)
	c.blockParts.metrics.WitnessGossipPartsReceived.With("matches_current", "true").Add(1)
	if !w.Parts.IsComplete() {
		return false, nil
	}

	stateData.validateSidecar()
	stateData.haltOnInvalidCommittedBlock()
	if err := stateData.Save(); err != nil {
		return false, err
	}
	validated := stateData.proposalWitnessFor() != nil &&
		stateData.ProposalWitness.Verdict == cstypes.WitnessValid
	c.logger.Info("received complete witness sidecar",
		"height", stateData.Height, "round", stateData.Round,
		"witness_part_set_header", w.Header, "verdict", stateData.ProposalWitness.Verdict,
		"block_held", stateData.ProposalBlock != nil, "peer", peerID)
	if !validated || stateData.Commit == nil {
		return validated, nil
	}
	commit, err := c.blockParts.selectParkedCommit(ctx, stateData)
	if err != nil || commit == nil {
		return validated, err
	}
	return validated, ctrl.Dispatch(ctx, &AddCommitEvent{Commit: commit}, stateData)
}
