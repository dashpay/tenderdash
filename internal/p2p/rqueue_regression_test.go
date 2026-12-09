package p2p

import (
	"container/heap"
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	gogotypes "github.com/cosmos/gogoproto/types"
	kitprometheus "github.com/go-kit/kit/metrics/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	metricsdto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

func TestSimpleQueueHeapLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := simpleQueueTestRouter(t, ctx, NopMetrics())
	for _, tc := range []struct{ size, heapLimit int }{{0, 0}, {1, 32}, {7, 224}, {8, 256}, {32, 1_024}} {
		t.Run(strconv.Itoa(tc.size), func(t *testing.T) {
			q := r.queueFactory(tc.size, overflowDrop).(*simpleQueue)
			defer q.close()
			require.Equal(t, tc.heapLimit, q.maxSize)
		})
	}
	chDescs := ChannelDescriptors(config.DefaultConfig())
	for _, tc := range []struct {
		id        ChannelID
		heapLimit int
	}{
		{BlockSyncChannel, 32_768},
		{ChunkChannel, 4_096},
		{ConsensusVoteChannel, 131_072},
	} {
		desc := chDescs[tc.id]
		t.Run("inbound "+desc.Name, func(t *testing.T) {
			_, err := r.OpenChannel(ctx, desc)
			require.NoError(t, err)
			r.channelMtx.RLock()
			q := r.channelQueues[tc.id].(*simpleQueue)
			r.channelMtx.RUnlock()
			require.Equal(t, tc.heapLimit, q.maxSize)
		})
	}
	t.Run("outbound peer", func(t *testing.T) {
		q := r.getOrMakeQueue("peer", nil).(*simpleQueue)
		require.Equal(t, 1_024, q.maxSize)
	})
	t.Run("retained", func(t *testing.T) {
		const size = 8
		q := r.queueFactory(size, overflowDrop).(*simpleQueue)
		defer q.close()
		const heapLimit = 256
		const offered = 2 * heapLimit
		evicted := make(chan struct{}, offered)
		for range offered {
			enqueueSimpleQueueWithEvictionNotification(t, ctx, q, Envelope{ChannelID: 1}, evicted)
		}
		held, _ := drainQueue(t, ctx, q, evicted, offered)
		require.Positive(t, held)
		require.LessOrEqual(t, held, heapLimit+cap(q.input)+cap(q.output))
	})
}

func TestSimpleQueueChannelPriorities(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(strconv.FormatBool(late), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := simpleQueueTestRouter(t, ctx, NopMetrics())
			register := func() {
				for id, priority := range map[ChannelID]int{1: 20, 2: 2} {
					_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: id, Priority: priority, RecvBufferCapacity: 2})
					require.NoError(t, err)
				}
			}
			if !late {
				register()
			}
			q := r.getOrMakeQueue("peer", ChannelIDSet{1: {}, 2: {}}).(*simpleQueue)
			fillSimpleQueueOutput(q)
			if late {
				register()
			}
			enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: 1})
			enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: 2, Message: &gogotypes.StringValue{Value: "lower priority"}})
			waitSimpleQueueInput(t, ctx, q)
			drainSimpleQueueOutput(t, q)
			require.Equal(t, ChannelID(1), receiveSimpleQueue(t, q).ChannelID)
			require.Equal(t, ChannelID(2), receiveSimpleQueue(t, q).ChannelID)
		})
	}
}

func TestSimpleQueueTrimMetricAndDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	drops := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_queue_drops"}, []string{"ch_id"})
	metrics := NopMetrics()
	metrics.PeerQueueDroppedMsgs = kitprometheus.NewCounter(drops)
	r := simpleQueueTestRouter(t, ctx, metrics)
	q := r.queueFactory(8, overflowDrop).(*simpleQueue)
	fillSimpleQueueOutput(q)
	dropped := make(chan struct{}, q.maxSize)
	for i := 0; i < q.maxSize; i++ {
		e := Envelope{ChannelID: 1}
		e.EnableDeliveryNotification()
		e.delivery.setOnCompleted(func() { dropped <- struct{}{} })
		enqueueSimpleQueue(t, ctx, q, e)
	}
	enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: 2, Message: &gogotypes.StringValue{Value: "retained"}})
	select {
	case <-dropped:
	case <-ctx.Done():
		t.Fatal("trimming must notify the dropped envelope")
	}
	requireQueueDrops(t, drops, map[string]float64{"1": 1, "2": 0})
}

func TestSimpleQueueTrimClearsDiscardedSlot(t *testing.T) {
	q := simpleQueue{maxSize: 1, metrics: NopMetrics()}
	retained := &pqEnvelope{priority: 2}
	discarded := &pqEnvelope{priority: 1}
	pq := priorityQueue{retained}
	heap.Push(&pq, discarded)
	backing := pq

	require.Equal(t, priorityQueue{retained}, q.trim(pq))
	require.Nil(t, backing[1], "the heap backing array must release the discarded envelope")
}

func TestSimpleQueueTrimUsesChannelPriorities(t *testing.T) {
	const high, low, middle ChannelID = 1, 2, 3
	for _, tc := range []struct {
		name    string
		arrival [2]ChannelID
	}{
		{"lower priority arrives last", [2]ChannelID{high, low}},
		{"lower priority arrives first", [2]ChannelID{low, high}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			drops := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_queue_drops"}, []string{"ch_id"})
			metrics := NopMetrics()
			metrics.PeerQueueDroppedMsgs = kitprometheus.NewCounter(drops)
			r := simpleQueueTestRouter(t, ctx, metrics)
			for id, priority := range map[ChannelID]int{high: 20, low: 2, middle: 10} {
				_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: id, Priority: priority, RecvBufferCapacity: 2})
				require.NoError(t, err)
			}
			q := r.getOrMakeQueue("peer", ChannelIDSet{high: {}, low: {}, middle: {}}).(*simpleQueue)
			fillSimpleQueueOutput(q)
			for i := 0; i < q.maxSize-1; i++ {
				enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: middle})
			}

			highEnvelope := Envelope{ChannelID: high}
			lowEnvelope := Envelope{ChannelID: low, Message: &gogotypes.StringValue{Value: "lower priority"}}
			highDone := highEnvelope.EnableDeliveryNotification()
			lowDone := lowEnvelope.EnableDeliveryNotification()
			envelopes := map[ChannelID]Envelope{high: highEnvelope, low: lowEnvelope}
			for _, id := range tc.arrival {
				enqueueSimpleQueue(t, ctx, q, envelopes[id])
			}
			select {
			case <-lowDone:
			case <-highDone:
				t.Fatal("overflow dropped the higher-priority envelope")
			case <-ctx.Done():
				t.Fatal("overflow did not notify the dropped envelope")
			}
			requireQueueDrops(t, drops, map[string]float64{"1": 0, "2": 1, "3": 0})
			drainSimpleQueueOutput(t, q)
			require.Equal(t, highEnvelope, receiveSimpleQueue(t, q))
			select {
			case <-highDone:
				t.Fatal("the retained envelope was marked as delivered")
			default:
			}
		})
	}
}

func TestSimpleQueueConcurrentChannelRegistration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := simpleQueueTestRouter(t, ctx, NopMetrics())
	q := r.getOrMakeQueue("peer", nil).(*simpleQueue)
	fillSimpleQueueOutput(q)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		for i := 0; i < 1000; i++ {
			select {
			case q.enqueue() <- Envelope{ChannelID: 1}:
			case <-ctx.Done():
				return
			}
		}
	}()
	for id := ChannelID(1); id <= 100; id++ {
		_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: id, Priority: int(id), RecvBufferCapacity: 2})
		require.NoError(t, err)
	}
	select {
	case <-producerDone:
	case <-ctx.Done():
		t.Fatal("enqueue stalled during channel registration")
	}
	enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: 100})
	enqueueSimpleQueue(t, ctx, q, Envelope{ChannelID: 1, Message: &gogotypes.StringValue{Value: "lower priority"}})
	waitSimpleQueueInput(t, ctx, q)
	drainSimpleQueueOutput(t, q)
	require.Equal(t, ChannelID(100), receiveSimpleQueue(t, q).ChannelID)
}

func simpleQueueTestRouter(t *testing.T, ctx context.Context, metrics *Metrics) *Router {
	t.Helper()
	db := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	manager, err := NewPeerManager(ctx, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", db, PeerManagerOptions{})
	require.NoError(t, err)
	transport := NewMConnTransport(log.NewNopLogger(), conn.DefaultMConnConfig(), nil, MConnTransportOptions{})
	r, err := NewRouter(log.NewNopLogger(), metrics, nil, manager,
		func() *types.NodeInfo {
			return &types.NodeInfo{Channels: tmsync.NewConcurrentSlice[uint16]()}
		}, transport, &Endpoint{Protocol: MConnProtocol, IP: net.IPv4(127, 0, 0, 1)},
		RouterOptions{QueueType: queueTypeSimplePriority})
	require.NoError(t, err)
	// OpenChannel requires a running router.
	require.NoError(t, r.Start(ctx))
	t.Cleanup(func() { r.Stop(); r.Wait() })
	return r
}

func fillSimpleQueueOutput(q *simpleQueue) {
	for i := 0; i < cap(q.output); i++ {
		q.output <- Envelope{}
	}
}

func enqueueSimpleQueue(t *testing.T, ctx context.Context, q *simpleQueue, e Envelope) {
	t.Helper()
	select {
	case q.enqueue() <- e:
	case <-ctx.Done():
		t.Fatal("queue stopped accepting envelopes")
	}
}

func waitSimpleQueueInput(t *testing.T, ctx context.Context, q *simpleQueue) {
	t.Helper()
	marker := &simpleQueueMarker{accepted: make(chan struct{})}
	enqueueSimpleQueue(t, ctx, q, Envelope{Message: marker})
	select {
	case <-marker.accepted:
	case <-ctx.Done():
		t.Fatal("queue did not process the marker")
	}
}

type simpleQueueMarker struct {
	gogotypes.StringValue
	accepted chan struct{}
}

// XXX_Size runs when the worker takes the marker, after all earlier inputs.
func (m *simpleQueueMarker) XXX_Size() int {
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

func drainSimpleQueueOutput(t *testing.T, q *simpleQueue) {
	t.Helper()
	for i := 0; i < cap(q.output); i++ {
		require.Zero(t, receiveSimpleQueue(t, q).ChannelID)
	}
}

func receiveSimpleQueue(t *testing.T, q *simpleQueue) Envelope {
	t.Helper()
	select {
	case e := <-q.dequeue():
		return e
	case <-time.After(time.Second):
		t.Fatal("queue did not deliver an envelope")
		return Envelope{}
	}
}
