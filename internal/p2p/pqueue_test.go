package p2p

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	gogotypes "github.com/cosmos/gogoproto/types"
	kitprometheus "github.com/go-kit/kit/metrics/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	metricsdto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	ssproto "github.com/dashpay/tenderdash/proto/tendermint/statesync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

type testMessage = gogotypes.StringValue

func TestCloseWhileDequeueFull(t *testing.T) {
	enqueueLength := 5
	pqueue := newPQScheduler(NopMetrics(), newMetricsLabelCache(), testPQPriority, uint(enqueueLength), 1, 120, enqueueLength, overflowDrop)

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
	q := r.queueFactory(queueBufferDefault, overflowDrop).(*pqScheduler)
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
	// The queued envelopes, the buffers and the one being admitted, which
	// frees an enqueue slot and is admitted once draining makes room.
	ceiling := queueBufferDefault*priorityQueueCapacityMultiplier + cap(q.enqueueCh) + cap(q.dequeueCh) + 1
	require.LessOrEqual(t, held, ceiling)
	require.Positive(t, held)
	require.Equal(t, offered, held+dropped)
}

func TestPQSchedulerDequeuesHigherPriorityFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newTestPQScheduler(ctx, NopMetrics(), 0, defaultCapacity, 64)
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
	q := newTestPQScheduler(ctx, metrics, 0, 3*msgSize, 64)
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
	require.Equal(t, "l1", <-dropped, "the oldest lower-priority envelope makes room")
	require.Equal(t, "l4", <-dropped)
	requireQueueDrops(t, drops, map[string]float64{"1": 2, "2": 0})

	for _, want := range []string{"h1", "l2", "l3"} {
		require.Equal(t, want, receivePQ(t, q).Message.(*testMessage).Value)
	}
}

func TestPQSchedulerCloseReleasesHeldEnvelopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newTestPQScheduler(ctx, NopMetrics(), 0, defaultCapacity, 64)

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

func TestPQSchedulerPendingSendBytesTracksQueuedBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pending := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_pq_pending"}, []string{"peer_id"})
	metrics := NopMetrics()
	metrics.PeerPendingSendBytes = kitprometheus.NewGauge(pending)
	msgSize := float64(proto.Size(&testMessage{Value: "l1"}))
	q := newTestPQScheduler(ctx, metrics, 0, uint(3*msgSize), 64)
	requirePending := func(want float64) {
		t.Helper()
		var metric metricsdto.Metric
		require.NoError(t, pending.WithLabelValues("peer").Write(&metric))
		require.Equal(t, want, metric.GetGauge().GetValue())
	}

	for _, value := range []string{"l1", "l2", "l3"} {
		enqueuePQ(t, ctx, q, Envelope{To: "peer", ChannelID: 0x01, Message: &testMessage{Value: value}})
	}
	waitPQAdmitted(t, ctx, q)
	requirePending(3 * msgSize)
	// replaces a held envelope
	enqueuePQ(t, ctx, q, Envelope{To: "peer", ChannelID: 0x02, Message: &testMessage{Value: "h1"}})
	// rejected
	enqueuePQ(t, ctx, q, Envelope{To: "peer", ChannelID: 0x01, Message: &testMessage{Value: "l4"}})
	waitPQAdmitted(t, ctx, q)
	requirePending(3 * msgSize)
	require.Equal(t, "h1", receivePQ(t, q).Message.(*testMessage).Value)
	waitPQAdmitted(t, ctx, q)
	requirePending(2 * msgSize)
	q.close()
	<-q.closed()
	requirePending(0)
}

func TestPQSchedulerUsesPriorityOfChannelOpenedLater(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := queueTestRouter(t, ctx, NopMetrics(), queueTypePriority)
	q := r.getOrMakeQueue("peer", nil).(*pqScheduler)

	const low, high ChannelID = 1, 100
	buffered := cap(q.dequeue())
	for range buffered {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: low, Message: &testMessage{Value: "buffered"}})
	}
	waitPQOutputFull(t, ctx, q)

	producerDone := make(chan struct{})
	go func() {
		for range 1_000 {
			select {
			case q.enqueue() <- Envelope{ChannelID: low, Message: &testMessage{Value: "lower priority"}}:
			case <-ctx.Done():
				return
			}
		}
		close(producerDone)
	}()
	for id := low; id <= high; id++ {
		_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: id, Priority: int(id), RecvBufferCapacity: 2})
		require.NoError(t, err)
	}
	select {
	case <-producerDone:
	case <-ctx.Done():
		t.Fatal("enqueue stalled during channel registration")
	}

	enqueuePQ(t, ctx, q, Envelope{ChannelID: high, Message: &testMessage{Value: "higher"}})
	waitPQAdmitted(t, ctx, q)
	for range buffered {
		require.Equal(t, "buffered", receivePQ(t, q).Message.(*testMessage).Value)
	}
	require.Equal(t, "higher", receivePQ(t, q).Message.(*testMessage).Value)
	require.Equal(t, "lower priority", receivePQ(t, q).Message.(*testMessage).Value)
}

func TestPQSchedulerKeepsArrivalOrderWithinPriority(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newTestPQScheduler(ctx, NopMetrics(), 0, defaultCapacity, 64)
	defer q.close()

	enqueuePQ(t, ctx, q, Envelope{ChannelID: ConsensusDataChannel, Message: &tmcons.Proposal{}})
	for i := range 3 {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: ConsensusDataChannel,
			Message: &tmcons.BlockPart{Part: tmproto.Part{Index: uint32(i), Bytes: make([]byte, 65536)}}})
	}
	waitPQAdmitted(t, ctx, q)

	_, ok := receivePQ(t, q).Message.(*tmcons.Proposal)
	require.True(t, ok, "the proposal was not dequeued first")
	for i := range 3 {
		require.Equal(t, uint32(i), receivePQ(t, q).Message.(*tmcons.BlockPart).Part.Index)
	}
}

func TestPQSchedulerDoesNotDropWhileOutputHasRoom(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const offered = 15
	value := strings.Repeat("x", 100)
	msgSize := uint(proto.Size(&testMessage{Value: value}))
	// Two envelopes exceed the capacity; the output buffer holds all of them,
	// so admit hands queued ones over instead of dropping.
	q := newTestPQScheduler(ctx, NopMetrics(), offered+1, msgSize*3/2, 64)
	defer q.close()

	dropped := make(chan struct{}, offered)
	for range offered {
		e := Envelope{ChannelID: 0x01, Message: &testMessage{Value: value}}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { dropped <- struct{}{} })
		enqueuePQ(t, ctx, q, e)
	}
	waitPQAdmitted(t, ctx, q)

	require.Empty(t, dropped)
	for range offered {
		receivePQ(t, q)
	}
}

func TestPQSchedulerGivesFreeOutputSlotToHigherPriorityArrival(t *testing.T) {
	// Not started: the test calls admit itself while the output has one free slot.
	q := newPQScheduler(NopMetrics(), newMetricsLabelCache(), testPQPriority, 0, 1, defaultCapacity, 2, overflowDrop)
	for _, value := range []string{"l1", "l2"} {
		q.admit(Envelope{ChannelID: 0x01, Message: &testMessage{Value: value}})
	}
	q.admit(Envelope{ChannelID: 0x02, Message: &testMessage{Value: "h"}})

	order := make([]string, 0, 3)
	for range 3 {
		order = append(order, receivePQ(t, q).Message.(*testMessage).Value)
		q.handoff()
	}
	require.Equal(t, []string{"h", "l1", "l2"}, order)
}

// An Envelope larger than the queue's byte capacity is queued alone: it
// replaces queued Envelopes of lower priority, and is dropped if one of its
// priority or higher is queued.
func TestPQSchedulerAdmitsOversizedEnvelopeAlone(t *testing.T) {
	large := &testMessage{Value: "larger than the capacity"}
	for _, tc := range []struct {
		name   string
		queued ChannelID
		want   []string
	}{
		{"empty queue", 0, []string{large.Value}},
		{"lower priority queued", 0x01, []string{large.Value}},
		{"same priority queued", 0x02, []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Not started and without an output buffer: nothing is handed off.
			q := newPQScheduler(NopMetrics(), newMetricsLabelCache(), testPQPriority, 0, 0, 10, 4, overflowDrop)
			if tc.queued != 0 {
				q.admit(Envelope{ChannelID: tc.queued, Message: &testMessage{Value: "a"}})
				q.admit(Envelope{ChannelID: tc.queued, Message: &testMessage{Value: "b"}})
			}
			q.admit(Envelope{ChannelID: 0x02, Message: large})
			q.admit(Envelope{ChannelID: 0x01, Message: &testMessage{Value: "too much"}})

			held := heldPQ(q)
			got := make([]string, 0, len(held))
			for _, held := range held {
				got = append(got, held.msg().Value)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestPQSchedulerWaitStopsInputAndReleasesOnClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newPQScheduler(NopMetrics(), newMetricsLabelCache(), testPQPriority, 1, 0, defaultCapacity, 1, overflowWait)
	q.start(ctx)

	// One queued, one waiting for room, one buffered.
	const held = 3
	released := make(chan struct{}, held)
	for range held {
		e := Envelope{ChannelID: 0x01, Message: &testMessage{Value: "foo"}}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { released <- struct{}{} })
		enqueuePQ(t, ctx, q, e)
	}
	select {
	case q.enqueue() <- Envelope{ChannelID: 0x01, Message: &testMessage{Value: "foo"}}:
		t.Fatal("the queue took input while an envelope waited for room")
	case <-time.After(50 * time.Millisecond):
	}
	require.Empty(t, released)

	q.close()
	<-q.closed()
	require.Len(t, released, held)
}

// With overflowWait, an Envelope larger than the byte capacity waits until the
// queue is empty, and the next one waits for it.
func TestPQSchedulerWaitQueuesOversizedEnvelopeAlone(t *testing.T) {
	metrics, drops := metricsCountingDrops()
	// Not started and without an output buffer: the test takes the next envelope.
	q := newPQScheduler(metrics, newMetricsLabelCache(), testPQPriority, 0, 0, 10, 4, overflowWait)
	take := func() string {
		value := q.next().msg().Value
		q.pop()
		if pending := q.pending; pending != nil {
			q.pending = nil
			q.place(pending)
		}
		return value
	}
	const large = "larger than the capacity"
	for _, value := range []string{"a", large} {
		q.admit(Envelope{ChannelID: 0x01, Message: &testMessage{Value: value}})
	}
	require.NotNil(t, q.pending)
	require.Equal(t, "a", take())
	require.Nil(t, q.pending)
	q.admit(Envelope{ChannelID: 0x01, Message: &testMessage{Value: "b"}})
	require.NotNil(t, q.pending)
	require.Equal(t, large, take())
	require.Equal(t, "b", take())
	requireQueueDrops(t, drops, map[string]float64{"1": 0})
}

func TestPQSchedulerEmptyQueueAdmitsStateSyncChunk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := &Router{
		logger:  log.NewNopLogger(),
		metrics: NopMetrics(),
		lc:      newMetricsLabelCache(),
		options: RouterOptions{QueueType: queueTypePriority},
		chDescs: map[ChannelID]*ChannelDescriptor{ChunkChannel: StatesyncChannelDescriptors()[ChunkChannel]},
	}
	require.NoError(t, r.setupQueueFactory(ctx))
	chunk := &ssproto.ChunkResponse{Height: 1, ChunkId: make([]byte, 32), Chunk: make([]byte, chunkMsgSize)}
	for name, overflow := range map[string]queueOverflow{"peer": overflowDrop, "channel": overflowWait} {
		t.Run(name, func(t *testing.T) {
			q := r.queueFactory(queueBufferDefault, overflow).(*pqScheduler)
			defer q.close()
			enqueuePQ(t, ctx, q, Envelope{ChannelID: ChunkChannel, Message: chunk})
			require.Same(t, chunk, receivePQ(t, q).Message)
		})
	}
}

func TestPQSchedulerRejectsCheaplyWhenFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// As many envelopes as the inbound vote channel queue holds.
	maxLen := ConsensusChannelDescriptors()[ConsensusVoteChannel].RecvBufferCapacity * priorityQueueCapacityMultiplier
	q := newTestPQScheduler(ctx, NopMetrics(), 0, defaultCapacity, maxLen)
	defer q.close()
	msg := &testMessage{Value: "v"}
	for range maxLen {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: 0x01, Message: msg})
	}
	waitPQAdmitted(t, ctx, q)

	const rejected = 2_000
	start := time.Now()
	for range rejected {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: 0x01, Message: msg})
	}
	waitPQAdmitted(t, ctx, q)
	require.Less(t, time.Since(start), 2*time.Second, "rejecting %d envelopes at the limit took too long", rejected)
}

func TestPQSchedulerCloseReleasesBufferedEnvelopes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := newTestPQScheduler(ctx, NopMetrics(), 16, defaultCapacity, 64)

	const held = 5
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
	<-q.closed()
	require.Len(t, released, held)
}

func TestPQSchedulerDoesNotCountRejectedEnvelopeSize(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sizes := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_pq_msg_size"}, []string{"ch_id"})
	metrics := NopMetrics()
	metrics.PeerQueueMsgSize = kitprometheus.NewGauge(sizes)
	msg := &testMessage{Value: "foo"}
	q := newTestPQScheduler(ctx, metrics, 0, defaultCapacity, 1)
	defer q.close()

	enqueuePQ(t, ctx, q, Envelope{ChannelID: 0x01, Message: msg})
	enqueuePQ(t, ctx, q, Envelope{ChannelID: 0x01, Message: msg}) // rejected
	waitPQAdmitted(t, ctx, q)

	var metric metricsdto.Metric
	require.NoError(t, sizes.WithLabelValues("1").Write(&metric))
	require.Equal(t, float64(proto.Size(msg)), metric.GetGauge().GetValue())
}

// newTestPQScheduler returns a started scheduler. With dequeueBuf 0 every
// dequeue takes the envelope the scheduler ranks first at that moment.
func newTestPQScheduler(ctx context.Context, metrics *Metrics, dequeueBuf, capacity uint, maxLen int) *pqScheduler {
	q := newPQScheduler(metrics, newMetricsLabelCache(), testPQPriority, 16, dequeueBuf, capacity, maxLen, overflowDrop)
	q.start(ctx)
	return q
}

func testPQPriority(chID ChannelID) uint {
	return map[ChannelID]uint{0x01: 1, 0x02: 2, ConsensusDataChannel: 22}[chID]
}

func enqueuePQ(t *testing.T, ctx context.Context, q *pqScheduler, e Envelope) {
	t.Helper()
	select {
	case q.enqueue() <- e:
	case <-ctx.Done():
		t.Fatal("queue stopped accepting envelopes")
	}
}

type priorityQueueMarker struct {
	gogotypes.StringValue
	accepted chan struct{}
}

// XXX_Size runs when the worker takes the marker, after all earlier inputs.
func (m *priorityQueueMarker) XXX_Size() int {
	close(m.accepted)
	return 0
}

func requireQueueDrops(t *testing.T, drops *prometheus.CounterVec, expected map[string]float64) {
	t.Helper()
	for chID, count := range expected {
		var metric metricsdto.Metric
		require.NoError(t, drops.WithLabelValues(chID).Write(&metric))
		require.Equal(t, count, metric.GetCounter().GetValue(), "channel %s", chID)
	}
}

// waitPQAdmitted returns once the scheduler has admitted every earlier input.
// The marker it uses has the lowest priority and no size.
func waitPQAdmitted(t *testing.T, ctx context.Context, q *pqScheduler) {
	t.Helper()
	marker := &priorityQueueMarker{accepted: make(chan struct{})}
	enqueuePQ(t, ctx, q, Envelope{Message: marker})
	select {
	case <-marker.accepted:
	case <-ctx.Done():
		t.Fatal("queue stopped admitting input while its consumer was idle")
	}
}

// waitPQOutputFull returns once the scheduler has filled its output buffer.
func waitPQOutputFull(t *testing.T, ctx context.Context, q *pqScheduler) {
	t.Helper()
	for len(q.dequeueCh) < cap(q.dequeueCh) {
		select {
		case <-ctx.Done():
			t.Fatal("queue did not fill its output buffer")
		case <-time.After(time.Millisecond):
		}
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
