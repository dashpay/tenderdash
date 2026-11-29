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

	// set up a small queue with very small buffers so we can
	// watch it shed load, then send a bunch of messages to the
	// queue, most of which we'll watch it drop.
	sq := newSimplePriorityQueue(ctx, 1, false, NopMetrics(), func(ChannelID) uint { return 0 })
	const offered = 100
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
	require.LessOrEqual(t, seen, 16+2+1, "retained envelopes exceed the heap, input and output bounds")
}
