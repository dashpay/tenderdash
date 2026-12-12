package consensus

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// Before CONSENSUS_VERSION_3 a node records a peer's proposal as earlier
// releases do: field 10, within bounds or not, leaves no witness pair in the
// peer state and allocates nothing for it.
func TestPeerProposalWitnessFieldIgnoredBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, _ := newPreActivationState(ctx, t)
	stateData := cs.GetStateData()
	parts := fixedGossipParts()
	witness := testWitnessParts()
	blockID := types.BlockID{Hash: bytes.Repeat([]byte{0x11}, 32), PartSetHeader: parts.Header(),
		StateID: bytes.Repeat([]byte{0x22}, 32)}
	apply := func(t *testing.T, header *types.PartSetHeader) []byte {
		t.Helper()
		ps := NewPeerState(log.NewNopLogger(), "peer")
		ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: stateData.Height, Round: stateData.Round, Step: cstypes.RoundStepPropose})
		ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.StartTime = time.Time{} })
		ready := make(chan struct{})
		close(ready)
		r := &Reactor{logger: log.NewNopLogger(), state: cs, peers: map[types.NodeID]*PeerState{"peer": ps},
			readySignal: ready, Metrics: NopMetrics()}
		p := &types.Proposal{Type: tmproto.ProposalType, Height: stateData.Height, Round: stateData.Round,
			POLRound: -1, BlockID: blockID, Timestamp: time.Now(), Signature: bytes.Repeat([]byte{1}, 96),
			WitnessPartSetHeader: header}
		envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusDataChannel,
			Message: &tmcons.Proposal{Proposal: *p.ToProto()}}
		require.NoError(t, r.handleMessage(ctx, envelope, channelBundle{}))
		prs := ps.GetRoundState()
		require.True(t, prs.Proposal, "the proposal is recorded")
		require.Nil(t, prs.WitnessPartSetHeader)
		require.Nil(t, prs.WitnessParts)
		dump, err := ps.ToJSON()
		require.NoError(t, err)
		return dump
	}
	want := apply(t, nil)
	for name, header := range map[string]*types.PartSetHeader{
		"within bounds": headerPtr(witness.Header()),
		"out of bounds": {Total: 1 << 30, Hash: witness.Header().Hash},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, string(want), string(apply(t, header)))
		})
	}
}
