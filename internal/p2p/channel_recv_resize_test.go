package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/go-kit/kit/metrics/discard"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	"github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/types"
)

func TestChannelRecvBudgetMessageShare(t *testing.T) {
	b := newChannelRecvBudget(100, 100, 2, discard.NewGauge())
	first, ok := b.charge("a", 1)
	require.True(t, ok)
	_, ok = b.charge("a", 1)
	require.True(t, ok)
	_, ok = b.charge("a", 1)
	require.False(t, ok, "a message over the peer's share must be refused")
	_, ok = b.charge("b", 1)
	require.True(t, ok)
	first.release()
	first.release()
	_, ok = b.charge("a", 1)
	require.True(t, ok)
	require.Equal(t, int64(3), b.used())
}

// TestChannelRecvBudgetResize changes the limits while messages are accounted.
func TestChannelRecvBudgetResize(t *testing.T) {
	b := newChannelRecvBudget(100, 60, 0, discard.NewGauge())
	a, ok := b.charge("a", 60)
	require.True(t, ok)

	b.resize(40, 20)
	require.Equal(t, int64(60), b.used(), "messages stay accounted when the cap shrinks")
	_, ok = b.charge("b", 1)
	require.False(t, ok, "nothing fits while more than the new cap is in use")
	a.release()
	require.Zero(t, b.used())
	small, ok := b.charge("a", 20)
	require.True(t, ok)
	_, ok = b.charge("a", 1)
	require.False(t, ok)

	b.resize(200, 150)
	big, ok := b.charge("a", 130)
	require.True(t, ok)
	big.release()
	small.release()
	require.Zero(t, b.used())
	require.Zero(t, b.peerCount())
}

// TestStockChannelsKeepQueueRoomForOtherPeers has one peer send small messages,
// while no reactor takes any, until the router drops one. The queue still takes
// small messages of another peer without waiting. The evidence and peer exchange
// channels, described in their own packages, are not covered.
func TestStockChannelsKeepQueueRoomForOtherPeers(t *testing.T) {
	bz := marshalMessage(t, &tmcons.HasVote{Height: 1}, nil)
	for id, desc := range ChannelDescriptors(config.DefaultConfig()) {
		t.Run(desc.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			m := newRecvBudgetMetrics()
			r := recvBudgetTestRouter(t, ctx, queueTypePriority, m.Metrics, false)
			ch, err := r.OpenChannel(ctx, desc)
			require.NoError(t, err)

			queued := 0
			for receiveFrom(ctx, t, r, m, id, "busy", 1, bz) {
				queued++
			}
			// Over a second of vote announcements of 400 validators; the error
			// channel, with the shortest queue, carries no messages.
			if id != ErrorChannel {
				require.Greater(t, queued, 2800)
			}
			others := desc.RecvBufferCapacity
			for i := 0; i < others; i++ {
				require.True(t, receiveFrom(ctx, t, r, m, id, "other", 1, bz))
			}
			receiveN(ctx, t, ch.Receive(ctx), queued+others)
			require.Zero(t, recvBudgetOf(r, id).peerCount())
		})
	}
}

// TestFIFOQueueHasNoMessageShare checks that a queue of the plain buffer size,
// too short to divide without dropping regular bursts, is not divided.
func TestFIFOQueueHasNoMessageShare(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := newRecvBudgetMetrics()
	r := recvBudgetTestRouter(t, ctx, queueTypeFifo, m.Metrics, false)
	desc := ConsensusChannelDescriptors()[ConsensusStateChannel]
	_, err := r.OpenChannel(ctx, desc)
	require.NoError(t, err)
	bz := marshalMessage(t, &tmcons.HasVote{Height: 1}, nil)
	for i := 0; i < desc.RecvBufferCapacity; i++ {
		require.True(t, receiveFrom(ctx, t, r, m, desc.ID, "peer", 1, bz))
	}
}

func TestResponseRecvLimits(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name      string
		size      int
		peerBytes int64
	}{
		{"small blocks get the floor", 3 * mib, 32 * mib},
		{"default block size", 22 * mib, 67*mib + recvChargeOverhead},
		{"the buffer never exceeds the message capacity", 60 * mib, 161*mib + recvChargeOverhead},
		{"never above the message capacity", 1000 * mib, 201*mib + recvChargeOverhead},
	} {
		limit, share := responseRecvLimits(tc.size, 100*mib)
		require.Equal(t, tc.peerBytes, share, tc.name)
		require.Equal(t, 2*share, limit, tc.name)
	}
}

// TestBlockSyncRecvLimitsFitTwoResponses checks that a full response fits while
// another peer holds its whole share, for several block sizes and the largest
// buffer a response may be received in.
func TestBlockSyncRecvLimitsFitTwoResponses(t *testing.T) {
	desc := ChannelDescriptors(config.DefaultConfig())[BlockSyncChannel]
	commit := representativeMessages()["block"].message.(*blocksync.BlockResponse).Commit
	commit.ThresholdVoteExtensions[0].Extension = make([]byte, maxMsgSize-10_000) // the most a commit message carries
	packet := conn.DefaultMConnConfig().MaxPacketMsgPayloadSize
	for _, blockBytes := range []int{1, 2 << 20, 9 << 20, int(types.DefaultBlockParams().MaxBytes), 64 << 20, types.MaxBlockSizeBytes - maxMsgSize} {
		bz := marshalMessage(t, &blocksync.BlockResponse{Block: make([]byte, blockBytes), Commit: commit},
			map[string]string{RequestIDAttribute: "00000000-0000-0000-0000-000000000000"})
		capacity := packet
		for capacity < len(bz) {
			capacity = min(2*capacity, desc.RecvMessageCapacity)
		}
		cost, ok := envelopeDecodeCost(bz)
		require.True(t, ok)
		charge := int64(capacity) + max(cost, recvChargeBytes(0, len(bz)))
		limit, share := responseRecvLimits(blockBytes+maxMsgSize, desc.RecvMessageCapacity)
		t.Logf("block %9d: charge %9d, share %9d, cap %9d", blockBytes, charge, share, limit)
		require.GreaterOrEqual(t, share, charge)
		require.GreaterOrEqual(t, limit-share, charge)
	}
}

// TestRouterSetRecvResponseSize sizes a channel before it is opened, while
// messages are queued, and after it is reopened.
func TestRouterSetRecvResponseSize(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := newRecvBudgetMetrics()
	r := recvBudgetTestRouter(t, ctx, queueTypePriority, m.Metrics, false)
	desc := ChannelDescriptors(config.DefaultConfig())[BlockSyncChannel]
	const large, small = 22 << 20, 3 << 20
	r.SetRecvResponseSize(desc.ID, large)
	chCtx, closeChannel := context.WithCancel(ctx)
	ch, err := r.OpenChannel(chCtx, desc)
	require.NoError(t, err)
	wantLarge, _ := responseRecvLimits(large, desc.RecvMessageCapacity)
	wantSmall, shareSmall := responseRecvLimits(small, desc.RecvMessageCapacity)
	require.Equal(t, wantLarge, r.RecvQueueBytesLimit(desc.ID))

	bz := marshalMessage(t, &blocksync.BlockResponse{Block: make([]byte, 15<<20)}, nil)
	require.True(t, receiveFrom(ctx, t, r, m, desc.ID, "a", 1, bz))
	require.True(t, receiveFrom(ctx, t, r, m, desc.ID, "a", 1, bz))
	r.SetRecvResponseSize(desc.ID, small)
	require.Equal(t, wantSmall, r.RecvQueueBytesLimit(desc.ID))
	require.Greater(t, recvBudgetOf(r, desc.ID).usedBy("a"), shareSmall)
	next := marshalMessage(t, &blocksync.BlockResponse{Block: make([]byte, 2<<20)}, nil)
	require.False(t, receiveFrom(ctx, t, r, m, desc.ID, "a", 1, next))
	receiveN(ctx, t, ch.Receive(ctx), 2)
	require.True(t, receiveFrom(ctx, t, r, m, desc.ID, "a", 1, next))

	closeChannel()
	require.Eventually(t, func() bool { return recvBudgetOf(r, desc.ID) == nil }, time.Second, time.Millisecond)
	_, err = r.OpenChannel(ctx, desc)
	require.NoError(t, err)
	require.Equal(t, wantSmall, r.RecvQueueBytesLimit(desc.ID))
}

func TestRouterSetRecvResponseSizeWithoutLimits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := recvBudgetTestRouter(t, ctx, queueTypePriority, NopMetrics(), true)
	desc := ChannelDescriptors(config.DefaultConfig())[BlockSyncChannel]
	_, err := r.OpenChannel(ctx, desc)
	require.NoError(t, err)
	r.SetRecvResponseSize(desc.ID, 3<<20)
	require.Nil(t, recvBudgetOf(r, desc.ID))
}
