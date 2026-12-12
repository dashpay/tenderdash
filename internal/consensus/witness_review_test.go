package consensus

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

func isWitnessPartRecord(msg WALMessage) bool {
	mi, ok := msg.(msgInfo)
	if !ok {
		return false
	}
	_, ok = mi.Msg.(*WitnessPartMessage)
	return ok
}

// Before CONSENSUS_VERSION_3 the write-ahead log holds only records earlier
// releases can read: a witness part a peer sends for any height is not logged.
func TestWitnessPartNotLoggedBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, wal := newPreActivationState(ctx, t)
	sd := cs.GetStateData()

	r := &Reactor{logger: log.NewNopLogger(), state: cs}
	envelope := &p2p.Envelope{
		ChannelID: p2p.ConsensusDataChannel,
		Message:   &tmcons.WitnessPart{Height: sd.Height + 1, Part: *mustPartProto(t)},
	}
	require.ErrorIs(t, r.handleMessage(ctx, envelope, channelBundle{}), p2p.ErrUnrecognizedMessage)
	require.False(t, wal.contains(isWitnessPartRecord),
		"a pre-activation WAL must stay readable by releases without WitnessPart")
}

// From CONSENSUS_VERSION_3 a witness part for a height the node has left is
// dropped like a block part for it, not refused as unrecognized: an honest
// peer sends one whenever it has not yet seen the node move on.
func TestWitnessPartForPreviousHeightNotRefusedAfterActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, _, _ := newWitnessNode(ctx, t, 2)
	sd := cs.GetStateData()
	sd.Height = 5
	require.NoError(t, sd.Save())
	require.True(t, witnessRulesAt(&sd, sd.Height))

	r := &Reactor{logger: log.NewNopLogger(), state: cs}
	envelope := &p2p.Envelope{
		ChannelID: p2p.ConsensusDataChannel,
		Message:   &tmcons.WitnessPart{Height: sd.Height - 1, Part: *mustPartProto(t)},
	}
	err := r.handleMessage(ctx, envelope, channelBundle{})
	require.NotErrorIs(t, err, p2p.ErrUnrecognizedMessage, "a peer error evicts the honest sender")
}

// A polka that arrives before the block is assembled keeps the block's part
// set, and so must keep the sidecar collected for it (S "Processing a block":
// a sidecar is kept for as long as its block's parts are kept).
func TestPolkaBeforeBlockKeepsSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvWitness(p.witnessParts)
	require.True(t, h.sd.ProposalWitness.Parts.IsComplete())
	require.Nil(t, h.sd.ProposalBlock)

	h.vss[0].Round = h.round
	vals := h.sd.Validators
	for _, vote := range signVotes(h.ctx, t, tmproto.PrevoteType, h.sd.state.ChainID, p.proposal.BlockID, nil,
		vals.QuorumType, vals.QuorumHash, h.vss...) {
		h.recv(&VoteMessage{Vote: vote})
	}
	_, polka := h.sd.Votes.Prevotes(h.round).TwoThirdsMajority()
	require.True(t, polka)
	require.True(t, h.sd.ProposalBlockParts.HasHeader(p.proposal.BlockID.PartSetHeader), "block parts kept")
	require.NotNil(t, h.sd.ProposalWitness, "the sidecar collected for the kept block is dropped")
	require.True(t, h.sd.ProposalWitness.Parts.IsComplete())

	h.recvBlock(p.parts)
	require.Equal(t, cstypes.WitnessValid, h.verdict())
}

// A non-canonical cut found while the header was known only from the proposal
// carries over to the block assembled with that header, and a commit for that
// block stops the node.
func TestCarriedOverCutHaltsOnCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	sidecar := witnessesOf(t, p.block, p.witnessParts).Encode()
	cut := types.NewPartSetFromData(sidecar, 40000)
	require.Equal(t, uint32(2), cut.Total())
	p = h.propose(func(b *types.Block) {
		header := cut.Header()
		b.WitnessPartSetHeader = &header
	}, nil)

	h.recvProposal(p.proposal)
	require.NoError(t, h.addWitnessPart(cut.GetPart(0)))
	require.Equal(t, cstypes.WitnessInvalid, h.verdict())
	require.False(t, h.sd.ProposalWitness.FromBlock)
	require.Nil(t, h.sd.Proposal)

	h.recvBlock(p.parts)
	require.NotNil(t, h.sd.ProposalBlock)
	require.True(t, h.sd.ProposalWitness.FromBlock, "the verdict is the block's own")
	require.Equal(t, cstypes.WitnessInvalid, h.verdict())

	commit := h.commit(p.block.BlockID(p.parts))
	requireHalt(t, func() {
		ctx := msgInfoWithCtx(h.ctx, msgInfo{Msg: &CommitMessage{Commit: commit}, PeerID: "peer"})
		_ = h.cs.ctrl.Dispatch(ctx, &TryAddCommitEvent{Commit: commit, PeerID: "peer"}, &h.sd)
	})
	require.Empty(t, h.app.requests())
}

// The proposer of a CONSENSUS_VERSION_3 height signs the witness part set
// header into its proposal, logs its own witness parts, prevotes its own block
// and saves the block with its sidecar.
func TestOwnProposalWithSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, app, _ := newWitnessNode(ctx, t, 1)
	cs.config.DontAutoPropose = false
	wal := &recordingWAL{}
	cs.wal = wal
	height := cs.GetStateData().Height
	vctx := dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash)
	ownVote := subscribeToVoterBuffered(vctx, t, cs, cs.privValidator.ProTxHash)
	newBlock := subscribe(ctx, t, cs.eventBus, types.EventQueryNewBlock)

	// The node runs on into later heights; it is stopped, and its receive
	// routine waited for, before anything is checked.
	runCtx, stop := context.WithCancel(vctx)
	defer stop()
	stateData := cs.GetStateData()
	require.NoError(t, cs.ctrl.Dispatch(runCtx, &EnterNewRoundEvent{Height: height, Round: 0}, &stateData))
	require.NoError(t, stateData.Save())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		cs.receiveRoutine(runCtx, nil)
	}()
	ensurePrevote(t, ownVote, height, 0)
	ensureNewBlock(t, newBlock, height)
	stop()
	<-stopped

	bs := cs.blockStore.(*store.BlockStore)
	block := bs.LoadBlock(height)
	require.NotNil(t, block.WitnessPartSetHeader)
	require.Equal(t, store.WitnessStatusValidated, bs.LoadWitnessStatus(height))
	require.NotEmpty(t, bs.LoadWitnessData(height))

	wal.mtx.Lock()
	var signedHeader *types.PartSetHeader
	witnessRecords := 0
	for _, record := range wal.msgs {
		mi, ok := record.(msgInfo)
		if !ok || mi.PeerID != "" {
			continue
		}
		switch m := mi.Msg.(type) {
		case *ProposalMessage:
			if m.Proposal.Height == height {
				signedHeader = m.Proposal.WitnessPartSetHeader
			}
		case *WitnessPartMessage:
			if m.Height == height {
				witnessRecords++
			}
		}
	}
	wal.mtx.Unlock()
	require.NotNil(t, signedHeader)
	require.True(t, signedHeader.Equals(*block.WitnessPartSetHeader))
	require.Equal(t, int(block.WitnessPartSetHeader.Total), witnessRecords)

	for _, req := range app.requests() {
		require.False(t, req.WitnessesOmitted)
		require.Len(t, req.Witnesses, len(block.Txs))
	}
}
