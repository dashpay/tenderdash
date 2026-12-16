package consensus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	tmpubsub "github.com/dashpay/tenderdash/internal/pubsub"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// witnessRun is a running four-validator CONSENSUS_VERSION_3 node in round 1
// of its first height, whose proposer is the second validator.
type witnessRun struct {
	ctx     context.Context
	cs      *State
	app     *recordingApp
	vss     []*validatorStub
	height  int64
	round   int32
	p       proposal
	blockID types.BlockID
	ownVote <-chan tmpubsub.Message
	block   <-chan tmpubsub.Message
}

func newWitnessRun(ctx context.Context, t *testing.T) *witnessRun {
	t.Helper()
	cs, vss, app, _ := newWitnessNode(ctx, t, 4)
	sd := cs.GetStateData()
	r := &witnessRun{
		ctx:    dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash),
		cs:     cs,
		app:    app,
		vss:    vss,
		height: sd.Height,
		round:  1,
	}
	r.p = buildProposal(r.ctx, t, cs, &sd.RoundState, vss[1], r.round, nil, nil)
	r.blockID = r.p.block.BlockID(r.p.parts)
	r.ownVote = subscribeToVoterBuffered(ctx, t, cs, cs.privValidator.ProTxHash)
	r.block = subscribe(ctx, t, cs.eventBus, types.EventQueryNewBlock)
	return r
}

// start delivers the proposal and its block, and the sidecar when withSidecar,
// then starts the round.
func (r *witnessRun) start(t *testing.T, withSidecar bool) {
	t.Helper()
	require.NoError(t, r.cs.SetProposalAndBlock(r.ctx, r.p.proposal, r.p.parts, "peer"))
	if withSidecar {
		r.sendSidecar(t)
	}
	startTestRound(r.ctx, r.cs, r.height, r.round)
}

func (r *witnessRun) sendSidecar(t *testing.T) {
	t.Helper()
	for i := 0; i < int(r.p.witnessParts.Total()); i++ {
		msg := &WitnessPartMessage{Height: r.height, Round: r.round, Part: r.p.witnessParts.GetPart(i)}
		require.NoError(t, r.cs.msgInfoQueue.send(r.ctx, msg, "peer"))
	}
}

func (r *witnessRun) others(t *testing.T, voteType tmproto.SignedMsgType, blockID types.BlockID) {
	t.Helper()
	stateData := r.cs.GetStateData()
	signAddVotes(r.ctx, t, r.cs, voteType, stateData.state.ChainID, blockID, r.vss[1:]...)
}

// requireProcessedWithWitnesses checks that the application processed the
// block with its sidecar, and never without it.
func (r *witnessRun) requireProcessedWithWitnesses(t *testing.T) {
	t.Helper()
	requests := r.app.requests()
	require.NotEmpty(t, requests)
	for _, req := range requests {
		require.False(t, req.WitnessesOmitted)
		require.Len(t, req.Witnesses, len(r.p.block.Txs))
		require.NotNil(t, req.WitnessPartSetHeader)
	}
}

// A validator prevotes nil for a block whose sidecar it does not hold, and
// the application never sees the block without it.
func TestNilPrevoteWithoutSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := newWitnessRun(ctx, t)
	r.start(t, false)
	ensurePrevoteMatch(t, r.ownVote, r.height, r.round, nil)
	require.Empty(t, r.app.requests())
	require.True(t, r.cs.GetStateData().ProposalBlockParts.IsComplete())
}

// With its sidecar the block is prevoted, locked and precommitted, processed
// with its witnesses.
func TestVoteWithSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := newWitnessRun(ctx, t)
	r.start(t, true)
	ensurePrevoteMatch(t, r.ownVote, r.height, r.round, r.blockID.Hash)
	r.others(t, tmproto.PrevoteType, r.blockID)
	ensurePrecommitMatch(t, r.ownVote, r.height, r.round, r.blockID.Hash)
	require.NotNil(t, r.cs.GetStateData().LockedWitness)
	r.requireProcessedWithWitnesses(t)
}

// A sidecar that arrives after the node prevoted and precommitted nil is
// processed for the polka, and lets the node apply the commit that waited for
// it. The block is saved with its sidecar.
func TestLateSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := newWitnessRun(ctx, t)
	r.start(t, false)
	ensurePrevoteMatch(t, r.ownVote, r.height, r.round, nil)
	r.others(t, tmproto.PrevoteType, r.blockID)
	ensurePrecommitMatch(t, r.ownVote, r.height, r.round, nil)
	stateData := r.cs.GetStateData()
	require.Equal(t, int32(-1), stateData.LockedRound, "a block without its sidecar is not locked")

	t.Run("polka block processed", func(t *testing.T) {
		require.Empty(t, r.app.requests())
		r.sendSidecar(t)
		require.Eventually(t, func() bool { return len(r.app.requests()) > 0 }, 5*time.Second, 10*time.Millisecond)
		r.requireProcessedWithWitnesses(t)
	})
	t.Run("commit applied", func(t *testing.T) {
		r.others(t, tmproto.PrecommitType, r.blockID)
		ensureNewBlock(t, r.block, r.height)
		bs := r.cs.blockStore.(*store.BlockStore)
		require.True(t, r.blockID.Equals(bs.LoadBlockMeta(r.height).BlockID))
		require.Equal(t, store.WitnessStatusValidated, bs.LoadWitnessStatus(r.height))
		require.Equal(t, sidecarBytes(r.p.witnessParts), bs.LoadWitnessData(r.height))
	})
}

// +2/3 precommits for a block whose sidecar is not held leave the node waiting
// for the sidecar, not applying the block without it.
func TestCommitWaitsForSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r := newWitnessRun(ctx, t)
	r.start(t, false)
	ensurePrevoteMatch(t, r.ownVote, r.height, r.round, nil)
	r.others(t, tmproto.PrevoteType, r.blockID)
	ensurePrecommitMatch(t, r.ownVote, r.height, r.round, nil)
	r.others(t, tmproto.PrecommitType, r.blockID)
	ensureNoMessageBeforeTimeout(t, r.block, ensureTimeout, "the block was applied without its sidecar")
	require.Equal(t, cstypes.RoundStepApplyCommit, r.cs.GetStateData().Step)
	require.Empty(t, r.app.requests())

	r.sendSidecar(t)
	ensureNewBlock(t, r.block, r.height)
	require.True(t, r.blockID.Equals(r.cs.blockStore.LoadBlockMeta(r.height).BlockID))
	r.requireProcessedWithWitnesses(t)
}

func sidecarBytes(parts *types.PartSet) []byte {
	bz := make([]byte, 0, parts.ByteSize())
	for i := 0; i < int(parts.Total()); i++ {
		bz = append(bz, parts.GetPart(i).Bytes...)
	}
	return bz
}

// commit returns a commit of all the harness's validators for blockID.
func (h *witnessHarness) commit(blockID types.BlockID) *types.Commit {
	t := h.t
	t.Helper()
	privVals := make([]types.PrivValidator, 0, len(h.vss))
	for _, vs := range h.vss {
		privVals = append(privVals, vs.PrivValidator)
	}
	votes := types.NewVoteSet(h.sd.state.ChainID, h.sd.Height, h.round, tmproto.PrecommitType, h.sd.Validators)
	commit, err := factory.MakeCommit(h.ctx, blockID, h.sd.Height, h.round, votes, h.sd.Validators, privVals)
	require.NoError(t, err)
	return commit
}

// A verified commit for a held block whose sidecar is not held is parked like
// a commit for a missing block, and applied once the sidecar arrives.
func TestParkedCommitWaitsForSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	height := h.sd.Height
	commit := h.commit(p.block.BlockID(p.parts))

	h.recv(&CommitMessage{Commit: commit})
	require.Equal(t, commit, h.sd.Commit, "parked")
	require.Equal(t, height, h.sd.Height)
	require.Empty(t, h.app.requests())

	h.recvWitness(p.witnessParts)
	require.Equal(t, height+1, h.sd.Height, "applied")
	bs := h.cs.blockStore.(*store.BlockStore)
	require.Equal(t, store.WitnessStatusValidated, bs.LoadWitnessStatus(height))
	require.Equal(t, sidecarBytes(p.witnessParts), bs.LoadWitnessData(height))
}

// requireHalt checks that f stops the node over an invalid committed block.
func requireHalt(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		t.Helper()
		r := recover()
		err, ok := r.(error)
		require.True(t, ok, "no halt: %v", r)
		require.ErrorIs(t, err, ErrInvalidCommittedBlock)
	}()
	f()
}

// A committed block whose sidecar is invalid is reported and stops the node;
// it is never applied, nor processed without its witnesses.
func TestInvalidCommittedBlockHalts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("invalid sidecar", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		sidecar := sidecarOf(t, append(witnessesOf(t, p.block, p.witnessParts), []byte{1}))
		p = h.propose(func(b *types.Block) {
			header := sidecar.Header()
			b.WitnessPartSetHeader = &header
		}, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recv(&CommitMessage{Commit: h.commit(p.block.BlockID(p.parts))})
		require.NotNil(t, h.sd.Commit)
		require.NoError(t, h.addWitnessPart(sidecar.GetPart(0)))
		requireHalt(t, func() { _ = h.addWitnessPart(sidecar.GetPart(1)) })
		require.Empty(t, h.app.requests())
	})

	t.Run("commit for a block found invalid", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) { dropLastTx(b) }, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		commit := h.commit(p.block.BlockID(p.parts))
		requireHalt(t, func() {
			ctx := msgInfoWithCtx(h.ctx, msgInfo{Msg: &CommitMessage{Commit: commit}, PeerID: "peer"})
			_ = h.cs.ctrl.Dispatch(ctx, &TryAddCommitEvent{Commit: commit, PeerID: "peer"}, &h.sd)
		})
	})

	t.Run("commit for an envelope block without a witness header", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) { b.WitnessPartSetHeader = nil }, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		commit := h.commit(p.block.BlockID(p.parts))
		requireHalt(t, func() {
			ctx := msgInfoWithCtx(h.ctx, msgInfo{Msg: &CommitMessage{Commit: commit}, PeerID: "peer"})
			_ = h.cs.ctrl.Dispatch(ctx, &TryAddCommitEvent{Commit: commit, PeerID: "peer"}, &h.sd)
		})
		require.Empty(t, h.app.requests())
	})

	t.Run("parked commit for an envelope block without a witness header", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) { b.WitnessPartSetHeader = nil }, nil)
		commit := h.commit(p.block.BlockID(p.parts))
		h.recv(&CommitMessage{Commit: commit})
		require.Equal(t, commit, h.sd.Commit)
		requireHalt(t, func() { h.recvBlock(p.parts) })
		require.Empty(t, h.app.requests())
	})

	t.Run("application rejects", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.recvWitness(p.witnessParts)
		require.Equal(t, cstypes.WitnessValid, h.verdict())
		h.app.reject = true
		commit := h.commit(p.block.BlockID(p.parts))
		requireHalt(t, func() { _ = verifyProcessedCommit(h.ctx, h.cs.blockExecutor, &h.sd, commit) })
		requests := h.app.requests()
		require.Len(t, requests, 1)
		require.False(t, requests[0].WitnessesOmitted)
	})

	t.Run("application rejects a block without a sidecar", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) {
			dropLastTx(b)
			b.WitnessPartSetHeader = nil
		}, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		h.app.reject = true
		err := verifyProcessedCommit(h.ctx, h.cs.blockExecutor, &h.sd, h.commit(p.block.BlockID(p.parts)))
		require.ErrorIs(t, err, sm.ErrBlockRejected)
	})
}

// The proposal is complete only with the valid sidecar of a block that has one.
func TestProposalCompleteNeedsSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	require.False(t, h.sd.isProposalComplete(), "collecting")
	require.ErrorIs(t, h.sd.isValidForPrevote(), errSidecarNotHeld)

	held := h.sd.ProposalWitness
	h.sd.ProposalWitness = held.With(cstypes.WitnessInvalid, fmt.Errorf("test"))
	require.False(t, h.sd.isProposalComplete(), "invalid")
	require.ErrorIs(t, h.sd.isValidForPrevote(), errSidecarInvalid)
	require.ErrorIs(t, h.cs.blockExecutor.ensureProcess(h.ctx, &h.sd.RoundState, h.round), errSidecarInvalid)

	h.sd.ProposalWitness = held
	h.recvWitness(p.witnessParts)
	require.True(t, h.sd.isProposalComplete(), "valid")
	require.NoError(t, h.sd.isValidForPrevote())
	require.Empty(t, h.app.requests())
}

// A timely recorded valid block is proposed again even while its sidecar is
// still collecting, shares the sidecar once validated, and is refused when its
// sidecar is verified invalid.
func TestReproposalSidecarVerdicts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	h.sd.updateValidBlock()
	h.sd.ValidBlockRecvTime = time.Now()
	proposer := h.proposaler()
	require.True(t, proposer.checkValidBlock(&h.sd.RoundState), "timely valid block is re-proposed while sidecar is collecting")

	h.recvWitness(p.witnessParts)
	require.Equal(t, cstypes.WitnessValid, h.sd.ValidWitness.Verdict, "the valid slot shares the sidecar")
	require.True(t, proposer.checkValidBlock(&h.sd.RoundState))

	h.sd.ValidWitness = h.sd.ValidWitness.With(cstypes.WitnessInvalid, fmt.Errorf("test"))
	require.False(t, proposer.checkValidBlock(&h.sd.RoundState), "verified invalid sidecar causes a fresh proposal")
}

// A polka block whose sidecar is not held is not processed for its precommits,
// nor retried, until the sidecar arrives.
func TestPolkaBlockWaitsForSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	h.vss[0].Round = h.round
	vals := h.sd.Validators
	for _, vote := range signVotes(h.ctx, t, tmproto.PrevoteType, h.sd.state.ChainID, p.block.BlockID(p.parts), nil,
		vals.QuorumType, vals.QuorumHash, h.vss...) {
		added, err := h.sd.Votes.AddVote(vote)
		require.NoError(t, err)
		require.True(t, added)
	}

	exec := h.cs.blockExecutor
	exec.processPolkaBlock(h.ctx, &h.sd.RoundState)
	require.Nil(t, exec.polkaRetry)
	require.Empty(t, h.app.requests())

	h.recvWitness(p.witnessParts)
	exec.processPolkaBlock(h.ctx, &h.sd.RoundState)
	require.Len(t, h.app.requests(), 1)
	require.Nil(t, exec.polkaRetry)
}

// completedRecorder records the heights of the ProposalCompletedEvents it
// handles before passing them on.
type completedRecorder struct {
	ActionHandler
	heights []int64
}

func (r *completedRecorder) Execute(ctx context.Context, event StateEvent) error {
	r.heights = append(r.heights, event.Data.(*ProposalCompletedEvent).Height)
	return r.ActionHandler.Execute(ctx, event)
}

// A sidecar that lets a parked commit apply completes no proposal: the height
// it belongs to is closed.
func TestAppliedCommitCompletesNoProposal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	recorder := &completedRecorder{ActionHandler: h.cs.ctrl.actions[ProposalCompletedType]}
	h.cs.ctrl.actions[ProposalCompletedType] = recorder
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	height := h.sd.Height
	h.recv(&CommitMessage{Commit: h.commit(p.block.BlockID(p.parts))})
	recorder.heights = nil

	h.recvWitness(p.witnessParts)
	require.Equal(t, height+1, h.sd.Height, "applied")
	require.Empty(t, recorder.heights)
}
