package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/types"
)

// The consensus reactor's own bounds start where the router hands a message
// over. Everything a peer sends before that sits in the router's shared inbound
// queue for the channel — one queue for every peer — so what that queue will
// hold, and what it does when it will hold no more, is part of what a flood
// costs this node.
//
// This records occupancy and drops under a stalled consumer.
func TestLoadRouterSharedQueueOccupancyAndDrops(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Use a small queue to reach its ceiling quickly.
	const capacity = 8
	q := newRouterPriorityQueue(t, ctx, capacity)
	// The queue holds envelopes in its buffers and scheduler, plus one
	// waiting for room. That pending envelope stops it taking further input.
	ceiling := cap(q.enqueueCh) + cap(q.dequeueCh) + q.maxLen + 1

	// Nothing drains while this runs, which is the case that matters: a
	// consumer keeping up leaves the queue empty whatever arrives. Offering
	// stops at the first envelope the queue does not take.
	const offered = 40 * capacity * capacity
	evicted := make(chan struct{}, offered)
	accepted := 0
	for accepted < offered {
		e := Envelope{ChannelID: ConsensusVoteChannel, Message: &tmcons.Vote{}}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { evicted <- struct{}{} })
		if !offerWithin(q, e, 100*time.Millisecond) {
			break
		}
		accepted++
	}

	held, dropped := drainQueue(t, ctx, q, evicted, accepted)
	reportf(t, "shared inbound queue with buffer size %d: %d envelopes offered, %d accepted before the sender "+
		"had to wait, %d retained (ceiling %d), %d evicted",
		capacity, offered, accepted, held, ceiling, dropped)

	require.LessOrEqual(t, held, ceiling,
		"the shared inbound queue retained more than its ceiling, so its memory is unbounded")
	require.Positive(t, held, "the queue retained nothing, so it was never exercised")
	require.Less(t, accepted, offered, "the producer should wait when the inbound queue fills")
	require.Zero(t, dropped, "a full inbound queue should make the producer wait")

	// What the same arithmetic gives at the shipped capacities. These are the
	// figures the consensus-side ceilings sit behind: the peer lanes bound what
	// this node has admitted, and this bounds what is waiting to be.
	for _, chDesc := range ConsensusChannelDescriptors() {
		size := chDesc.RecvBufferCapacity
		chQueue := newRouterPriorityQueue(t, ctx, size)
		reportf(t, "channel %q: receive buffer size %d, shared inbound queue holds up to %d envelopes of up to %d bytes",
			chDesc.Name, size, cap(chQueue.enqueueCh)+cap(chQueue.dequeueCh)+chQueue.maxLen+1, chDesc.RecvMessageCapacity)
	}
}

// An inbound consensus queue that fills must make the sender wait rather than
// quietly throw messages away: a drop there is invisible to the consensus
// reactor's own accounting and to the operator alike, since nothing counts it.
//
// The mempool channel opts into dropping by setting an enqueue timeout. The
// consensus channels must not, and this fails if one starts to — not because
// dropping is wrong in itself, but because there is no metric to see it by.
func TestLoadConsensusChannelsDoNotSilentlyTimeOutOnEnqueue(t *testing.T) {
	for _, chDesc := range ConsensusChannelDescriptors() {
		require.Zero(t, chDesc.EnqueueTimeout,
			"channel %q would drop inbound messages on a full queue, and nothing counts those drops",
			chDesc.Name)
	}
}

// newRouterPriorityQueue builds the queue a router configured with the
// priority queue type opens for a channel with the given receive buffer size.
func newRouterPriorityQueue(t *testing.T, ctx context.Context, size int) *pqScheduler {
	t.Helper()
	r, err := NewRouter(log.NewNopLogger(), NopMetrics(), nil, nil,
		func() *types.NodeInfo { return &types.NodeInfo{} }, nil, nil, RouterOptions{QueueType: queueTypePriority})
	require.NoError(t, err)
	require.NoError(t, r.setupQueueFactory(ctx))
	q, ok := r.queueFactory(size, overflowWait).(*pqScheduler)
	require.True(t, ok)
	t.Cleanup(q.close)
	return q
}

// offerWithin reports whether q took e before timeout elapsed.
func offerWithin(q queue, e Envelope, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case q.enqueue() <- e:
		return true
	case <-timer.C:
		return false
	}
}

// drainQueue accounts for each offer through delivery or eviction.
func drainQueue(t *testing.T, ctx context.Context, q queue, evicted <-chan struct{}, offered int) (int, int) {
	t.Helper()
	delivered, dropped := 0, 0
	for range offered {
		select {
		case _, ok := <-q.dequeue():
			require.Truef(t, ok, "queue closed after accounting for %d of %d offers", delivered+dropped, offered)
			delivered++
		case <-evicted:
			dropped++
		case <-ctx.Done():
			t.Fatalf("accounted for %d of %d offers (%d delivered, %d evicted): %v",
				delivered+dropped, offered, delivered, dropped, ctx.Err())
		}
	}
	return delivered, dropped
}

func reportf(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Logf("MEASURED "+format, args...)
}
