package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	gogotypes "github.com/cosmos/gogoproto/types"
	kitprometheus "github.com/go-kit/kit/metrics/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/libs/log"
)

type testMessage = gogotypes.StringValue

func TestCloseWhileDequeueFull(t *testing.T) {
	enqueueLength := 5
	chDescs := map[ChannelID]*ChannelDescriptor{
		0x01: {ID: 0x01, Priority: 1},
	}
	pqueue := newPQScheduler(log.NewNopLogger(), NopMetrics(), newMetricsLabelCache(), chDescs, uint(enqueueLength), 1, 120, enqueueLength)

	for i := 0; i < enqueueLength; i++ {
		pqueue.enqueue() <- Envelope{
			ChannelID: 0x01,
			Message:   &testMessage{Value: "foo"}, // 5 bytes
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go pqueue.process(ctx)

	// sleep to allow context switch for process() to run
	time.Sleep(10 * time.Millisecond)
	doneCh := make(chan struct{})
	go func() {
		pqueue.close()
		close(doneCh)
	}()

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("pqueue failed to close")
	}
}

func TestPQSchedulerPeerQueueIsBoundedWithoutBlocking(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := &Router{
		logger:  log.NewNopLogger(),
		metrics: NopMetrics(),
		lc:      newMetricsLabelCache(),
		options: RouterOptions{QueueType: queueTypePriority},
		chDescs: map[ChannelID]*ChannelDescriptor{0x01: {ID: 0x01, Priority: 1}},
	}
	require.NoError(t, r.setupQueueFactory(ctx))
	q := r.queueFactory(queueBufferDefault).(*pqScheduler)
	defer q.close()

	// Nothing consumes the queue, so it must drop rather than block its producer.
	const offered = 2_000
	evicted := make(chan struct{}, offered)
	for i := range offered {
		e := Envelope{ChannelID: 0x01, Message: &testMessage{Value: "foo"}}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { evicted <- struct{}{} })
		select {
		case q.enqueue() <- e:
		case <-time.After(time.Second):
			t.Fatalf("enqueue blocked after %d envelopes while the consumer was idle", i)
		}
	}

	held, dropped := drainQueue(t, ctx, q, evicted, offered)
	// The outbound simple-priority queue holds at most this many envelopes.
	ceiling := queueBufferDefault*simpleQueueCapacityMultiplier + cap(q.enqueueCh) + cap(q.dequeueCh)
	require.LessOrEqual(t, held, ceiling)
	require.Positive(t, held)
	require.Equal(t, offered, held+dropped)
}

func TestPQSchedulerDequeuesHigherPriorityFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newTestPQScheduler(ctx, NopMetrics(), defaultCapacity)
	defer q.close()

	for range 3 {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: 0x01, Message: &testMessage{Value: "foo"}})
	}
	for range 2 {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: 0x02, Message: &testMessage{Value: "foo"}})
	}
	waitPQAdmitted(t, ctx, q)

	order := make([]ChannelID, 0, 5)
	for range 5 {
		order = append(order, receivePQ(t, q).ChannelID)
	}
	require.Equal(t, []ChannelID{0x02, 0x02, 0x01, 0x01, 0x01}, order)
}

func TestPQSchedulerCapacityDropsLowerPriorityFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	drops := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_pq_drops"}, []string{"ch_id"})
	metrics := NopMetrics()
	metrics.PeerQueueDroppedMsgs = kitprometheus.NewCounter(drops)
	msgSize := uint(proto.Size(&testMessage{Value: "l1"}))
	q := newTestPQScheduler(ctx, metrics, 3*msgSize)
	defer q.close()

	dropped := make(chan string, 5)
	offer := func(chID ChannelID, value string) {
		e := Envelope{ChannelID: chID, Message: &testMessage{Value: value}}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { dropped <- value })
		enqueuePQ(t, ctx, q, e)
	}
	offer(0x01, "l1")
	offer(0x01, "l2")
	offer(0x01, "l3")
	// Full: a higher-priority envelope replaces a lower-priority one.
	offer(0x02, "h1")
	// Full of envelopes at its priority or higher: the incoming one is dropped.
	offer(0x01, "l4")
	waitPQAdmitted(t, ctx, q)

	require.Len(t, dropped, 2)
	replaced, rejected := <-dropped, <-dropped
	require.Contains(t, []string{"l1", "l2", "l3"}, replaced)
	require.Equal(t, "l4", rejected)
	requireQueueDrops(t, drops, map[string]float64{"1": 2, "2": 0})

	require.Equal(t, "h1", receivePQ(t, q).Message.(*testMessage).Value)
	lows := []string{replaced, receivePQ(t, q).Message.(*testMessage).Value, receivePQ(t, q).Message.(*testMessage).Value}
	require.ElementsMatch(t, []string{"l1", "l2", "l3"}, lows)
}

func TestPQSchedulerCloseReleasesHeldEnvelopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newTestPQScheduler(ctx, NopMetrics(), defaultCapacity)

	const held = 3
	released := make(chan struct{}, held)
	for range held {
		e := Envelope{ChannelID: 0x01, Message: &testMessage{Value: "foo"}}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { released <- struct{}{} })
		enqueuePQ(t, ctx, q, e)
	}
	waitPQAdmitted(t, ctx, q)
	require.Empty(t, released)

	q.close()
	select {
	case <-q.closed():
	case <-ctx.Done():
		t.Fatal("queue did not close")
	}
	require.Len(t, released, held)
}

// newTestPQScheduler returns a started scheduler with an unbuffered output, so
// every dequeue takes the highest-priority envelope held at that moment.
func newTestPQScheduler(ctx context.Context, metrics *Metrics, capacity uint) *pqScheduler {
	chDescs := map[ChannelID]*ChannelDescriptor{
		0x01: {ID: 0x01, Priority: 1},
		0x02: {ID: 0x02, Priority: 2},
	}
	q := newPQScheduler(log.NewNopLogger(), metrics, newMetricsLabelCache(), chDescs, 16, 0, capacity, 64)
	q.start(ctx)
	return q
}

func enqueuePQ(t *testing.T, ctx context.Context, q *pqScheduler, e Envelope) {
	t.Helper()
	select {
	case q.enqueue() <- e:
	case <-ctx.Done():
		t.Fatal("queue stopped accepting envelopes")
	}
}

// waitPQAdmitted returns once the scheduler has admitted every earlier input.
// The marker it uses has the lowest priority and no size.
func waitPQAdmitted(t *testing.T, ctx context.Context, q *pqScheduler) {
	t.Helper()
	marker := &simpleQueueMarker{accepted: make(chan struct{})}
	enqueuePQ(t, ctx, q, Envelope{Message: marker})
	select {
	case <-marker.accepted:
	case <-ctx.Done():
		t.Fatal("queue stopped admitting input while its consumer was idle")
	}
}

func receivePQ(t *testing.T, q *pqScheduler) Envelope {
	t.Helper()
	select {
	case e := <-q.dequeue():
		return e
	case <-time.After(time.Second):
		t.Fatal("queue did not deliver an envelope")
		return Envelope{}
	}
}
