package consensus

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	kitprometheus "github.com/go-kit/kit/metrics/prometheus"
	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/internal/consensus/mocks"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	sm "github.com/dashpay/tenderdash/internal/state"
	statemocks "github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/bits"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// testWitnessParts is a sidecar of two parts.
func testWitnessParts() *types.PartSet {
	return types.NewPartSetFromData(bytes.Repeat([]byte{0x77}, int(types.BlockPartSizeBytes)+100), types.BlockPartSizeBytes)
}

func headerPtr(h types.PartSetHeader) *types.PartSetHeader { return &h }

func headerProto(h types.PartSetHeader) *tmproto.PartSetHeader {
	pb := h.ToProto()
	return &pb
}

func TestNewValidBlockWitnessFields(t *testing.T) {
	parts := fixedGossipParts()
	witness := testWitnessParts()
	legacy := &NewValidBlockMessage{Height: 7, Round: 2, BlockPartSetHeader: parts.Header(), BlockParts: parts.BitArray()}

	t.Run("full-length witness hash round trip", func(t *testing.T) {
		msg := *legacy
		msg.WitnessPartSetHeader, msg.WitnessParts = headerPtr(witness.Header()), witness.BitArray()
		pb, err := MsgToProto(&msg)
		require.NoError(t, err)
		got, err := MsgFromProtoMsg(pb)
		require.NoError(t, err)
		require.Equal(t, &msg, got)
	})
	t.Run("absent fields are not encoded", func(t *testing.T) {
		pb, err := MsgToProto(legacy)
		require.NoError(t, err)
		nvb := pb.GetNewValidBlock()
		require.Nil(t, nvb.WitnessPartSetHeader)
		require.Nil(t, nvb.WitnessParts)
	})

	tooMany := types.PartSetHeader{Total: types.MaxBlockPartsCount + 1, Hash: witness.Header().Hash}
	testCases := map[string]struct {
		header *types.PartSetHeader
		parts  *bits.BitArray
	}{
		"bits of the wrong length": {headerPtr(witness.Header()), bits.NewBitArray(3)},
		"header without bits":      {headerPtr(witness.Header()), nil},
		"bits without a header":    {nil, bits.NewBitArray(2)},
		"total zero":               {&types.PartSetHeader{Hash: witness.Header().Hash}, nil},
		"total above the bound":    {&tooMany, bits.NewBitArray(int(tooMany.Total))},
		"empty hash":               {&types.PartSetHeader{Total: 2}, bits.NewBitArray(2)},
		"short hash":               {&types.PartSetHeader{Total: 2, Hash: []byte{1}}, bits.NewBitArray(2)},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			msg := *legacy
			msg.WitnessPartSetHeader, msg.WitnessParts = tc.header, tc.parts
			require.Error(t, msg.ValidateBasic())
		})
	}
}

func TestRoundStateNewValidBlockWitnessFields(t *testing.T) {
	parts := fixedGossipParts()
	witness := testWitnessParts()
	collecting := types.NewPartSetFromHeader(witness.Header())
	_, err := collecting.AddPart(witness.GetPart(1))
	require.NoError(t, err)
	testCases := map[string]struct {
		witness  *cstypes.BlockWitness
		wantBits *bits.BitArray
	}{
		"no sidecar": {},
		"collecting": {&cstypes.BlockWitness{Header: witness.Header(), Parts: collecting}, collecting.BitArray()},
		"valid":      {&cstypes.BlockWitness{Header: witness.Header(), Parts: witness, Verdict: cstypes.WitnessValid}, witness.BitArray()},
		"invalid":    {&cstypes.BlockWitness{Header: witness.Header(), Verdict: cstypes.WitnessInvalid}, nil},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			rs := cstypes.RoundState{Height: 7, Round: 2, ProposalBlockParts: parts, ProposalWitness: tc.witness}
			nvb := rs.NewValidBlockMessage()
			if tc.wantBits == nil {
				require.Nil(t, nvb.WitnessPartSetHeader)
				require.Nil(t, nvb.WitnessParts)
				return
			}
			require.Equal(t, headerProto(witness.Header()), nvb.WitnessPartSetHeader)
			require.Equal(t, tc.wantBits.ToProto(), nvb.WitnessParts)
		})
	}
}

func TestPeerStateWitnessParts(t *testing.T) {
	parts := fixedGossipParts()
	other := types.NewPartSetFromData([]byte("another block"), types.BlockPartSizeBytes)
	witness := testWitnessParts()
	blockID := types.BlockID{Hash: bytes.Repeat([]byte{0x11}, 32), PartSetHeader: parts.Header()}
	proposal := &types.Proposal{Height: 7, Round: 2, POLRound: -1, BlockID: blockID, WitnessPartSetHeader: headerPtr(witness.Header())}
	fresh := func() *PeerState {
		ps := NewPeerState(log.NewNopLogger(), "peer")
		ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: 7, Round: 2, Step: cstypes.RoundStepPropose})
		return ps
	}
	requireCollects := func(t *testing.T, ps *PeerState, marked ...int) {
		t.Helper()
		prs := ps.GetRoundState()
		require.NotNil(t, prs.WitnessPartSetHeader)
		require.Equal(t, witness.Header(), *prs.WitnessPartSetHeader)
		want := bits.NewBitArray(int(witness.Total()))
		for _, i := range marked {
			want.SetIndex(i, true)
		}
		require.Equal(t, want.String(), prs.WitnessParts.String())
	}
	requireNone := func(t *testing.T, ps *PeerState) {
		t.Helper()
		prs := ps.GetRoundState()
		require.Nil(t, prs.WitnessPartSetHeader)
		require.Nil(t, prs.WitnessParts)
	}
	nvb := func(blockParts *types.PartSet, header *types.PartSetHeader, held *bits.BitArray) *NewValidBlockMessage {
		return &NewValidBlockMessage{Height: 7, Round: 2, BlockPartSetHeader: blockParts.Header(),
			BlockParts: bits.NewBitArray(int(blockParts.Total())), WitnessPartSetHeader: header, WitnessParts: held}
	}

	t.Run("a proposal names the sidecar of its block", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		requireCollects(t, ps)
		ps.SetHasWitnessPart(7, 2, 1)
		requireCollects(t, ps, 1)
	})
	t.Run("not when the peer collects another block", func(t *testing.T) {
		ps := fresh()
		ps.ApplyNewValidBlockMessage(nvb(other, nil, nil))
		ps.SetHasProposal(proposal)
		requireNone(t, ps)
	})
	t.Run("a NewValidBlock sets, replaces and clears", func(t *testing.T) {
		ps := fresh()
		held := bits.NewBitArray(int(witness.Total()))
		held.SetIndex(0, true)
		ps.ApplyNewValidBlockMessage(nvb(parts, headerPtr(witness.Header()), held))
		requireCollects(t, ps, 0)
		ps.ApplyNewValidBlockMessage(nvb(parts, headerPtr(witness.Header()), bits.NewBitArray(int(witness.Total()))))
		requireCollects(t, ps)
		ps.ApplyNewValidBlockMessage(nvb(parts, nil, nil))
		requireNone(t, ps)
	})
	t.Run("a new round clears", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: 7, Round: 3, Step: cstypes.RoundStepPropose})
		requireNone(t, ps)
	})
	t.Run("a received commit advances the height", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		ps.SetHasCommit(&types.Commit{Height: 8, Round: 0})
		requireNone(t, ps)
	})
	t.Run("a sent commit advances the round", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		ps.SetCommitSent(&types.Commit{Height: 7, Round: 3})
		requireNone(t, ps)
	})
	t.Run("a commit announcement advances the round", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		ps.ApplyHasCommitMessage(&HasCommitMessage{Height: 7, Round: 3})
		requireNone(t, ps)
	})
	t.Run("old and current commits preserve progress", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		ps.SetHasWitnessPart(7, 2, 1)
		ps.SetHasCommit(&types.Commit{Height: 7, Round: 1})
		ps.SetCommitSent(&types.Commit{Height: 7, Round: 2})
		requireCollects(t, ps, 1)
	})
	t.Run("a part of another height or round is not marked", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		ps.SetHasWitnessPart(8, 2, 0)
		ps.SetHasWitnessPart(7, 1, 0)
		requireCollects(t, ps)
	})
	t.Run("a copy is deep", func(t *testing.T) {
		ps := fresh()
		ps.SetHasProposal(proposal)
		prs := ps.GetRoundState()
		prs.WitnessParts.SetIndex(0, true)
		prs.WitnessPartSetHeader.Hash[0] ^= 0xff
		requireCollects(t, ps)
	})
}

func TestWitnessGossipPartsReceived(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	received := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "received"}, []string{"matches_current"})
	h.cs.metrics.WitnessGossipPartsReceived = kitprometheus.NewCounter(received)
	requireCounts := func(added, unmatched float64) {
		t.Helper()
		for label, want := range map[string]float64{"true": added, "false": unmatched} {
			var metric dto.Metric
			require.NoError(t, received.WithLabelValues(label).Write(&metric))
			require.Equal(t, want, metric.GetCounter().GetValue(), "matches_current=%s", label)
		}
	}

	p := h.propose(nil, nil)
	part := p.witnessParts.GetPart(0)
	require.NoError(t, h.addWitnessPart(part), "no sidecar under way")
	requireCounts(0, 1)
	h.recvProposal(p.proposal)
	msg := &WitnessPartMessage{Height: h.sd.Height + 1, Round: h.round, Part: part}
	event := &AddWitnessPartEvent{Msg: msg, PeerID: "peer"}
	require.NoError(t, h.cs.ctrl.Dispatch(h.ctx, event, &h.sd))
	requireCounts(0, 2)
	require.ErrorIs(t, h.addWitnessPart(testWitnessParts().GetPart(0)), types.ErrInvalidWitnessPart)
	requireCounts(0, 3)

	action := h.cs.ctrl.Get(AddWitnessPartType).(*AddWitnessPartAction)
	clock := clockwork.NewFakeClock()
	budget := newBlockPartProofBudget(withBlockPartProofClock(clock))
	budget.chargeFailure("peer", false, blockPartProofBurstBytes)
	action.blockParts.partProofBudget = budget
	drops := &recordingCounter{}
	h.cs.metrics.BlockPartProofDrops = drops
	require.NoError(t, h.addWitnessPart(part), "over budget")
	require.Equal(t, 1.0, drops.value)
	requireCounts(0, 3)
	msg.Height = h.sd.Height
	event.FromReplay = true
	require.NoError(t, h.cs.ctrl.Dispatch(h.ctx, event, &h.sd))
	requireCounts(1, 3)
	clock.Advance(time.Minute)
	require.NoError(t, h.addWitnessPart(part), "duplicate")
	requireCounts(1, 3)
	require.NoError(t, h.addWitnessPart(p.witnessParts.GetPart(1)))
	requireCounts(2, 3)
}

// newWitnessReactor is a reactor of a CONSENSUS_VERSION_3 node that allows
// witnesses, with one peer, out of block sync.
func newWitnessReactor(ctx context.Context, t *testing.T) (*Reactor, *PeerState, *State) {
	t.Helper()
	cs, _, _, _ := newWitnessNode(ctx, t, 2)
	ps := NewPeerState(log.NewNopLogger(), "peer")
	stateData := cs.GetStateData()
	ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: stateData.Height, Round: stateData.Round, Step: cstypes.RoundStepPropose})
	ready := make(chan struct{})
	close(ready)
	r := &Reactor{
		logger:      log.NewNopLogger(),
		state:       cs,
		peers:       map[types.NodeID]*PeerState{"peer": ps},
		readySignal: ready,
		Metrics:     NopMetrics(),
	}
	return r, ps, cs
}

func TestReactorWitnessPeerState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	parts := fixedGossipParts()
	witness := testWitnessParts()

	t.Run("NewValidBlock fields are applied", func(t *testing.T) {
		r, ps, cs := newWitnessReactor(ctx, t)
		stateData := cs.GetStateData()
		rs := cstypes.RoundState{Height: stateData.Height, Round: stateData.Round, ProposalBlockParts: parts,
			ProposalWitness: &cstypes.BlockWitness{Header: witness.Header(), Parts: witness}}
		envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusStateChannel, Message: rs.NewValidBlockMessage()}
		require.NoError(t, r.handleMessage(ctx, envelope, channelBundle{}))
		prs := ps.GetRoundState()
		require.NotNil(t, prs.WitnessPartSetHeader)
		require.Equal(t, witness.Header(), *prs.WitnessPartSetHeader)
		require.True(t, prs.WitnessParts.IsFull())
	})
	t.Run("malformed NewValidBlock fields are invalid data", func(t *testing.T) {
		r, _, cs := newWitnessReactor(ctx, t)
		stateData := cs.GetStateData()
		header := headerProto(witness.Header())
		blockHeader := parts.Header()
		msg := &tmcons.NewValidBlock{
			Height: stateData.Height, Round: stateData.Round,
			BlockPartSetHeader: blockHeader.ToProto(), BlockParts: parts.BitArray().ToProto(),
			WitnessPartSetHeader: header, WitnessParts: bits.NewBitArray(5).ToProto(),
		}
		envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusStateChannel, Message: msg}
		require.ErrorIs(t, r.handleMessage(ctx, envelope, channelBundle{}), p2p.ErrInvalidData)
	})
	t.Run("a received witness part is the peer's", func(t *testing.T) {
		r, ps, cs := newWitnessReactor(ctx, t)
		counter := &recordingCounter{}
		r.Metrics.WitnessParts = counter
		stateData := cs.GetStateData()
		ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
			prs.WitnessPartSetHeader = headerPtr(witness.Header())
			prs.WitnessParts = bits.NewBitArray(int(witness.Total()))
		})
		part, err := witness.GetPart(1).ToProto()
		require.NoError(t, err)
		envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusDataChannel,
			Message: &tmcons.WitnessPart{Height: stateData.Height, Round: stateData.Round, Part: *part}}
		require.NoError(t, r.handleMessage(ctx, envelope, channelBundle{}))
		require.True(t, ps.GetRoundState().WitnessParts.GetIndex(1))
		require.Equal(t, 1.0, counter.value)
	})
	t.Run("a catch-up part for this node's height is taken, a lower height's dropped", func(t *testing.T) {
		r, _, cs := newWitnessReactor(ctx, t)
		counter := &recordingCounter{}
		r.Metrics.WitnessParts = counter
		stateData := cs.GetStateData()
		part, err := witness.GetPart(0).ToProto()
		require.NoError(t, err)
		// A peer ahead serves the height this node is on, under the round the
		// block was committed in.
		for _, h := range []int64{stateData.Height, stateData.Height - 1} {
			envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusDataChannel,
				Message: &tmcons.WitnessPart{Height: h, Round: stateData.Round + 3, Part: *part}}
			require.NoError(t, r.handleMessage(ctx, envelope, channelBundle{}), "height %d", h)
		}
		require.Equal(t, 1.0, counter.value, "only the part for this node's height reaches the data handler")
	})
	t.Run("a received proposal names a sidecar only within its bounds", func(t *testing.T) {
		for name, header := range map[string]*types.PartSetHeader{
			"within":        headerPtr(witness.Header()),
			"out of bounds": {Total: 1 << 30, Hash: witness.Header().Hash},
		} {
			t.Run(name, func(t *testing.T) {
				r, ps, cs := newWitnessReactor(ctx, t)
				stateData := cs.GetStateData()
				blockID := types.BlockID{Hash: bytes.Repeat([]byte{0x11}, 32), PartSetHeader: parts.Header(),
					StateID: bytes.Repeat([]byte{0x22}, 32)}
				p := &types.Proposal{Type: tmproto.ProposalType, Height: stateData.Height, Round: stateData.Round,
					POLRound: -1, BlockID: blockID, Timestamp: time.Now(), Signature: bytes.Repeat([]byte{1}, 96),
					WitnessPartSetHeader: header}
				envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusDataChannel,
					Message: &tmcons.Proposal{Proposal: *p.ToProto()}}
				require.NoError(t, r.handleMessage(ctx, envelope, channelBundle{}))
				prs := ps.GetRoundState()
				require.True(t, prs.Proposal)
				if header.Total == 1<<30 {
					require.Nil(t, prs.WitnessParts)
					return
				}
				require.Equal(t, int(header.Total), prs.WitnessParts.Size())
			})
		}
	})
}

func TestP2PMsgSenderSendsWitnessPartOnDataChannel(t *testing.T) {
	var (
		mtx              sync.Mutex
		onData, onOthers []proto.Message
	)
	data := &recordingChannel{mtx: &mtx, sent: &onData}
	others := &recordingChannel{mtx: &mtx, sent: &onOthers}
	ps := NewPeerState(log.NewNopLogger(), "peer")
	sender := &p2pMsgSender{logger: log.NewNopLogger(), ps: ps,
		chans: channelBundle{data: data, state: others, vote: others, voteSet: others}}
	part, err := testWitnessParts().GetPart(0).ToProto()
	require.NoError(t, err)
	require.NoError(t, sender.send(context.Background(), &tmcons.WitnessPart{Height: 1, Part: *part}))
	require.Len(t, onData, 1)
	require.Empty(t, onOthers)
}

// witnessGossipFixture is a peer at height 10, round 1, and what this node
// holds of a block and its sidecar there.
type witnessGossipFixture struct {
	valSet    *types.ValidatorSet
	validator crypto.ProTxHash
	parts     *types.PartSet
	witness   *types.PartSet
	params    types.ConsensusParams
}

func newWitnessGossipFixture(t *testing.T) witnessGossipFixture {
	t.Helper()
	valSet, _ := factory.MockValidatorSet()
	params := factory.ConsensusParams(version3Params)
	params.Block.MaxWitnessBytes = 1 << 20
	return witnessGossipFixture{
		valSet:    valSet,
		validator: valSet.GetProTxHashes()[0],
		parts:     fixedGossipParts(),
		witness:   testWitnessParts(),
		params:    *params,
	}
}

// peer returns the state of a peer at height and round that holds the block
// and collects the sidecar named by witnessHeader, holding none of its parts.
func (f witnessGossipFixture) peer(proTxHash crypto.ProTxHash, height int64, round int32,
	witnessHeader types.PartSetHeader) *PeerState {
	ps := NewPeerState(log.NewNopLogger(), "peer")
	ps.ProTxHash = proTxHash
	ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
		prs.Height, prs.Round = height, round
		prs.ProposalBlockPartSetHeader = f.parts.Header()
		prs.ProposalBlockParts = f.parts.BitArray()
		prs.WitnessPartSetHeader = &witnessHeader
		prs.WitnessParts = bits.NewBitArray(int(witnessHeader.Total))
	})
	return ps
}

func (f witnessGossipFixture) stateData(rs cstypes.RoundState) StateData {
	rs.Height = 10
	if rs.Round == 0 {
		rs.Round = 1
	}
	return StateData{RoundState: rs, state: sm.State{Validators: f.valSet, ConsensusParams: f.params}}
}

func (f witnessGossipFixture) held(verdict cstypes.WitnessVerdict) *cstypes.BlockWitness {
	return &cstypes.BlockWitness{Header: f.witness.Header(), Parts: f.witness, Verdict: verdict, FromBlock: true}
}

func (suite *GossipHandlerTestSuite) TestDataGossipHandlerServesWitnessParts() {
	ctx := context.Background()
	f := newWitnessGossipFixture(suite.T())
	other := types.NewPartSetFromData([]byte("another sidecar"), types.BlockPartSizeBytes).Header()
	missingBlockPart := func(ps *PeerState) {
		ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
			prs.ProposalBlockParts = bits.NewBitArray(int(f.parts.Total()))
		})
	}
	testCases := []struct {
		name      string
		peer      *PeerState
		rs        cstypes.RoundState
		v2        bool
		prepare   func(*PeerState)
		served    *types.PartSet
		blockPart bool
	}{
		{
			name:   "the round's sidecar to a validator collecting it",
			peer:   f.peer(f.validator, 10, 1, f.witness.Header()),
			rs:     cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessCollecting)},
			served: f.witness,
		},
		{
			name: "not another sidecar",
			peer: f.peer(f.validator, 10, 1, other),
			rs:   cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)},
		},
		{
			name: "not to a non-validator without the commit",
			peer: f.peer(crypto.RandProTxHash(), 10, 1, f.witness.Header()),
			rs:   cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)},
		},
		{
			name:    "to a non-validator with the commit",
			peer:    f.peer(crypto.RandProTxHash(), 10, 1, f.witness.Header()),
			prepare: func(ps *PeerState) { ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.HasCommit = true }) },
			rs:      cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)},
			served:  f.witness,
		},
		{
			name:   "the valid block's sidecar to a peer in an earlier round",
			peer:   f.peer(f.validator, 10, 0, f.witness.Header()),
			rs:     cstypes.RoundState{Round: 2, ValidRound: 0, ValidBlockParts: f.parts, ValidWitness: f.held(cstypes.WitnessValid)},
			served: f.witness,
		},
		{
			name:   "the locked block's sidecar to a peer in an earlier round",
			peer:   f.peer(f.validator, 10, 0, f.witness.Header()),
			rs:     cstypes.RoundState{Round: 2, LockedRound: 0, LockedBlockParts: f.parts, LockedWitness: f.held(cstypes.WitnessValid)},
			served: f.witness,
		},
		{
			name: "not an invalid sidecar",
			peer: f.peer(f.validator, 10, 1, f.witness.Header()),
			rs: cstypes.RoundState{ProposalBlockParts: f.parts,
				ProposalWitness: &cstypes.BlockWitness{Header: f.witness.Header(), Verdict: cstypes.WitnessInvalid}},
		},
		{
			name: "not before CONSENSUS_VERSION_3",
			peer: f.peer(f.validator, 10, 1, f.witness.Header()),
			rs:   cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)},
			v2:   true,
		},
		{
			name: "not to a peer holding every part",
			peer: f.peer(f.validator, 10, 1, f.witness.Header()),
			prepare: func(ps *PeerState) {
				ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.WitnessParts = f.witness.BitArray() })
			},
			rs: cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)},
		},
		{
			name:      "a block part and a witness part in one pass",
			peer:      f.peer(f.validator, 10, 1, f.witness.Header()),
			prepare:   missingBlockPart,
			rs:        cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)},
			served:    f.witness,
			blockPart: true,
		},
	}
	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			if tc.prepare != nil {
				tc.prepare(tc.peer)
			}
			stateData := f.stateData(tc.rs)
			if tc.v2 {
				stateData.state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
			}
			if tc.served != nil {
				partsMatchedBy := mock.MatchedBy(func(parts *types.PartSet) bool { return parts == tc.served })
				suite.fakeGossiper.On("GossipWitnessPart", ctx, mock.Anything, mock.Anything, partsMatchedBy).Once()
			}
			blockParts := suite.fakeGossiper.On("GossipProposalBlockParts", ctx, mock.Anything, mock.Anything)
			if tc.blockPart {
				blockParts.Once()
			} else {
				// The peer holds every block part, so this sends none.
				blockParts.Maybe()
			}
			suite.fakeBlockStore.On("Base").Return(int64(1)).Maybe()
			dataGossipHandler(tc.peer, log.NewNopLogger(), suite.fakeBlockStore, suite.fakeGossiper)(ctx, stateData)
		})
	}
}

// newRecordingGossiper is the gossiper of a peer whose data-channel sends it
// records, over blockStore.
func newRecordingGossiper(ps *PeerState, blockStore sm.BlockStore) (*msgGossiper, *[]proto.Message) {
	var (
		mtx  sync.Mutex
		sent []proto.Message
	)
	rec := &recordingChannel{mtx: &mtx, sent: &sent}
	logger := log.NewNopLogger()
	return &msgGossiper{
		logger:     logger,
		ps:         ps,
		msgSender:  &p2pMsgSender{logger: logger, ps: ps, chans: channelBundle{state: rec, data: rec, vote: rec, voteSet: rec}},
		blockStore: &blockRepository{BlockStore: blockStore, logger: logger},
		optimistic: true,
		clock:      clockwork.NewFakeClock(),
	}, &sent
}

func TestGossipWitnessPart(t *testing.T) {
	f := newWitnessGossipFixture(t)
	ps := f.peer(f.validator, 10, 0, f.witness.Header())
	gossiper, sent := newRecordingGossiper(ps, statemocks.NewBlockStore(t))
	rs := cstypes.RoundState{Height: 10, Round: 2}
	for range f.witness.Total() {
		gossiper.GossipWitnessPart(context.Background(), rs, ps.GetRoundState(), f.witness)
	}
	require.Len(t, *sent, int(f.witness.Total()))
	seen := map[uint32]bool{}
	for _, msg := range *sent {
		wp := msg.(*tmcons.WitnessPart)
		require.Equal(t, int64(10), wp.Height)
		require.Equal(t, int32(2), wp.Round)
		seen[wp.Part.Index] = true
	}
	require.Len(t, seen, int(f.witness.Total()), "each part once")
	require.True(t, ps.GetRoundState().WitnessParts.IsFull(), "marked as the peer's")
}

func TestGossipWitnessPartForCatchup(t *testing.T) {
	ctx := context.Background()
	f := newWitnessGossipFixture(t)
	const height, round = int64(5), int32(3)
	meta := &types.BlockMeta{BlockID: types.BlockID{Hash: bytes.Repeat([]byte{0x11}, 32), PartSetHeader: f.parts.Header()}, Round: round}
	other := types.NewPartSetFromData([]byte("another sidecar"), types.BlockPartSizeBytes)
	otherBlock := &types.BlockMeta{BlockID: types.BlockID{Hash: meta.BlockID.Hash, PartSetHeader: other.Header()}, Round: round}
	testCases := []struct {
		name   string
		header types.PartSetHeader
		meta   *types.BlockMeta
		stored *types.PartSet
		served bool
	}{
		{name: "the stored sidecar the peer collects", header: f.witness.Header(), meta: meta, stored: f.witness, served: true},
		{name: "not another sidecar", header: other.Header(), meta: meta, stored: f.witness},
		{name: "not for another block", header: f.witness.Header(), meta: otherBlock, stored: f.witness},
		{name: "not one the store lacks", header: f.witness.Header(), meta: meta},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ps := f.peer(f.validator, height, 0, tc.header)
			blockStore := statemocks.NewBlockStore(t)
			blockStore.On("LoadBlockMeta", height).Return(tc.meta).Maybe()
			blockStore.On("LoadWitnessPart", height, mock.Anything).Return(func(_ int64, index int) *types.Part {
				if tc.stored == nil {
					return nil
				}
				return tc.stored.GetPart(index)
			}).Maybe()
			blockStore.On("Base").Return(int64(1)).Maybe()
			blockStore.On("Height").Return(int64(9)).Maybe()
			gossiper, sent := newRecordingGossiper(ps, blockStore)
			gossiper.GossipPartsForCatchup(ctx, ps.GetRoundState(), true)
			if !tc.served {
				require.Empty(t, *sent)
				return
			}
			require.Len(t, *sent, 1)
			wp := (*sent)[0].(*tmcons.WitnessPart)
			require.Equal(t, height, wp.Height)
			require.Equal(t, round, wp.Round)
			require.True(t, ps.GetRoundState().WitnessParts.GetIndex(int(wp.Part.Index)), "marked as the peer's")
		})
	}
}

type catchupFixture struct {
	witnessGossipFixture
	ps    *PeerState
	store *statemocks.BlockStore
	sent  *[]proto.Message
	clock *clockwork.FakeClock
	tick  func()
}

func newCatchupFixture(t *testing.T, missingBlockParts int, witnessAvailable bool) catchupFixture {
	t.Helper()
	f := newWitnessGossipFixture(t)
	const height = int64(5)
	ps := f.peer(f.validator, height, 0, f.witness.Header())
	ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
		for i := range missingBlockParts {
			prs.ProposalBlockParts.SetIndex(i, false)
		}
		prs.HasCommit = true
	})
	blockStore := statemocks.NewBlockStore(t)
	blockStore.On("Base").Return(int64(1))
	blockStore.On("LoadBlockMeta", height).Return(&types.BlockMeta{BlockID: types.BlockID{PartSetHeader: f.parts.Header()}})
	blockStore.On("LoadBlockPart", height, mock.Anything).Return(func(_ int64, index int) *types.Part {
		return f.parts.GetPart(index)
	})
	blockStore.On("LoadWitnessPart", height, mock.Anything).Return(func(_ int64, index int) *types.Part {
		if !witnessAvailable {
			return nil
		}
		return f.witness.GetPart(index)
	})
	gossiper, sent := newRecordingGossiper(ps, blockStore)
	clock := clockwork.NewFakeClock()
	gossiper.clock = clock
	handler := dataGossipHandler(ps, log.NewNopLogger(), blockStore, gossiper)
	rs := f.stateData(cstypes.RoundState{})
	return catchupFixture{f, ps, blockStore, sent, clock, func() { handler(context.Background(), rs) }}
}

func TestCatchupServesNewWitnessAnnouncement(t *testing.T) {
	for name, missing := range map[string]int{"after block pass": 1, "during block pass": 2} {
		t.Run(name, func(t *testing.T) {
			f := newCatchupFixture(t, missing, true)
			f.ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
				prs.WitnessPartSetHeader, prs.WitnessParts = nil, nil
			})
			f.tick()
			require.Len(t, *f.sent, 1)
			require.IsType(t, &tmcons.BlockPart{}, (*f.sent)[0])
			f.clock.Advance(time.Millisecond)
			f.ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
				prs.ProposalBlockParts = f.parts.BitArray()
				prs.WitnessPartSetHeader = headerPtr(f.witness.Header())
				prs.WitnessParts = bits.NewBitArray(int(f.witness.Total()))
			})
			f.tick()
			require.Len(t, *f.sent, 2)
			require.IsType(t, &tmcons.WitnessPart{}, (*f.sent)[1])
			f.tick()
			require.True(t, f.ps.GetRoundState().WitnessParts.IsFull())
		})
	}
}

func TestCatchupMissingWitnessPreservesBlockPass(t *testing.T) {
	f := newCatchupFixture(t, 3, false)
	for i := 1; i <= 3; i++ {
		f.tick()
		require.Len(t, *f.sent, i)
		part := (*f.sent)[i-1].(*tmcons.BlockPart)
		f.ps.SetHasProposalBlockPart(part.Height, part.Round, int(part.Part.Index))
		f.store.AssertNumberOfCalls(t, "LoadWitnessPart", 1)
	}
	f.clock.Advance(catchupResendInterval - time.Nanosecond)
	f.tick()
	f.store.AssertNumberOfCalls(t, "LoadBlockMeta", 3)
	f.clock.Advance(time.Nanosecond)
	f.tick()
	f.store.AssertNumberOfCalls(t, "LoadWitnessPart", 2)
	f.store.AssertNumberOfCalls(t, "LoadBlockPart", 3)
}

func TestCatchupBlockAndWitnessPartsUseSameResendInterval(t *testing.T) {
	f := newCatchupFixture(t, 1, true)

	f.tick()
	require.Len(t, *f.sent, 2)
	require.IsType(t, &tmcons.BlockPart{}, (*f.sent)[0])
	require.IsType(t, &tmcons.WitnessPart{}, (*f.sent)[1])
	f.ps.SetHasProposalBlockPart(5, 0, 0)
	f.clock.Advance(100 * time.Millisecond)
	f.tick()
	require.Len(t, *f.sent, 3)
	require.IsType(t, &tmcons.WitnessPart{}, (*f.sent)[2])
	require.True(t, f.ps.GetRoundState().WitnessParts.IsFull(), "the second tick serves the other witness part")

	// The peer reports a missing block and witness part again before the pass can replay.
	f.ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) {
		prs.ProposalBlockParts.SetIndex(0, false)
		prs.WitnessParts.SetIndex(0, false)
	})
	f.clock.Advance(catchupResendInterval - 100*time.Millisecond - time.Nanosecond)
	for range 4 {
		f.tick()
	}
	f.store.AssertNumberOfCalls(t, "LoadBlockPart", 1)
	f.store.AssertNumberOfCalls(t, "LoadWitnessPart", 2)
	f.store.AssertNumberOfCalls(t, "LoadBlockMeta", 2)
	require.Len(t, *f.sent, 3)

	f.clock.Advance(time.Nanosecond)
	f.tick()
	f.store.AssertNumberOfCalls(t, "LoadBlockPart", 2)
	f.store.AssertNumberOfCalls(t, "LoadWitnessPart", 2)
	f.clock.Advance(100 * time.Millisecond)
	f.tick()
	f.store.AssertNumberOfCalls(t, "LoadWitnessPart", 3)
	require.Len(t, *f.sent, 5)
}

// A peer behind this node that announced the sidecar of the block it holds
// is sent its parts from the store, next to the catch-up block parts and commit.
func TestDataGossipHandlerCatchesUpWitnessParts(t *testing.T) {
	ctx := context.Background()
	f := newWitnessGossipFixture(t)
	const height = int64(5)
	ps := f.peer(f.validator, height, 0, f.witness.Header())
	ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.HasCommit = true })
	gossiper := mocks.NewGossiper(t)
	gossiper.On("GossipPartsForCatchup", ctx, mock.Anything, true).Once()
	gossiper.On("GossipCommit", ctx, mock.Anything, mock.Anything).Once()
	blockStore := statemocks.NewBlockStore(t)
	blockStore.On("Base").Return(int64(1))
	dataGossipHandler(ps, log.NewNopLogger(), blockStore, gossiper)(ctx, f.stateData(cstypes.RoundState{}))
}

// A node that assembles a block whose sidecar no proposal named starts
// collecting the sidecar and tells its peers which parts it holds, through the
// reactor alone: the public event bus sees no valid-block event for it.
func TestAnnounceWitnessSetFromBlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for name, withProposal := range map[string]bool{"from the block": false, "from the proposal": true} {
		t.Run(name, func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			var announced []*tmcons.NewValidBlock
			h.cs.emitter.AddListener(witnessSetEventName, func(data eventemitter.EventData) error {
				announced = append(announced, data.(*cstypes.RoundState).NewValidBlockMessage())
				return nil
			})
			p := h.propose(nil, nil)
			if withProposal {
				h.recvProposal(p.proposal)
			} else {
				h.recv(&CommitMessage{Commit: h.commit(p.block.BlockID(p.parts))})
			}
			h.recvBlock(p.parts)
			if withProposal {
				require.Empty(t, announced)
				return
			}
			require.Len(t, announced, 1)
			require.Equal(t, headerProto(p.witnessParts.Header()), announced[0].WitnessPartSetHeader)
			require.Equal(t, bits.NewBitArray(int(p.witnessParts.Total())).ToProto(), announced[0].WitnessParts)
			require.True(t, announced[0].IsCommit)
		})
	}
}

// makeWitnessNetwork returns the states of a CONSENSUS_VERSION_3 chain of
// nodes validators that allows witnesses; every block they build has a sidecar
// of two parts.
func makeWitnessNetwork(ctx context.Context, t *testing.T, nodes int, testName string) []*State {
	t.Helper()
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	genDoc, privVals := factory.RandGenesisDoc(nodes, factory.ConsensusParams(version3Params))
	logger := consensusLogger(t)
	states := make([]*State, nodes)
	for i := range states {
		state, err := sm.MakeGenesisState(genDoc)
		require.NoError(t, err)
		cfg, err := ResetConfig(t, fmt.Sprintf("%s_%d", testName, i))
		require.NoError(t, err)
		ensureDir(t, filepath.Dir(cfg.Consensus.WalFile()), 0700)
		app, err := kvstore.NewMemoryApp(kvstore.WithLogger(logger),
			kvstore.WithPrepareTxsFunc(prepareWithEnvelope(testWitnessSize)),
			kvstore.WithDuplicateRequestDetection(false))
		require.NoError(t, err)
		t.Cleanup(func() { _ = app.Close() })
		vals := types.TM2PB.ValidatorUpdates(state.Validators)
		_, err = app.InitChain(ctx, &abci.RequestInitChain{ValidatorSet: &vals})
		require.NoError(t, err)
		proTxHash, err := privVals[i].GetProTxHash(ctx)
		require.NoError(t, err)
		states[i] = newStateWithConfigAndBlockStore(dash.ContextWithProTxHash(ctx, proTxHash), t,
			logger.With("validator", i), cfg, state, privVals[i], app, store.NewBlockStore(dbm.NewMemDB()),
			WithTimeoutTicker(newTickerFunc()()))
		allowWitnesses(t, states[i])
	}
	return states
}

// requireStoredSidecars checks that the node stored a validated sidecar with
// every block up to height.
func requireStoredSidecars(t *testing.T, cs *State, height int64) {
	t.Helper()
	bs := cs.blockStore.(*store.BlockStore)
	for h := int64(1); h <= height; h++ {
		block := bs.LoadBlock(h)
		require.NotNil(t, block, "height %d", h)
		require.NotNil(t, block.WitnessPartSetHeader, "height %d has a sidecar", h)
		require.Equal(t, store.WitnessStatusValidated, bs.LoadWitnessStatus(h), "height %d", h)
		require.NotEmpty(t, bs.LoadWitnessData(h), "height %d", h)
	}
}

// Validators of a CONSENSUS_VERSION_3 chain whose every block has a sidecar
// commit several heights: each gets the sidecar from the proposer through
// gossip, which it needs to vote.
func TestReactorWitnessNetworkProgresses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes, heights = 4, int64(3)
	states := makeWitnessNetwork(ctx, t, nodes, "consensus_witness_network_test")
	rts := setup(ctx, t, nodes, states, 100)
	rts.switchToConsensus(ctx)
	for height := int64(1); height <= heights; height++ {
		var hash []byte
		for _, sub := range rts.subs {
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			require.NotNil(t, block.WitnessPartSetHeader, "the block has a sidecar")
			if hash == nil {
				hash = block.Hash()
			}
			require.Equal(t, hash, []byte(block.Hash()))
		}
	}
	for _, cs := range states {
		requireStoredSidecars(t, cs, heights)
	}
}

// partition drops every message to and from one node while it is on.
type partition struct {
	node types.NodeID
	on   atomic.Bool
}

type partitionedChannel struct {
	p2p.Channel
	from types.NodeID
	p    *partition
}

func (ch *partitionedChannel) Send(ctx context.Context, envelope p2p.Envelope) error {
	if ch.p.on.Load() && (ch.from == ch.p.node || envelope.To == ch.p.node) {
		return nil
	}
	return ch.Channel.Send(ctx, envelope)
}

// A validator cut off while the others commit several heights, every block
// with a sidecar, catches up through consensus once it is back: its peers send
// it each committed block, its commit and, once it collects the block's
// sidecar, the sidecar's parts from their stores.
func TestReactorCatchesUpCommittedHeightWithSidecar(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes, heights = 4, int64(3)
	states := makeWitnessNetwork(ctx, t, nodes, "consensus_witness_catchup_test")
	lagger := &partition{}
	rts := setupWithChannels(ctx, t, nodes, states, 100,
		func(nodeID types.NodeID, _ p2p.ChannelID, ch p2p.Channel) p2p.Channel {
			return &partitionedChannel{Channel: ch, from: nodeID, p: lagger}
		})
	// Set before the partition is turned on, which publishes it to the senders.
	lagger.node = rts.network.NodeByProTxHash(states[nodes-1].privValidator.ProTxHash).NodeID
	lagger.on.Store(true)
	rts.switchToConsensus(ctx)

	hashes := make([][]byte, 0, heights)
	for height := int64(1); height <= heights; height++ {
		for nodeID, sub := range rts.subs {
			if nodeID == lagger.node {
				continue
			}
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			if len(hashes) < int(height) {
				hashes = append(hashes, block.Hash())
			}
		}
	}
	require.Equal(t, int64(1), states[nodes-1].GetStateData().Height, "cut off at the first height")

	lagger.on.Store(false)
	for height := int64(1); height <= heights; height++ {
		block := nextBlock(ctx, t, rts.subs[lagger.node])
		require.Equal(t, height, block.Height)
		require.Equal(t, hashes[height-1], []byte(block.Hash()))
	}
	requireStoredSidecars(t, states[nodes-1], heights)
}

// A receiver checks a witness part against the consensus version of its own
// height, so a node on the last height before activation refuses a part for
// the next one as unrecognized. Gossip therefore sends a peer witness parts
// only for the height it announced, from this node's round or from the store,
// never for a later height.
func TestWitnessPartsOnlyForThePeersHeight(t *testing.T) {
	ctx := context.Background()
	f := newWitnessGossipFixture(t)
	const ours = int64(10)
	meta := &types.BlockMeta{BlockID: types.BlockID{Hash: bytes.Repeat([]byte{0x11}, 32), PartSetHeader: f.parts.Header()}}
	testCases := []struct {
		name       string
		peerHeight int64
		// stored is the sidecar the store holds at the peer's height, if any.
		stored *types.PartSet
		sent   bool
	}{
		{name: "a peer on the last height before activation", peerHeight: ours - 1},
		{name: "a peer at a stored height with a sidecar", peerHeight: ours - 1, stored: f.witness, sent: true},
		{name: "a peer at this node's height", peerHeight: ours, sent: true},
		{name: "a peer ahead of this node", peerHeight: ours + 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// The peer collects the very sidecar this node holds for its round.
			ps := f.peer(f.validator, tc.peerHeight, 0, f.witness.Header())
			ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.HasCommit = true })
			blockStore := statemocks.NewBlockStore(t)
			blockStore.On("Base").Return(int64(1)).Maybe()
			blockStore.On("LoadBlockMeta", tc.peerHeight).Return(meta).Maybe()
			blockStore.On("LoadWitnessPart", tc.peerHeight, mock.Anything).Return(func(_ int64, index int) *types.Part {
				if tc.stored == nil {
					return nil
				}
				return tc.stored.GetPart(index)
			}).Maybe()
			gossiper, sent := newRecordingGossiper(ps, blockStore)
			stateData := f.stateData(cstypes.RoundState{ProposalBlockParts: f.parts, ProposalWitness: f.held(cstypes.WitnessValid)})
			require.Equal(t, ours, stateData.Height)
			handler := dataGossipHandler(ps, log.NewNopLogger(), blockStore, gossiper)
			for range f.witness.Total() {
				handler(ctx, stateData)
			}
			witnessParts := 0
			for _, msg := range *sent {
				if wp, ok := msg.(*tmcons.WitnessPart); ok {
					witnessParts++
					require.Equal(t, tc.peerHeight, wp.Height, "a part for a height the peer did not announce")
				}
			}
			if tc.sent {
				require.Equal(t, int(f.witness.Total()), witnessParts)
			} else {
				require.Zero(t, witnessParts)
			}
		})
	}
}
