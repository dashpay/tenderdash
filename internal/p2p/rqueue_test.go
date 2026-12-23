package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSimpleQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const (
		queueSize      = 1
		heapLimit      = 32
		bufferSize     = queueSize + queueSize%2 // round odd sizes up for the channels
		inputCapacity  = 2 * bufferSize
		outputCapacity = bufferSize / 2
		maxDelivered   = heapLimit + inputCapacity + outputCapacity
		offered        = 100
	)
	// Offer every envelope before draining the queue to exercise eviction.
	sq := newSimplePriorityQueue(ctx, queueSize, NopMetrics(), func(ChannelID) uint { return 0 }, overflowDrop)
	dropped := make(chan struct{}, offered)
	for i := 0; i < offered; i++ {
		e := Envelope{From: "merlin"}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { dropped <- struct{}{} })
		enqueueSimpleQueue(t, ctx, sq, e)
	}

	seen := 0
	for i := 0; i < offered; i++ {
		select {
		case e := <-sq.dequeue():
			require.Equal(t, "merlin", string(e.From))
			seen++
		case <-dropped:
		case <-ctx.Done():
			t.Fatal("queue did not deliver or drop every envelope")
		}
	}
	require.Positive(t, seen)
	// The pending send is still in the heap. Any in-flight input is pushed
	// and the heap is trimmed before the worker can send again.
	require.LessOrEqual(t, seen, maxDelivered, "retained envelopes exceed the heap, input and output bounds")
}

func TestSimpleQueuePeerCloseKeepsBufferedOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := simpleQueueTestRouter(t, ctx, NopMetrics())
	q := r.getOrMakeQueue("peer", ChannelIDSet{1: {}}).(*simpleQueue)
	enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: 1})
	require.Eventually(t, func() bool { return len(q.output) == 1 }, time.Second, time.Millisecond)
	q.close()
	<-q.closed()
	require.Len(t, q.output, 1, "the peer's buffered output must remain available to sendPeer")
}
