package consensus

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// drainInternalMsgs empties the harness's internal message queue without
// starting receiveRoutine.
func (h *witnessHarness) drainInternalMsgs() []msgInfo {
	ch := h.cs.msgInfoQueue.sender.internalQueue.ch
	var msgs []msgInfo
	for {
		select {
		case mi := <-ch:
			msgs = append(msgs, mi)
		default:
			return msgs
		}
	}
}

// enterRound advances the harness to round through EnterNewRoundAction and
// updates h.round so recvBlock/recvWitness tag messages with the current round.
func (h *witnessHarness) enterRound(round int32) {
	h.t.Helper()
	require.NoError(h.t, h.cs.ctrl.Dispatch(h.ctx, &EnterNewRoundEvent{Height: h.sd.Height, Round: round}, &h.sd))
	h.round = round
}

// enterPropose dispatches EnterProposeEvent for the current round.
func (h *witnessHarness) enterPropose() {
	h.t.Helper()
	require.NoError(h.t, h.cs.ctrl.Dispatch(h.ctx, &EnterProposeEvent{Height: h.sd.Height, Round: h.sd.Round}, &h.sd))
}

// enterPrevote dispatches EnterPrevoteEvent for the current round.
func (h *witnessHarness) enterPrevote() {
	h.t.Helper()
	require.NoError(h.t, h.cs.ctrl.Dispatch(h.ctx, &EnterPrevoteEvent{Height: h.sd.Height, Round: h.sd.Round}, &h.sd))
}

// recvProposalAt delivers proposal with a caller-controlled receive time.
func (h *witnessHarness) recvProposalAt(p *types.Proposal, recvTime time.Time) {
	h.t.Helper()
	require.NoError(h.t, h.cs.msgDispatcher.dispatch(h.ctx, &h.sd,
		msgInfo{Msg: &ProposalMessage{Proposal: p}, PeerID: "peer", ReceiveTime: recvTime}))
}

// addPolka delivers +2/3 prevotes from all validators for blockID in round.
func (h *witnessHarness) addPolka(round int32, blockID types.BlockID) {
	h.t.Helper()
	for _, vs := range h.vss {
		vs.Round = round
	}
	vals := h.sd.Validators
	for _, vote := range signVotes(h.ctx, h.t, tmproto.PrevoteType, h.sd.state.ChainID, blockID, nil,
		vals.QuorumType, vals.QuorumHash, h.vss...) {
		h.recv(&VoteMessage{Vote: vote})
	}
}

// reproposalFor builds a signed proposal by vs for round re-proposing block
// with polRound.
func (h *witnessHarness) reproposalFor(
	vs *validatorStub,
	round, polRound int32,
	block *types.Block,
	parts *types.PartSet,
) *types.Proposal {
	h.t.Helper()
	prop := makeProposal(block.Height, round, polRound, block, parts)
	if block.WitnessPartSetHeader != nil {
		prop.WitnessPartSetHeader = &types.PartSetHeader{
			Total: block.WitnessPartSetHeader.Total,
			Hash:  bytes.Clone(block.WitnessPartSetHeader.Hash),
		}
	}
	signProposalAs(h.ctx, h.t, h.cs, vs, prop)
	return prop
}

type queuedProposal struct {
	proposal     *types.Proposal
	blockParts   []*BlockPartMessage
	witnessParts []*WitnessPartMessage
}

func unpackQueuedProposal(t *testing.T, msgs []msgInfo) queuedProposal {
	t.Helper()
	var qp queuedProposal
	for _, mi := range msgs {
		switch m := mi.Msg.(type) {
		case *ProposalMessage:
			require.Nil(t, qp.proposal, "expected a single proposal message")
			qp.proposal = m.Proposal
		case *BlockPartMessage:
			qp.blockParts = append(qp.blockParts, m)
		case *WitnessPartMessage:
			require.NotNil(t, m.Part, "must never queue a nil witness part")
			qp.witnessParts = append(qp.witnessParts, m)
		}
	}
	require.NotNil(t, qp.proposal, "expected a proposal message")
	return qp
}

func extractPrevotes(msgs []msgInfo) []*types.Vote {
	var votes []*types.Vote
	for _, mi := range msgs {
		if vm, ok := mi.Msg.(*VoteMessage); ok && vm.Vote.Type == tmproto.PrevoteType {
			votes = append(votes, vm.Vote)
		}
	}
	return votes
}

// TestValidBlockProposalChoices covers both proposal choices for a timely
// ValidBlock: re-proposing with ValidRound even when its sidecar is missing or
// incomplete (without queuing unavailable witness parts), and proposing a fresh
// block when its sidecar or commitment is verified invalid.
func TestValidBlockProposalChoices(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("missing sidecar re-proposes with POLRound and queues no witness parts", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)
		require.Equal(t, int32(1), h.sd.ValidRound)
		h.sd.ValidWitness = nil
		require.NoError(t, h.sd.Save())

		h.enterRound(2) // local node vss[0] proposes round 2
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Equal(t, p.block.WitnessPartSetHeader, qp.proposal.WitnessPartSetHeader)
		require.Len(t, qp.blockParts, int(p.parts.Total()))
		require.Empty(t, qp.witnessParts, "must never queue unavailable witness parts")
	})

	t.Run("incomplete sidecar re-proposes with POLRound and queues no witness parts", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Greater(t, p.witnessParts.Total(), uint32(1))
		require.NoError(t, h.addWitnessPart(p.witnessParts.GetPart(0)))
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		h.addPolka(1, blockID)
		require.Equal(t, cstypes.WitnessCollecting, h.sd.ValidWitness.Verdict)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Equal(t, p.block.WitnessPartSetHeader, qp.proposal.WitnessPartSetHeader)
		require.Len(t, qp.blockParts, int(p.parts.Total()))
		require.Empty(t, qp.witnessParts, "must never queue incomplete witness parts")
	})

	t.Run("incomplete parts under valid verdict never queues unavailable witness parts", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)

		incomplete := types.NewPartSetFromHeader(*p.block.WitnessPartSetHeader)
		_, err := incomplete.AddPart(p.witnessParts.GetPart(0))
		require.NoError(t, err)
		require.False(t, incomplete.IsComplete())
		h.sd.ValidWitness = &cstypes.BlockWitness{
			Header:    *p.block.WitnessPartSetHeader,
			Parts:     incomplete,
			Verdict:   cstypes.WitnessValid,
			FromBlock: true,
		}
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Empty(t, qp.witnessParts)
	})

	t.Run("verified valid sidecar re-proposes with POLRound and queues witness parts", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		require.Equal(t, cstypes.WitnessValid, h.verdict())
		h.addPolka(1, blockID)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Equal(t, p.block.WitnessPartSetHeader, qp.proposal.WitnessPartSetHeader)
		require.Len(t, qp.blockParts, int(p.parts.Total()))
		require.Len(t, qp.witnessParts, int(p.witnessParts.Total()))
	})

	t.Run("verified invalid sidecar data causes fresh proposal", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		base := h.propose(nil, nil)
		badSidecar := sidecarOf(t, append(witnessesOf(t, base.block, base.witnessParts), []byte{1}))
		p := h.propose(func(b *types.Block) {
			hdr := badSidecar.Header()
			b.WitnessPartSetHeader = &hdr
		}, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(badSidecar)
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		h.addPolka(1, blockID)
		require.Equal(t, cstypes.WitnessInvalid, h.sd.ValidWitness.Verdict)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, int32(-1), qp.proposal.POLRound, "verified invalid sidecar must trigger a fresh proposal")
		require.NotEqual(t, blockID, qp.proposal.BlockID)
	})

	t.Run("verified invalid non-canonical cut causes fresh proposal", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		base := h.propose(nil, nil)
		sidecar := witnessesOf(t, base.block, base.witnessParts).Encode()
		cut := types.NewPartSetFromData(sidecar, 40000)
		require.Equal(t, uint32(2), cut.Total())
		p := h.propose(func(b *types.Block) {
			hdr := cut.Header()
			b.WitnessPartSetHeader = &hdr
		}, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.NoError(t, h.addWitnessPart(cut.GetPart(0)))
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		h.addPolka(1, blockID)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, int32(-1), qp.proposal.POLRound)
		require.NotEqual(t, blockID, qp.proposal.BlockID)
	})

	t.Run("verified invalid commitment causes fresh proposal", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) { b.WitnessPartSetHeader = nil }, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		h.addPolka(1, blockID)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, int32(-1), qp.proposal.POLRound)
		require.NotEqual(t, blockID, qp.proposal.BlockID)
	})

	t.Run("invalid verdict for different commitment does not block reproposal", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)

		otherHeader := types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{0xee}, 32)}
		h.sd.ValidWitness = &cstypes.BlockWitness{
			Header:    otherHeader,
			Verdict:   cstypes.WitnessInvalid,
			FromBlock: true,
		}
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Empty(t, qp.witnessParts)
	})
}

// TestMissingSidecarReproposalPrevotesNilUntilValidSidecar verifies that a
// proposer re-proposing a valid block whose sidecar is missing still prevotes
// nil until it receives and validates the sidecar, and prevotes for the block
// once the valid sidecar arrives before prevote.
func TestMissingSidecarReproposalPrevotesNilUntilValidSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("prevotes nil while sidecar remains missing", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		queued := h.drainInternalMsgs()
		qp := unpackQueuedProposal(t, queued)
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Empty(t, qp.witnessParts)

		// Process the node's own queued proposal and block parts.
		for _, mi := range queued {
			require.NoError(t, h.cs.msgDispatcher.dispatch(h.ctx, &h.sd, mi))
		}
		require.Equal(t, cstypes.RoundStepPropose, h.sd.Step, "must stay in propose while sidecar is missing")
		require.False(t, h.sd.isProposalComplete())
		require.ErrorIs(t, h.sd.isValidForPrevote(), errSidecarNotHeld)

		h.drainInternalMsgs()
		h.enterPrevote()

		votes := extractPrevotes(h.drainInternalMsgs())
		require.Len(t, votes, 1)
		require.True(t, votes[0].BlockID.IsNil(), "must prevote nil without a verified valid sidecar")
		require.Empty(t, h.app.requests(), "application must not process block without its sidecar")
	})

	t.Run("prevotes for block once valid sidecar arrives before prevote", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		origRecvTime := time.Now().Add(-3 * time.Second).Truncate(time.Millisecond)
		h.recvProposalAt(p.proposal, origRecvTime)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		for _, mi := range h.drainInternalMsgs() {
			require.NoError(t, h.cs.msgDispatcher.dispatch(h.ctx, &h.sd, mi))
		}
		require.Equal(t, cstypes.RoundStepPropose, h.sd.Step)
		h.drainInternalMsgs()

		// Valid sidecar arrives from a peer before timeoutPropose.
		h.recvWitness(p.witnessParts)

		require.Equal(t, cstypes.RoundStepPrevote, h.sd.Step)
		require.Equal(t, cstypes.WitnessValid, h.sd.ValidWitness.Verdict)
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime, "original receive time must be preserved")
		votes := extractPrevotes(h.drainInternalMsgs())
		require.Len(t, votes, 1)
		require.True(t, votes[0].BlockID.Equals(blockID), "must prevote for the block once sidecar is valid")
		require.Len(t, h.app.requests(), 1)
		require.False(t, h.app.requests()[0].WitnessesOmitted)
	})
}

// TestValidWitnessRefreshAcrossRoundChanges verifies that ValidWitness is
// refreshed across round changes even when the new BlockWitness object has a
// different identity, while matching block identity and commitment and
// preserving ValidBlockRecvTime.
func TestValidWitnessRefreshAcrossRoundChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for _, sidecarFirst := range []bool{false, true} {
		name := "block then sidecar"
		if sidecarFirst {
			name = "sidecar then block"
		}
		t.Run(name, func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			p := h.propose(nil, nil)
			blockID := p.block.BlockID(p.parts)
			origRecvTime := time.Now().Add(-5 * time.Second).Truncate(time.Millisecond)
			h.recvProposalAt(p.proposal, origRecvTime)
			h.recvBlock(p.parts)
			require.Equal(t, cstypes.WitnessCollecting, h.verdict())
			h.addPolka(1, blockID)
			require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)
			stale := h.sd.ValidWitness
			require.Equal(t, cstypes.WitnessCollecting, stale.Verdict)

			// Round 2 resets Proposal*, breaking pointer identity with stale.
			h.enterRound(2)
			h.sd.Step = cstypes.RoundStepPrevote
			require.NoError(t, h.sd.Save())

			laterRecvTime := origRecvTime.Add(4 * time.Second)
			prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
			h.recvProposalAt(prop2, laterRecvTime)
			if sidecarFirst {
				h.recvWitness(p.witnessParts)
				h.recvBlock(p.parts)
			} else {
				h.recvBlock(p.parts)
				h.recvWitness(p.witnessParts)
			}

			require.Equal(t, cstypes.WitnessValid, h.verdict())
			require.NotSame(t, stale, h.sd.ProposalWitness, "round change created a distinct BlockWitness object")
			require.Same(t, h.sd.ProposalWitness, h.sd.ValidWitness, "ValidWitness must be refreshed across rounds")
			require.Equal(t, cstypes.WitnessValid, h.sd.ValidWitness.Verdict)
			require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime, "refresh must preserve original receive time")

			// A polka in round 2 updates ValidRound without overwriting ValidBlockRecvTime.
			h.addPolka(2, blockID)
			require.Equal(t, int32(2), h.sd.ValidRound)
			require.Equal(t, cstypes.WitnessValid, h.sd.ValidWitness.Verdict)
			require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)

			// In round 4 (local node proposes), the refreshed sidecar is queued with the re-proposal.
			h.enterRound(4)
			h.drainInternalMsgs()
			h.enterPropose()
			qp := unpackQueuedProposal(t, h.drainInternalMsgs())
			require.Equal(t, blockID, qp.proposal.BlockID)
			require.Equal(t, int32(2), qp.proposal.POLRound)
			require.Len(t, qp.witnessParts, int(p.witnessParts.Total()))
		})
	}

	t.Run("invalid sidecar across round change refreshes ValidWitness and causes fresh proposal", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		base := h.propose(nil, nil)
		badSidecar := sidecarOf(t, append(witnessesOf(t, base.block, base.witnessParts), []byte{1}))
		p := h.propose(func(b *types.Block) {
			hdr := badSidecar.Header()
			b.WitnessPartSetHeader = &hdr
		}, nil)
		blockID := p.block.BlockID(p.parts)
		origRecvTime := time.Now().Add(-4 * time.Second).Truncate(time.Millisecond)
		h.recvProposalAt(p.proposal, origRecvTime)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)
		stale := h.sd.ValidWitness
		require.Equal(t, cstypes.WitnessCollecting, stale.Verdict)

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPrevote
		require.NoError(t, h.sd.Save())

		prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
		h.recvProposalAt(prop2, origRecvTime.Add(2*time.Second))
		h.recvBlock(p.parts)
		h.recvWitness(badSidecar)

		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		require.NotSame(t, stale, h.sd.ProposalWitness)
		require.Same(t, h.sd.ProposalWitness, h.sd.ValidWitness)
		require.Equal(t, cstypes.WitnessInvalid, h.sd.ValidWitness.Verdict)
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)

		h.enterRound(4)
		h.drainInternalMsgs()
		h.enterPropose()
		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, int32(-1), qp.proposal.POLRound)
		require.NotEqual(t, blockID, qp.proposal.BlockID)
	})

	t.Run("non-canonical cut before block across round change refreshes ValidWitness", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		base := h.propose(nil, nil)
		sidecar := witnessesOf(t, base.block, base.witnessParts).Encode()
		cut := types.NewPartSetFromData(sidecar, 40000)
		require.Equal(t, uint32(2), cut.Total())
		p := h.propose(func(b *types.Block) {
			hdr := cut.Header()
			b.WitnessPartSetHeader = &hdr
		}, nil)
		blockID := p.block.BlockID(p.parts)
		origRecvTime := time.Now().Add(-4 * time.Second).Truncate(time.Millisecond)
		h.recvProposalAt(p.proposal, origRecvTime)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)
		stale := h.sd.ValidWitness
		require.Equal(t, cstypes.WitnessCollecting, stale.Verdict)

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPrevote
		require.NoError(t, h.sd.Save())

		// Non-canonical cut arrives before the re-received block.
		prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
		h.recvProposalAt(prop2, origRecvTime.Add(2*time.Second))
		require.NoError(t, h.addWitnessPart(cut.GetPart(0)))
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		require.False(t, h.sd.ProposalWitness.FromBlock)
		require.Same(t, stale, h.sd.ValidWitness, "proposal-only verdict must wait for assembled block")

		h.recvBlock(p.parts)
		require.True(t, h.sd.ProposalWitness.FromBlock)
		require.Same(t, h.sd.ProposalWitness, h.sd.ValidWitness)
		require.Equal(t, cstypes.WitnessInvalid, h.sd.ValidWitness.Verdict)
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)

		h.enterRound(4)
		h.drainInternalMsgs()
		h.enterPropose()
		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, int32(-1), qp.proposal.POLRound)
		require.NotEqual(t, blockID, qp.proposal.BlockID)
	})

	t.Run("refresh preserves original receive time for non-initial height timeliness", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			origOffset  time.Duration
			laterOffset time.Duration
			wantTimely  bool
		}{
			{name: "originally timely stays timely despite late re-receive", origOffset: 0, laterOffset: time.Hour, wantTimely: true},
			{name: "originally untimely stays untimely despite timely re-receive", origOffset: time.Hour, laterOffset: 0, wantTimely: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newWitnessHarness(ctx, t)
				p := h.propose(nil, nil)
				blockID := p.block.BlockID(p.parts)
				origRecvTime := p.block.Time.Add(tc.origOffset)
				h.recvProposalAt(p.proposal, origRecvTime)
				h.recvBlock(p.parts)
				h.addPolka(1, blockID)
				require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)

				h.enterRound(2)
				h.sd.Step = cstypes.RoundStepPrevote
				require.NoError(t, h.sd.Save())

				prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
				h.recvProposalAt(prop2, p.block.Time.Add(tc.laterOffset))
				h.recvBlock(p.parts)
				h.recvWitness(p.witnessParts)
				require.Equal(t, cstypes.WitnessValid, h.sd.ValidWitness.Verdict)
				require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)

				// Evaluate timeliness under non-initial height rules using ValidBlockRecvTime.
				proposer := h.proposaler()
				proposer.committedState.InitialHeight = 0
				require.Equal(t, tc.wantTimely, proposer.checkValidBlock(&h.sd.RoundState))
			})
		}
	})

	t.Run("different block with same commitment does not refresh valid or locked witness", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p1 := h.propose(nil, nil)
		blockID1 := p1.block.BlockID(p1.parts)
		origRecvTime := time.Now().Add(-4 * time.Second).Truncate(time.Millisecond)
		h.recvProposalAt(p1.proposal, origRecvTime)
		h.recvBlock(p1.parts)
		h.addPolka(1, blockID1)
		staleValid := h.sd.ValidWitness
		h.sd.LockedRound = 1
		h.sd.LockedBlock = p1.block
		h.sd.LockedBlockParts = p1.parts
		h.sd.LockedWitness = staleValid
		require.NoError(t, h.sd.Save())

		// Different block sharing the same Header hash and WitnessPartSetHeader,
		// differing in CoreChainLockedHeight (hence StateID and PartSetHeader).
		p2 := h.propose(func(b *types.Block) {
			b.CoreChainLockedHeight = p1.block.CoreChainLockedHeight + 1
			b.Txs = p1.block.Txs
			b.DataHash = p1.block.DataHash
			b.WitnessPartSetHeader = p1.block.WitnessPartSetHeader
		}, nil)
		blockID2 := p2.block.BlockID(p2.parts)
		require.False(t, blockID1.Equals(blockID2))
		require.Equal(t, p1.block.WitnessPartSetHeader, p2.block.WitnessPartSetHeader)

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPrevote
		require.NoError(t, h.sd.Save())

		prop2 := h.reproposalFor(h.vss[0], 2, -1, p2.block, p2.parts)
		h.recvProposal(prop2)
		h.recvBlock(p2.parts)
		h.recvWitness(p1.witnessParts)
		require.Equal(t, cstypes.WitnessValid, h.verdict())

		require.Same(t, staleValid, h.sd.ValidWitness, "different block must not refresh ValidWitness")
		require.Equal(t, cstypes.WitnessCollecting, h.sd.ValidWitness.Verdict)
		require.Same(t, staleValid, h.sd.LockedWitness, "different block must not refresh LockedWitness")
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)
	})
}

// TestLockedWitnessRefreshAcrossRoundChanges verifies LockedWitness refresh
// across round changes, during relock in EnterPrecommitAction, and in
// replaceProposalBlockOnLockedBlock.
func TestLockedWitnessRefreshAcrossRoundChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("sidecar validation across rounds refreshes stale locked witness", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		stale := h.sd.ProposalWitness
		require.Equal(t, cstypes.WitnessCollecting, stale.Verdict)

		h.sd.LockedRound = 1
		h.sd.LockedBlock = p.block
		h.sd.LockedBlockParts = p.parts
		h.sd.LockedWitness = stale
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPrevote
		require.NoError(t, h.sd.Save())

		prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
		h.recvProposal(prop2)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)

		require.Equal(t, cstypes.WitnessValid, h.verdict())
		require.NotSame(t, stale, h.sd.ProposalWitness)
		require.Same(t, h.sd.ProposalWitness, h.sd.LockedWitness)
		require.Equal(t, cstypes.WitnessValid, h.sd.LockedWitness.Verdict)
	})

	t.Run("relock in enter precommit refreshes stale locked witness", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		validWitness := h.sd.ProposalWitness
		require.Equal(t, cstypes.WitnessValid, validWitness.Verdict)

		// Simulate LockedBlock holding the same block with a nil/stale LockedWitness.
		h.sd.LockedRound = 0
		h.sd.LockedBlock = p.block
		h.sd.LockedBlockParts = p.parts
		h.sd.LockedWitness = nil
		h.addPolka(1, blockID)
		require.NoError(t, h.cs.ctrl.Dispatch(h.ctx, &EnterPrecommitEvent{Height: h.sd.Height, Round: 1}, &h.sd))

		require.Equal(t, int32(1), h.sd.LockedRound)
		require.Same(t, validWitness, h.sd.LockedWitness)
	})

	t.Run("replaceProposalBlockOnLockedBlock upgrades stale locked witness from valid slot", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		validWitness := h.sd.ProposalWitness
		h.sd.updateValidBlock()

		h.sd.LockedRound = 1
		h.sd.LockedBlock = p.block
		h.sd.LockedBlockParts = p.parts
		h.sd.LockedWitness = &cstypes.BlockWitness{Header: *p.block.WitnessPartSetHeader, Verdict: cstypes.WitnessCollecting, FromBlock: true}
		h.sd.ProposalBlock, h.sd.ProposalBlockParts, h.sd.ProposalWitness = nil, nil, nil

		h.sd.replaceProposalBlockOnLockedBlock(blockID)
		require.Same(t, validWitness, h.sd.ProposalWitness)
		require.Same(t, validWitness, h.sd.LockedWitness)
	})
}

// TestReuseVerifiedWitnessAcrossRoundChanges verifies reusing a verified valid
// sidecar held in ValidWitness or LockedWitness in a later round without
// re-receiving witness parts, while respecting block identity and commitment.
func TestReuseVerifiedWitnessAcrossRoundChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("reuse from ValidWitness on re-proposal and block without witness parts", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		origRecvTime := time.Now().Add(-5 * time.Second).Truncate(time.Millisecond)
		h.recvProposalAt(p.proposal, origRecvTime)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		held := h.sd.ProposalWitness
		require.Equal(t, cstypes.WitnessValid, held.Verdict)
		// Stay in precommit step so the polka records ValidBlock without locking.
		h.sd.Step = cstypes.RoundStepPrecommit
		h.addPolka(1, blockID)
		require.Nil(t, h.sd.LockedBlock)

		// Move to round 2; Proposal* are cleared, ValidWitness stays held.
		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPropose
		require.NoError(t, h.sd.Save())
		require.Nil(t, h.sd.ProposalWitness)

		// Round 2 re-proposal + block parts arrive with zero witness parts.
		prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
		h.drainInternalMsgs()
		h.recvProposalAt(prop2, origRecvTime.Add(4*time.Second))
		require.Same(t, held, h.sd.ProposalWitness, "proposal reuses verified ValidWitness")

		h.recvBlock(p.parts)
		require.Same(t, held, h.sd.ProposalWitness)
		require.Equal(t, cstypes.WitnessValid, h.verdict())
		require.Equal(t, cstypes.RoundStepPrevote, h.sd.Step, "reused sidecar completes proposal and enters prevote")
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime, "original receive time preserved")

		votes := extractPrevotes(h.drainInternalMsgs())
		require.Len(t, votes, 1)
		require.True(t, votes[0].BlockID.Equals(blockID))
		reqs := h.app.requests()
		require.NotEmpty(t, reqs)
		require.Equal(t, int32(2), reqs[len(reqs)-1].Round)
		for _, req := range reqs {
			require.False(t, req.WitnessesOmitted)
		}
	})

	t.Run("reuse from ValidWitness on block without proposal via retarget", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		held := h.sd.ProposalWitness
		h.sd.Step = cstypes.RoundStepPrecommit
		h.addPolka(1, blockID)
		require.Nil(t, h.sd.LockedBlock)

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPrevote
		require.NoError(t, h.sd.Save())

		h.sd.retargetTo(blockID, retargetOnPolka)
		require.Same(t, held, h.sd.ProposalWitness)
		h.recvBlock(p.parts)
		require.Same(t, held, h.sd.ProposalWitness)
		require.True(t, sidecarReady(&h.sd.RoundState))
	})

	t.Run("reuse from LockedWitness across round change and refresh stale ValidWitness", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		origRecvTime := time.Now().Add(-5 * time.Second).Truncate(time.Millisecond)
		h.recvProposalAt(p.proposal, origRecvTime)
		h.recvBlock(p.parts)
		staleValid := h.sd.ProposalWitness
		h.addPolka(1, blockID)

		// Lock holds the verified valid sidecar while ValidWitness is stale.
		h.recvWitness(p.witnessParts)
		verified := h.sd.ProposalWitness
		h.sd.updateLockedBlock()
		h.sd.ValidWitness = staleValid
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPropose
		require.NoError(t, h.sd.Save())

		prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
		h.drainInternalMsgs()
		h.recvProposal(prop2)
		h.recvBlock(p.parts)

		require.Same(t, verified, h.sd.ProposalWitness)
		require.Same(t, verified, h.sd.ValidWitness, "reusing LockedWitness also refreshes matching stale ValidWitness")
		require.Equal(t, origRecvTime, h.sd.ValidBlockRecvTime)
		require.Equal(t, cstypes.RoundStepPrevote, h.sd.Step)
		votes := extractPrevotes(h.drainInternalMsgs())
		require.Len(t, votes, 1)
		require.True(t, votes[0].BlockID.Equals(blockID))
	})

	t.Run("proposer reuses matching LockedWitness when ValidWitness is stale", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		h.addPolka(1, blockID)
		h.sd.updateLockedBlock()
		h.sd.ValidWitness = nil
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.drainInternalMsgs()
		h.enterPropose()

		qp := unpackQueuedProposal(t, h.drainInternalMsgs())
		require.Equal(t, blockID, qp.proposal.BlockID)
		require.Equal(t, int32(1), qp.proposal.POLRound)
		require.Len(t, qp.witnessParts, int(p.witnessParts.Total()))
	})

	t.Run("different block with same commitment never reuses valid or locked witness", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p1 := h.propose(nil, nil)
		blockID1 := p1.block.BlockID(p1.parts)
		h.recvProposal(p1.proposal)
		h.recvBlock(p1.parts)
		h.recvWitness(p1.witnessParts)
		held := h.sd.ProposalWitness
		h.addPolka(1, blockID1)
		h.sd.updateLockedBlock()
		require.NoError(t, h.sd.Save())

		// Different block sharing the same WitnessPartSetHeader and header hash.
		p2 := h.propose(func(b *types.Block) {
			b.CoreChainLockedHeight = p1.block.CoreChainLockedHeight + 1
			b.Txs = p1.block.Txs
			b.DataHash = p1.block.DataHash
			b.WitnessPartSetHeader = p1.block.WitnessPartSetHeader
		}, nil)
		blockID2 := p2.block.BlockID(p2.parts)
		require.False(t, blockID1.Equals(blockID2))
		require.Equal(t, p1.block.WitnessPartSetHeader, p2.block.WitnessPartSetHeader)

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPropose
		require.NoError(t, h.sd.Save())

		prop2 := h.reproposalFor(h.vss[0], 2, -1, p2.block, p2.parts)
		h.recvProposal(prop2)
		require.NotSame(t, held, h.sd.ProposalWitness)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())

		h.recvBlock(p2.parts)
		require.NotSame(t, held, h.sd.ProposalWitness)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		require.False(t, h.sd.isProposalComplete())
	})

	t.Run("incomplete or unverified witness in valid or locked slot is never reused", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.addPolka(1, blockID)

		incomplete := types.NewPartSetFromHeader(*p.block.WitnessPartSetHeader)
		_, err := incomplete.AddPart(p.witnessParts.GetPart(0))
		require.NoError(t, err)
		unusable := &cstypes.BlockWitness{
			Header:    *p.block.WitnessPartSetHeader,
			Parts:     incomplete,
			Verdict:   cstypes.WitnessValid,
			FromBlock: true,
		}
		unverified := &cstypes.BlockWitness{
			Header:    *p.block.WitnessPartSetHeader,
			Parts:     p.witnessParts,
			Verdict:   cstypes.WitnessValid,
			FromBlock: false,
		}
		h.sd.ValidWitness = unusable
		h.sd.LockedRound = 1
		h.sd.LockedBlock = p.block
		h.sd.LockedBlockParts = p.parts
		h.sd.LockedWitness = unverified
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.sd.Step = cstypes.RoundStepPropose
		require.NoError(t, h.sd.Save())

		prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
		h.recvProposal(prop2)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		require.False(t, h.sd.isProposalComplete())
	})
}

// TestWitnessVersionGateForProposalAndSlotReuse verifies that below
// CONSENSUS_VERSION_3 proposal creation, valid-block checks, and slot
// refresh/reuse ignore witness metadata and never queue witness parts.
func TestWitnessVersionGateForProposalAndSlotReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	blockID := p.block.BlockID(p.parts)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	h.recvWitness(p.witnessParts)
	validWitness := h.sd.ProposalWitness
	h.addPolka(1, blockID)

	// Switch the committed state below CONSENSUS_VERSION_3.
	h.sd.state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	h.sd.ValidWitness = &cstypes.BlockWitness{
		Header:    *p.block.WitnessPartSetHeader,
		Verdict:   cstypes.WitnessInvalid,
		FromBlock: true,
	}
	h.sd.LockedRound = 1
	h.sd.LockedBlock = p.block
	h.sd.LockedBlockParts = p.parts
	h.sd.LockedWitness = validWitness
	require.NoError(t, h.sd.Save())

	// Even with ValidWitness=WitnessInvalid and LockedWitness=WitnessValid,
	// version 2 ignores witness verdicts and never attaches witness headers or parts.
	proposer := h.proposaler()
	require.True(t, proposer.checkValidBlock(&h.sd.RoundState))
	h.enterRound(2)
	h.drainInternalMsgs()
	require.NoError(t, proposer.Create(h.ctx, h.sd.Height, h.sd.Round, &h.sd.RoundState))
	qp := unpackQueuedProposal(t, h.drainInternalMsgs())
	require.Equal(t, blockID, qp.proposal.BlockID)
	require.Equal(t, int32(1), qp.proposal.POLRound)
	require.Nil(t, qp.proposal.WitnessPartSetHeader)
	require.Empty(t, qp.witnessParts)

	// adoptBlockWitness, retargetTo, and updateValidBlock do not adopt/reuse/refresh before activation.
	h.sd.retargetTo(blockID, retargetOnPolka)
	require.Nil(t, h.sd.ProposalWitness)
	h.sd.ProposalBlock = p.block
	h.sd.ProposalBlockParts = p.parts
	h.sd.adoptBlockWitness()
	require.Nil(t, h.sd.ProposalWitness)
	prevValid := h.sd.ValidWitness
	h.sd.ProposalWitness = validWitness
	require.False(t, h.sd.updateValidBlock())
	require.Same(t, prevValid, h.sd.ValidWitness)
}

// TestAdoptBlockWitnessRestoresRetainedInvalidVerdict verifies that
// adoptBlockWitness restores a block-backed invalid verdict retained in the
// valid or locked slot only for the identical full BlockID and witness
// commitment, triggering the existing committed-block halt once the same
// assembled block is adopted, while keeping verified valid precedence, the
// parts-sending helper separate, and proposal-only and different block/header
// exclusions intact.
func TestAdoptBlockWitnessRestoresRetainedInvalidVerdict(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for _, slot := range []string{"valid", "locked"} {
		t.Run("restores from "+slot+" slot and halts on later-round commit", func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			p := h.propose(nil, nil)
			blockID := p.block.BlockID(p.parts)
			retainedInvalid := &cstypes.BlockWitness{
				Header:    *p.block.WitnessPartSetHeader,
				Verdict:   cstypes.WitnessInvalid,
				FromBlock: true,
				Fault:     types.ErrMalformedWitnessPair,
			}
			if slot == "valid" {
				h.sd.ValidRound = 1
				h.sd.ValidBlock = p.block
				h.sd.ValidBlockParts = p.parts
				h.sd.ValidWitness = retainedInvalid
			} else {
				h.sd.LockedRound = 1
				h.sd.LockedBlock = p.block
				h.sd.LockedBlockParts = p.parts
				h.sd.LockedWitness = retainedInvalid
			}
			require.NoError(t, h.sd.Save())

			h.enterRound(2)
			h.sd.Step = cstypes.RoundStepPropose
			h.sd.Commit = &types.Commit{Height: h.sd.Height, Round: 2, BlockID: blockID}
			require.NoError(t, h.sd.Save())

			// Parts-sending helper stays valid-only and never returns an invalid verdict.
			require.Nil(t, validBlockWitnessForCreate(&h.sd.RoundState))

			// Proposal alone must not restore a retained invalid verdict.
			prop2 := h.reproposalFor(h.vss[0], 2, 1, p.block, p.parts)
			h.recvProposal(prop2)
			require.NotSame(t, retainedInvalid, h.sd.ProposalWitness)
			require.Equal(t, cstypes.WitnessCollecting, h.verdict())
			require.False(t, h.sd.ProposalWitness.FromBlock)

			// Adopting the same assembled block restores the retained invalid verdict and halts.
			requireHalt(t, func() { h.recvBlock(p.parts) })
			require.Same(t, retainedInvalid, h.sd.ProposalWitness)
			require.Empty(t, h.app.requests())
		})
	}

	for _, tc := range []struct {
		name       string
		validFirst bool
	}{
		{name: "valid slot valid beats locked slot invalid", validFirst: true},
		{name: "locked slot valid beats valid slot invalid", validFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			p := h.propose(nil, nil)
			validWitness := &cstypes.BlockWitness{
				Header:    *p.block.WitnessPartSetHeader,
				Parts:     p.witnessParts,
				Verdict:   cstypes.WitnessValid,
				FromBlock: true,
			}
			retainedInvalid := &cstypes.BlockWitness{
				Header:    *p.block.WitnessPartSetHeader,
				Verdict:   cstypes.WitnessInvalid,
				FromBlock: true,
				Fault:     types.ErrMalformedWitnessPair,
			}
			h.sd.ValidRound = 1
			h.sd.ValidBlock = p.block
			h.sd.ValidBlockParts = p.parts
			h.sd.LockedRound = 1
			h.sd.LockedBlock = p.block
			h.sd.LockedBlockParts = p.parts
			if tc.validFirst {
				h.sd.ValidWitness = validWitness
				h.sd.LockedWitness = retainedInvalid
			} else {
				h.sd.ValidWitness = retainedInvalid
				h.sd.LockedWitness = validWitness
			}
			require.NoError(t, h.sd.Save())

			require.Same(t, validWitness, validBlockWitnessForCreate(&h.sd.RoundState))

			h.enterRound(2)
			h.sd.ProposalBlock = p.block
			h.sd.ProposalBlockParts = p.parts
			h.sd.ProposalWitness = nil
			h.sd.adoptBlockWitness()

			require.Same(t, validWitness, h.sd.ProposalWitness)
			require.Same(t, validWitness, h.sd.ValidWitness)
			require.Same(t, validWitness, h.sd.LockedWitness)
		})
	}

	t.Run("proposal-only retained invalid verdict is not restored", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		proposalOnlyInvalid := &cstypes.BlockWitness{
			Header:    *p.block.WitnessPartSetHeader,
			Verdict:   cstypes.WitnessInvalid,
			FromBlock: false,
			Fault:     types.ErrMalformedWitnessPair,
		}
		h.sd.ValidRound = 1
		h.sd.ValidBlock = p.block
		h.sd.ValidBlockParts = p.parts
		h.sd.ValidWitness = proposalOnlyInvalid
		h.sd.LockedRound = 1
		h.sd.LockedBlock = p.block
		h.sd.LockedBlockParts = p.parts
		h.sd.LockedWitness = proposalOnlyInvalid
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.sd.Commit = &types.Commit{Height: h.sd.Height, Round: 2, BlockID: blockID}
		h.sd.ProposalBlock = p.block
		h.sd.ProposalBlockParts = p.parts
		h.sd.ProposalWitness = nil
		h.sd.adoptBlockWitness()

		require.NotSame(t, proposalOnlyInvalid, h.sd.ProposalWitness)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		require.True(t, h.sd.ProposalWitness.FromBlock)
		require.NotPanics(t, func() { h.sd.haltOnInvalidCommittedBlock() })
	})

	t.Run("different block with same commitment does not restore retained invalid", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p1 := h.propose(nil, nil)
		blockID1 := p1.block.BlockID(p1.parts)
		p2 := h.propose(func(b *types.Block) {
			b.CoreChainLockedHeight = p1.block.CoreChainLockedHeight + 1
			b.Txs = p1.block.Txs
			b.DataHash = p1.block.DataHash
			b.WitnessPartSetHeader = p1.block.WitnessPartSetHeader
		}, nil)
		blockID2 := p2.block.BlockID(p2.parts)
		require.False(t, blockID1.Equals(blockID2))
		require.Equal(t, p1.block.WitnessPartSetHeader, p2.block.WitnessPartSetHeader)

		retainedInvalid := &cstypes.BlockWitness{
			Header:    *p1.block.WitnessPartSetHeader,
			Verdict:   cstypes.WitnessInvalid,
			FromBlock: true,
			Fault:     types.ErrMalformedWitnessPair,
		}
		h.sd.ValidRound = 1
		h.sd.ValidBlock = p1.block
		h.sd.ValidBlockParts = p1.parts
		h.sd.ValidWitness = retainedInvalid
		h.sd.LockedRound = 1
		h.sd.LockedBlock = p1.block
		h.sd.LockedBlockParts = p1.parts
		h.sd.LockedWitness = retainedInvalid
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.sd.Commit = &types.Commit{Height: h.sd.Height, Round: 2, BlockID: blockID2}
		h.sd.ProposalBlock = p2.block
		h.sd.ProposalBlockParts = p2.parts
		h.sd.ProposalWitness = nil
		h.sd.adoptBlockWitness()

		require.NotSame(t, retainedInvalid, h.sd.ProposalWitness)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		require.True(t, h.sd.ProposalWitness.FromBlock)
		require.NotPanics(t, func() { h.sd.haltOnInvalidCommittedBlock() })
	})

	t.Run("different witness header does not restore retained invalid", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		blockID := p.block.BlockID(p.parts)
		otherHeader := types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{0xee}, 32)}
		require.False(t, p.block.WitnessPartSetHeader.Equals(otherHeader))

		otherInvalid := &cstypes.BlockWitness{
			Header:    otherHeader,
			Verdict:   cstypes.WitnessInvalid,
			FromBlock: true,
			Fault:     types.ErrMalformedWitnessPair,
		}
		h.sd.ValidRound = 1
		h.sd.ValidBlock = p.block
		h.sd.ValidBlockParts = p.parts
		h.sd.ValidWitness = otherInvalid
		h.sd.LockedRound = 1
		h.sd.LockedBlock = p.block
		h.sd.LockedBlockParts = p.parts
		h.sd.LockedWitness = otherInvalid
		require.NoError(t, h.sd.Save())

		h.enterRound(2)
		h.sd.Commit = &types.Commit{Height: h.sd.Height, Round: 2, BlockID: blockID}
		h.sd.ProposalBlock = p.block
		h.sd.ProposalBlockParts = p.parts
		h.sd.ProposalWitness = nil
		h.sd.adoptBlockWitness()

		require.NotSame(t, otherInvalid, h.sd.ProposalWitness)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		require.True(t, h.sd.ProposalWitness.FromBlock)
		require.NotPanics(t, func() { h.sd.haltOnInvalidCommittedBlock() })
	})
}
