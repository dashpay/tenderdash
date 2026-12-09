package consensus

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/types"
)

// From CONSENSUS_VERSION_3 a witness part for a height the node has left,
// sent by a connected peer, is dropped in the reactor: no peer error, and
// nothing reaches the state machine or its write-ahead log. A part for the
// node's height from the same peer is passed on.
func TestStaleWitnessPartNotPassedOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, _, _ := newWitnessNode(ctx, t, 2)
	sd := cs.GetStateData()
	sd.Height = 5
	require.NoError(t, sd.Save())
	require.True(t, witnessPartsRecognized(&sd))
	go cs.msgInfoQueue.fanIn(ctx)
	defer cs.msgInfoQueue.stop()

	const peer = types.NodeID("peer")
	ps := NewPeerState(log.NewNopLogger(), peer)
	ps.SetLaneAdmission(0, cs.msgInfoQueue.admitPeer(peer))
	synced := make(chan struct{})
	close(synced)
	r := &Reactor{logger: log.NewNopLogger(), state: cs, peers: map[types.NodeID]*PeerState{peer: ps}, readySignal: synced,
		Metrics: NopMetrics()}
	send := func(height int64) error {
		return r.handleMessage(ctx, &p2p.Envelope{
			From:      peer,
			ChannelID: p2p.ConsensusDataChannel,
			Message:   &tmcons.WitnessPart{Height: height, Part: *mustPartProto(t)},
		}, channelBundle{})
	}

	require.NoError(t, send(sd.Height-1))
	select {
	case mi := <-cs.msgInfoQueue.read():
		t.Fatalf("a stale witness part reached the state machine: %T for height %d",
			mi.Msg, mi.Msg.(*WitnessPartMessage).Height)
	case <-time.After(200 * time.Millisecond):
	}

	require.NoError(t, send(sd.Height))
	select {
	case mi := <-cs.msgInfoQueue.read():
		require.Equal(t, sd.Height, mi.Msg.(*WitnessPartMessage).Height)
	case <-time.After(5 * time.Second):
		t.Fatal("a witness part for the node's height was not passed on")
	}
}
