package p2p

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	kitprometheus "github.com/go-kit/kit/metrics/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	"github.com/dashpay/tenderdash/types"
)

func TestRouterFullPeerQueueDoesNotBlockOtherPeers(t *testing.T) {
	for _, broadcast := range []bool{false, true} {
		name := "unicast"
		if broadcast {
			name = "broadcast"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			const slow, healthy types.NodeID = "slow", "healthy"
			const chID = ConsensusStateChannel
			chDesc := ConsensusChannelDescriptors()[chID]
			fullQueue, healthyQueue := newFIFOQueue(1), newFIFOQueue(2)
			fullQueue.enqueue() <- Envelope{Message: &tmcons.NewRoundStep{Height: 1}}
			metrics := NopMetrics()
			drops := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "drops"}, []string{"ch_id"})
			metrics.PeerQueueDroppedMsgs = kitprometheus.NewCounter(drops)
			router := &Router{
				logger:       log.NewNopLogger(),
				metrics:      metrics,
				peerQueues:   map[types.NodeID]queue{slow: fullQueue, healthy: healthyQueue},
				peerChannels: map[types.NodeID]ChannelIDSet{slow: {chID: {}}, healthy: {chID: {}}},
			}
			out := make(chan Envelope, 2)
			blocked := Envelope{To: slow, Broadcast: broadcast, Message: &tmcons.NewRoundStep{Height: 2}}
			var delivered <-chan struct{}
			if !broadcast {
				delivered = blocked.EnableDeliveryNotification()
			}
			out <- blocked
			out <- Envelope{To: healthy, Message: &tmcons.NewRoundStep{Height: 3}}
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				router.routeChannel(ctx, chDesc, out, nil)
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Error("router did not stop")
				}
			})

			heights := []int64{3}
			if broadcast {
				heights = []int64{2, 3}
			}
			for _, height := range heights {
				select {
				case envelope := <-healthyQueue.dequeue():
					require.Equal(t, chID, envelope.ChannelID)
					require.Equal(t, height, envelope.Message.(*tmcons.NewRoundStep).Height)
				case <-ctx.Done():
					t.Fatal("a full peer queue blocked delivery to a healthy peer")
				}
			}
			if !broadcast {
				select {
				case <-delivered:
				case <-ctx.Done():
					t.Fatal("dropped message did not release its delivery waiter")
				}
			}
			// A later announcement can reach the peer once it drains its queue.
			<-fullQueue.dequeue()
			out <- Envelope{To: slow, Message: &tmcons.NewRoundStep{Height: 4}}
			select {
			case envelope := <-fullQueue.dequeue():
				require.Equal(t, int64(4), envelope.Message.(*tmcons.NewRoundStep).Height)
			case <-ctx.Done():
				t.Fatal("the peer did not recover after queue congestion")
			}
			cancel()
			<-stopped
			require.Empty(t, router.deliveries)
			var metric dto.Metric
			require.NoError(t, drops.WithLabelValues("32").Write(&metric))
			require.Equal(t, float64(1), metric.Counter.GetValue())
		})
	}
}

func TestRouterOtherChannelsKeepPeerQueueBackpressure(t *testing.T) {
	for name, pending := range map[string]Envelope{
		"data": {ChannelID: ConsensusDataChannel, Message: &tmcons.Proposal{}},
		"pex":  {ChannelID: 0x00, Message: &p2pproto.PexRequest{}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			const peer types.NodeID = "peer"
			chID := pending.ChannelID
			chDesc := &ChannelDescriptor{ID: chID}
			peerQueue := newFIFOQueue(1)
			peerQueue.enqueue() <- Envelope{To: peer}
			router := &Router{
				logger:       log.NewNopLogger(),
				metrics:      NopMetrics(),
				peerQueues:   map[types.NodeID]queue{peer: peerQueue},
				peerChannels: map[types.NodeID]ChannelIDSet{peer: {chID: {}}},
			}
			out := make(chan Envelope)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				router.routeChannel(ctx, chDesc, out, nil)
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Error("router did not stop")
				}
			})
			pending.To = peer
			delivered := pending.EnableDeliveryNotification()
			select {
			case out <- pending:
			case <-ctx.Done():
				t.Fatal("router did not accept the message")
			}
			select {
			case <-delivered:
				t.Fatal("a non-state message was dropped on a full peer queue")
			case <-time.After(20 * time.Millisecond):
			}
			<-peerQueue.dequeue()
			select {
			case envelope := <-peerQueue.dequeue():
				require.Same(t, pending.Message, envelope.Message)
				envelope.NotifyDelivery()
			case <-ctx.Done():
				t.Fatal("the pending message was not delivered after the queue drained")
			}
		})
	}
}

func TestRouterPriorityQueueBacklogDoesNotBlockOtherPeers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const slow, healthy types.NodeID = "slow", "healthy"
	const chID = ConsensusDataChannel
	chDesc := ConsensusChannelDescriptors()[chID]
	require.False(t, chDesc.DropOnFullPeerQueue)
	router := &Router{
		logger:  log.NewNopLogger(),
		metrics: NopMetrics(),
		lc:      newMetricsLabelCache(),
		options: RouterOptions{QueueType: queueTypePriority},
		chDescs: map[ChannelID]*ChannelDescriptor{chID: chDesc},
	}
	require.NoError(t, router.setupQueueFactory(ctx))
	slowQueue, healthyQueue := router.queueFactory(queueBufferDefault, overflowDrop), router.queueFactory(queueBufferDefault, overflowDrop)
	defer slowQueue.close()
	defer healthyQueue.close()
	router.peerQueues = map[types.NodeID]queue{slow: slowQueue, healthy: healthyQueue}
	router.peerChannels = map[types.NodeID]ChannelIDSet{slow: {chID: {}}, healthy: {chID: {}}}

	// More than the peer queue's buffers hold, and fewer than it may retain.
	const backlog = 4 * queueBufferDefault
	out := make(chan Envelope, backlog+1)
	for i := range backlog {
		out <- Envelope{To: slow, Message: &tmcons.BlockPart{Height: int64(i)}}
	}
	out <- Envelope{To: healthy, Message: &tmcons.BlockPart{Height: backlog}}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		router.routeChannel(ctx, chDesc, out, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Error("router did not stop")
		}
	})

	select {
	case envelope := <-healthyQueue.dequeue():
		require.Equal(t, int64(backlog), envelope.Message.(*tmcons.BlockPart).Height)
	case <-ctx.Done():
		t.Fatal("a backlog for one peer blocked delivery to another peer")
	}
	// The backlog is retained for the peer that has yet to drain it.
	want, got := make([]int64, 0, backlog), make([]int64, 0, backlog)
	for i := range backlog {
		want = append(want, int64(i))
		select {
		case envelope := <-slowQueue.dequeue():
			got = append(got, envelope.Message.(*tmcons.BlockPart).Height)
		case <-ctx.Done():
			t.Fatalf("retained %d of %d backlog envelopes", i, backlog)
		}
	}
	require.ElementsMatch(t, want, got)
}

func TestRouterPriorityChannelQueueAppliesEnqueueTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const timeout = 100 * time.Millisecond
	r, q, drops := openPriorityChannelQueue(t, ctx, timeout)
	// The queued envelopes, both buffers and the one waiting for room.
	held := q.maxLen + cap(q.enqueueCh) + cap(q.dequeueCh) + 1
	const timedOut = 2
	payloads := roundStepPayloads(t, held+timedOut)

	start := time.Now()
	require.ErrorIs(t, receiveFromTwoPeers(ctx, r, payloads), io.EOF)
	require.GreaterOrEqual(t, time.Since(start), timedOut*timeout, "receivePeer did not wait for room")
	requireQueueDrops(t, drops, map[string]float64{"1": 0})
	for i := range held {
		require.Equal(t, int64(i), receivePQ(t, q).Message.(*tmcons.NewRoundStep).Height)
	}
	select {
	case e := <-q.dequeue():
		t.Fatalf("an envelope that timed out at enqueue was queued: %v", e.Message)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestRouterPriorityChannelQueueWaitsWithoutEnqueueTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, q, drops := openPriorityChannelQueue(t, ctx, 0)
	offered := q.maxLen + cap(q.enqueueCh) + cap(q.dequeueCh) + 4
	payloads := roundStepPayloads(t, offered)

	done := make(chan error, 1)
	go func() { done <- receiveFromTwoPeers(ctx, r, payloads) }()
	select {
	case err := <-done:
		t.Fatalf("receivePeer returned before the channel queue had room: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	for i := range offered {
		require.Equal(t, int64(i), receivePQ(t, q).Message.(*tmcons.NewRoundStep).Height)
	}
	require.ErrorIs(t, <-done, io.EOF)
	requireQueueDrops(t, drops, map[string]float64{"1": 0})
}

func TestRouterPriorityPeerQueueDropsLowestPriorityFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	metrics, drops := metricsCountingDrops()
	r := queueTestRouter(t, ctx, metrics, queueTypePriority)
	for id, priority := range map[ChannelID]int{1: 1, 2: 2} {
		_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: id, Name: "test", Priority: priority, RecvBufferCapacity: 1})
		require.NoError(t, err)
	}
	q := r.getOrMakeQueue("peer", nil).(*pqScheduler)

	// Fills the queue and its output buffer; nothing consumes them.
	lower := q.maxLen + cap(q.dequeueCh)
	for i := range lower {
		enqueuePQ(t, ctx, q, Envelope{ChannelID: 1, Message: &testMessage{Value: strconv.Itoa(i)}})
	}
	waitPQAdmitted(t, ctx, q)
	enqueuePQ(t, ctx, q, Envelope{ChannelID: 2, Message: &testMessage{Value: "higher"}})
	waitPQAdmitted(t, ctx, q)

	requireQueueDrops(t, drops, map[string]float64{"1": 1, "2": 0})
	want := make([]string, 0, cap(q.dequeueCh)+2)
	for i := range cap(q.dequeueCh) {
		want = append(want, strconv.Itoa(i))
	}
	// The oldest queued lower-priority envelope made room.
	want = append(want, "higher", strconv.Itoa(cap(q.dequeueCh)+1))
	got := make([]string, 0, len(want))
	for range want {
		got = append(got, receivePQ(t, q).Message.(*testMessage).Value)
	}
	require.Equal(t, want, got)
}

// receiveFromTwoPeers receives payloads in order, one half from each of two
// peers: one peer may not fill a channel's queue.
func receiveFromTwoPeers(ctx context.Context, r *Router, payloads [][]byte) error {
	half := len(payloads) / 2
	if err := r.receivePeer(ctx, ctx, "peer-a", &fakeConn{payloads: payloads[:half]}, 1); !errors.Is(err, io.EOF) {
		return err
	}
	return r.receivePeer(ctx, ctx, "peer-b", &fakeConn{payloads: payloads[half:]}, 2)
}

// openPriorityChannelQueue opens channel 1 on a running router that uses the
// priority queue and returns the channel's inbound queue.
func openPriorityChannelQueue(t *testing.T, ctx context.Context, enqueueTimeout time.Duration) (*Router, *pqScheduler, *prometheus.CounterVec) {
	t.Helper()
	metrics, drops := metricsCountingDrops()
	r := queueTestRouter(t, ctx, metrics, queueTypePriority)
	_, err := r.OpenChannel(ctx, &ChannelDescriptor{
		ID: 1, Name: "test", Priority: 1, RecvBufferCapacity: 1, EnqueueTimeout: enqueueTimeout,
	})
	require.NoError(t, err)
	r.channelMtx.RLock()
	defer r.channelMtx.RUnlock()
	return r, r.channelQueues[1].(*pqScheduler), drops
}

func metricsCountingDrops() (*Metrics, *prometheus.CounterVec) {
	drops := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_queue_drops"}, []string{"ch_id"})
	metrics := NopMetrics()
	metrics.PeerQueueDroppedMsgs = kitprometheus.NewCounter(drops)
	return metrics, drops
}

func queueTestRouter(t *testing.T, ctx context.Context, metrics *Metrics, queueType string) *Router {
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
		RouterOptions{QueueType: queueType})
	require.NoError(t, err)
	// OpenChannel requires a running router.
	require.NoError(t, r.Start(ctx))
	t.Cleanup(func() { r.Stop(); r.Wait() })
	return r
}

// roundStepPayloads returns n encoded envelopes with heights 0 to n-1.
func roundStepPayloads(t *testing.T, n int) [][]byte {
	t.Helper()
	payloads := make([][]byte, 0, n)
	for i := range n {
		e := Envelope{Message: &tmcons.NewRoundStep{Height: int64(i)}}
		pb, err := e.ToProto()
		require.NoError(t, err)
		bz, err := pb.Marshal()
		require.NoError(t, err)
		payloads = append(payloads, bz)
	}
	return payloads
}
