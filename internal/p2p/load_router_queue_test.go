package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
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
	q := newSimplePriorityQueue(ctx, capacity, NopMetrics(), func(ChannelID) uint { return 0 })
	// The queue holds envelopes in three places: waiting in the input buffer,
	// in the priority buffer, and popped into the output buffer. The buffer is trimmed to
	// maxSize on every push. The run loop holds one envelope in none of these
	// between taking it from input and pushing it, which frees an input slot
	// for the producer, but that push trims the buffer back to maxSize, so the
	// envelope replaces one already held instead of adding to the count. A
	// flood that nobody drains fills all three, and draining can then hand
	// over every one of them before a later push trims the buffer again.
	ceiling := q.maxSize + cap(q.input) + cap(q.output)

	// Nothing drains while this runs, which is the case that matters: a
	// consumer keeping up leaves the queue empty whatever arrives.
	const offered = 40 * capacity * capacity
	evicted := make(chan struct{}, offered)
	for range offered {
		e := Envelope{ChannelID: ConsensusVoteChannel, Message: &tmcons.Vote{}}
		enqueueSimpleQueueWithEvictionNotification(t, ctx, q, e, evicted)
	}

	held, dropped := drainQueue(t, ctx, q, evicted, offered)
	reportf(t, "shared inbound queue with buffer size %d and heap limit %d: %d envelopes offered, %d retained "+
		"(ceiling %d), %d evicted",
		capacity, q.maxSize, offered, held, ceiling, dropped)

	require.LessOrEqual(t, held, ceiling,
		"the shared inbound queue retained more than its ceiling, so its memory is unbounded")
	require.Positive(t, held, "the queue retained nothing, so it was never exercised")

	// What the same arithmetic gives at the shipped capacities. These are the
	// figures the consensus-side ceilings sit behind: the peer lanes bound what
	// this node has admitted, and this bounds what is waiting to be.
	for _, chDesc := range ConsensusChannelDescriptors() {
		size := chDesc.RecvBufferCapacity
		reportf(t, "channel %q: receive buffer size %d, shared inbound heap limit %d envelopes of up to %d bytes",
			chDesc.Name, size, size*simpleQueueCapacityMultiplier, chDesc.RecvMessageCapacity)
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

func enqueueSimpleQueueWithEvictionNotification(t *testing.T, ctx context.Context, q *simpleQueue, e Envelope, evicted chan<- struct{}) {
	t.Helper()
	e.EnableDeliveryNotification()
	e.delivery.setOnCompleted(func() { evicted <- struct{}{} })
	enqueueSimpleQueue(t, ctx, q, e)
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
