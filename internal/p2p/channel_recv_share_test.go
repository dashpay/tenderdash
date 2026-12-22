package p2p

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/kit/metrics/discard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	"github.com/dashpay/tenderdash/types"
)

func (b *channelRecvBudget) usedBy(peer types.NodeID) int64 {
	b.peerMtx.Lock()
	defer b.peerMtx.Unlock()
	return b.peers[peer]
}

func (b *channelRecvBudget) peerCount() int {
	b.peerMtx.Lock()
	defer b.peerMtx.Unlock()
	return len(b.peers)
}

func TestRecvPeerShare(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name     string
		capacity int
		limit    int64
		want     int64
	}{
		{"two thirds", mib, 96 * mib, 64 * mib},
		{"at least one maximum-size message", 100 * mib, 217 * mib, 201*mib + recvChargeOverhead},
		{"never above the cap", 1000, 3024, 3024},
	} {
		require.Equal(t, tc.want, recvPeerShare(tc.limit, ChannelDescriptor{RecvMessageCapacity: tc.capacity}), tc.name)
	}
}

func TestChannelRecvBudgetPeerShare(t *testing.T) {
	b := newChannelRecvBudget(100, 60, discard.NewGauge())
	first, ok := b.charge("a", 40)
	require.True(t, ok)
	second, ok := b.charge("a", 20)
	require.True(t, ok, "a peer may use its whole share")
	_, ok = b.charge("a", 1)
	require.False(t, ok, "a charge over the peer's share must be refused")
	require.Equal(t, int64(60), b.used(), "a refused charge must not be accounted")

	other, ok := b.charge("b", 40)
	require.True(t, ok, "the rest of the cap is open to other peers")
	_, ok = b.charge("b", 1)
	require.False(t, ok, "the cap applies to all peers together")
	require.Equal(t, int64(40), b.usedBy("b"))

	first.release()
	first.release()
	require.Equal(t, int64(20), b.usedBy("a"))
	second.release()
	other.release()
	require.Zero(t, b.used())
	require.Zero(t, b.peerCount(), "a peer without charges must leave no entry")
}

// TestChannelRecvBudgetPeerShareConcurrent charges and releases from several
// goroutines per peer, as when a peer reconnects while its messages are queued.
func TestChannelRecvBudgetPeerShareConcurrent(t *testing.T) {
	const share = 60
	b := newChannelRecvBudget(100, share, discard.NewGauge())
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(peer types.NodeID) {
			defer wg.Done()
			for n := int64(0); n < 2000; n++ {
				charge, ok := b.charge(peer, n%share+1)
				assert.LessOrEqual(t, b.usedBy(peer), int64(share))
				assert.LessOrEqual(t, b.used(), int64(100))
				if ok {
					runtime.Gosched()
					charge.release()
				}
			}
		}(types.NodeID(fmt.Sprint(i % 4)))
	}
	wg.Wait()
	require.Zero(t, b.used())
	require.Zero(t, b.peerCount())
}

// receiveFrom has the router receive one message from peer and reports whether
// it was queued.
func receiveFrom(ctx context.Context, t *testing.T, r *Router, m recvBudgetMetrics, chID ChannelID, peer types.NodeID, connID uint64, bz []byte) bool {
	t.Helper()
	dropped := m.dropped(t, chID)
	conn := &channelConn{chID: chID, payloads: [][]byte{bz}}
	require.ErrorIs(t, r.receivePeer(ctx, ctx, peer, conn, connID), io.EOF)
	return m.dropped(t, chID) == dropped
}

// TestStockChannelsKeepRoomForOtherPeers has one peer send on each channel,
// while no reactor takes messages, until the router drops one. Messages of
// another peer are still queued. Channels with small messages only are left out:
// their queue is full by message count, and receiving waits, before a peer
// reaches its share.
func TestStockChannelsKeepRoomForOtherPeers(t *testing.T) {
	messages := representativeMessages()
	for id, name := range map[ChannelID]string{
		ConsensusStateChannel: "valid block",
		ConsensusDataChannel:  "block part",
		ConsensusVoteChannel:  "vote",
		VoteSetBitsChannel:    "vote set bits",
		BlockSyncChannel:      "block",
		MempoolChannel:        "transaction with witness",
		SnapshotChannel:       "snapshot",
		ChunkChannel:          "chunk",
		LightBlockChannel:     "light block",
	} {
		desc := ChannelDescriptors(config.DefaultConfig())[id]
		t.Run(desc.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			m := newRecvBudgetMetrics()
			r := recvBudgetTestRouter(t, ctx, queueTypePriority, m.Metrics, false)
			ch, err := r.OpenChannel(ctx, desc)
			require.NoError(t, err)
			b := recvBudgetOf(r, id)

			message, other := messages[name].message, messages[name].message
			if id == BlockSyncChannel { // a priority queue takes messages of up to defaultCapacity
				message = &blocksync.BlockResponse{Block: make([]byte, 15<<20)}
				other = &blocksync.BlockResponse{Block: make([]byte, 5<<20)}
			}
			bz := marshalMessage(t, message, nil)
			queued := 0
			for receiveFrom(ctx, t, r, m, id, "busy", 1, bz) {
				queued++
			}
			require.GreaterOrEqual(t, queued, messages[name].perPeer)
			require.LessOrEqual(t, b.usedBy("busy"), b.peerShare)

			require.True(t, receiveFrom(ctx, t, r, m, id, "other", 1, marshalMessage(t, other, nil)))
			require.Positive(t, b.usedBy("other"))

			receiveN(ctx, t, ch.Receive(ctx), queued+1)
			require.Zero(t, b.used())
			require.Zero(t, b.peerCount())
		})
	}
}

// TestRecvPeerShareFollowsPeerAcrossConnections ends a peer's connection while
// its messages are queued: they count towards its share until they are taken,
// also when it reconnects.
func TestRecvPeerShareFollowsPeerAcrossConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := newRecvBudgetMetrics()
	r := recvBudgetTestRouter(t, ctx, queueTypePriority, m.Metrics, false)
	const chID = ChannelID(0x70)
	ch, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: chID, Name: "a", Priority: 1,
		RecvMessageCapacity: 1 << 20, RecvBufferCapacity: 64})
	require.NoError(t, err)
	b := recvBudgetOf(r, chID)
	bz := mempoolPayload(t, 900_000)

	queued := 0
	for receiveFrom(ctx, t, r, m, chID, "peer", 1, bz) {
		queued++
	}
	require.False(t, receiveFrom(ctx, t, r, m, chID, "peer", 2, bz), "a new connection must not add to the share")

	iter := ch.Receive(ctx)
	receiveN(ctx, t, iter, 1)
	require.True(t, receiveFrom(ctx, t, r, m, chID, "peer", 2, bz))
	receiveN(ctx, t, iter, queued)
	require.Zero(t, b.used())
	require.Zero(t, b.peerCount())
}
