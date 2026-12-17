package p2p

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/kit/metrics/discard"
	kitprometheus "github.com/go-kit/kit/metrics/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/dashpay/tenderdash/crypto/bls12381"
	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmcrypto "github.com/dashpay/tenderdash/proto/tendermint/crypto"
	tmbits "github.com/dashpay/tenderdash/proto/tendermint/libs/bits"
	"github.com/dashpay/tenderdash/proto/tendermint/mempool"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

var recvBudgetQueueTypes = []string{queueTypeFifo, queueTypePriority, queueTypeSimplePriority}

// recvCost is the documented charge of an inbound message: its backing array,
// its decoded copy and a flat 1 KiB overhead.
func recvCost(bz []byte) int64 { return int64(cap(bz) + len(bz) + 1024) }

type recvBudgetMetrics struct {
	*Metrics
	gauge *prometheus.GaugeVec
	drops *prometheus.CounterVec
}

func newRecvBudgetMetrics() recvBudgetMetrics {
	m := recvBudgetMetrics{
		Metrics: NopMetrics(),
		gauge:   prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "recv_bytes"}, []string{"ch_id"}),
		drops:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "recv_bytes_drops"}, []string{"ch_id"}),
	}
	m.RouterChannelRecvBytes = kitprometheus.NewGauge(m.gauge)
	m.RouterChannelRecvBytesDroppedMsgs = kitprometheus.NewCounter(m.drops)
	return m
}

func (m recvBudgetMetrics) dropped(t *testing.T, chID ChannelID) float64 {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, m.drops.WithLabelValues(strconv.Itoa(int(chID))).Write(&metric))
	return metric.Counter.GetValue()
}

func (m recvBudgetMetrics) queued(t *testing.T, chID ChannelID) float64 {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, m.gauge.WithLabelValues(strconv.Itoa(int(chID))).Write(&metric))
	return metric.Gauge.GetValue()
}

func recvBudgetTestRouter(t *testing.T, ctx context.Context, queueType string, metrics *Metrics, disabled bool) *Router {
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
		RouterOptions{QueueType: queueType, RecvQueueBytesDisabled: disabled})
	require.NoError(t, err)
	require.NoError(t, r.Start(ctx))
	t.Cleanup(func() { r.Stop(); r.Wait() })
	return r
}

func recvBudgetOf(r *Router, chID ChannelID) *channelRecvBudget {
	r.channelMtx.RLock()
	defer r.channelMtx.RUnlock()
	return r.channelRecvBudgets[chID]
}

// mempoolPayload returns the wire form of a mempool batch carrying an n-byte
// transaction, in a backing array twice its length, as an assembly buffer
// grown by doubling may be.
func mempoolPayload(t *testing.T, n int) []byte {
	t.Helper()
	e := Envelope{Message: &mempool.Txs{Txs: [][]byte{make([]byte, n)}}}
	pe, err := e.ToProto()
	require.NoError(t, err)
	bz, err := pe.Marshal()
	require.NoError(t, err)
	return append(make([]byte, 0, 2*len(bz)), bz...)
}

func repeatPayload(bz []byte, n int) [][]byte {
	payloads := make([][]byte, n)
	for i := range payloads {
		payloads[i] = bz
	}
	return payloads
}

// channelConn feeds payloads to receivePeer on one channel, then reports EOF.
type channelConn struct {
	Connection
	chID     ChannelID
	payloads [][]byte
	pos      int
}

func (c *channelConn) ReceiveMessage(context.Context) (ChannelID, []byte, error) {
	if c.pos >= len(c.payloads) {
		return 0, nil, io.EOF
	}
	c.pos++
	return c.chID, c.payloads[c.pos-1], nil
}

func (c *channelConn) String() string { return "channelConn" }

func receiveN(ctx context.Context, t *testing.T, iter ChannelIterator, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		require.True(t, iter.Next(ctx), "message %d was not delivered", i)
	}
}

func requireNoMore(t *testing.T, iter ChannelIterator) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.False(t, iter.Next(ctx), "more messages were delivered than the byte cap admits")
}

func TestRecvChargeReleasesOnceAcrossCopies(t *testing.T) {
	b := newChannelRecvBudget(100, discard.NewGauge())
	charge, ok := b.charge(40)
	require.True(t, ok)
	_, ok = b.charge(61)
	require.False(t, ok, "a charge over the cap must be refused")
	require.Equal(t, int64(40), b.used(), "a refused charge must not be accounted")

	e := Envelope{recvCharge: charge}
	copies := make([]Envelope, 16)
	for i := range copies {
		copies[i] = e
	}
	var wg sync.WaitGroup
	for i := range copies {
		wg.Add(1)
		go func(e *Envelope) {
			defer wg.Done()
			e.releaseRecvCharge()
			e.releaseRecvCharge()
		}(&copies[i])
	}
	wg.Wait()
	require.Zero(t, b.used(), "copies of one envelope must release its charge exactly once")
	for i := range copies {
		require.Nil(t, copies[i].recvCharge)
	}

	_, ok = b.charge(30)
	require.True(t, ok)
	e.releaseRecvCharge()
	require.Equal(t, int64(30), b.used(), "a stale copy must not release a later charge")

	var disabled *channelRecvBudget
	charge, ok = disabled.charge(math.MaxInt64)
	require.True(t, ok, "a channel without a budget admits every message")
	charge.release()
}

func TestChannelIteratorTakeReleasesRecvCharge(t *testing.T) {
	for _, tc := range []struct {
		name string
		iter func(ctx context.Context, ch Channel) ChannelIterator
	}{
		{"plain", func(ctx context.Context, ch Channel) ChannelIterator { return ch.Receive(ctx) }},
		{"merged", func(ctx context.Context, ch Channel) ChannelIterator { return MergedChannelIterator(ctx, ch) }},
		{"throttled", func(ctx context.Context, ch Channel) ChannelIterator {
			iter, err := ThrottledChannelIterator(ctx, rate.NewLimiter(rate.Inf, 1), ch.Receive(ctx), false, ch, log.NewNopLogger())
			require.NoError(t, err)
			return iter
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			b := newChannelRecvBudget(1000, discard.NewGauge())
			charge, ok := b.charge(100)
			require.True(t, ok)
			in := make(chan Envelope, 1)
			in <- Envelope{Message: &mempool.Txs{}, recvCharge: charge}
			ch := NewChannel(0x70, "test", in, make(chan Envelope), make(chan PeerError))

			iter := tc.iter(ctx, ch)
			require.True(t, iter.Next(ctx))
			require.Zero(t, b.used(), "taking a message must release its charge")
			require.Nil(t, iter.Envelope().recvCharge, "a taken envelope must not carry its charge further")
		})
	}
}

func TestResolveRecvQueueBytes(t *testing.T) {
	const minCap = 16 << 20
	for _, tc := range []struct {
		name string
		desc ChannelDescriptor
		want int64
		err  bool
	}{
		{name: "small messages get the floor", desc: ChannelDescriptor{RecvMessageCapacity: 1 << 20}, want: minCap},
		{name: "two maximum-size messages", desc: ChannelDescriptor{RecvMessageCapacity: 16e6}, want: 2 * (2*16e6 + 1024)},
		{name: "default message capacity", desc: ChannelDescriptor{}, want: 2 * (2*22020096 + 1024)},
		{name: "explicit cap", desc: ChannelDescriptor{RecvMessageCapacity: 1 << 20, RecvQueueBytes: 50 << 20}, want: 50 << 20},
		{name: "exactly one maximum-size message", desc: ChannelDescriptor{RecvMessageCapacity: 1000, RecvQueueBytes: 3024}, want: 3024},
		{name: "below one maximum-size message", desc: ChannelDescriptor{RecvMessageCapacity: 1000, RecvQueueBytes: 3023}, err: true},
		{name: "negative cap", desc: ChannelDescriptor{RecvQueueBytes: -1}, err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveRecvQueueBytes(tc.desc)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestOpenChannelRecvQueueBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := recvBudgetTestRouter(t, ctx, queueTypePriority, NopMetrics(), false)

	_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: 0x70, RecvMessageCapacity: 1000, RecvQueueBytes: 3023})
	require.Error(t, err, "a cap that cannot hold one maximum-size message must be rejected")
	r.channelMtx.RLock()
	_, queued := r.channelQueues[0x70]
	_, described := r.chDescs[0x70]
	r.channelMtx.RUnlock()
	require.False(t, queued || described, "a rejected channel must leave no state behind")

	_, err = r.OpenChannel(ctx, &ChannelDescriptor{ID: 0x71, RecvMessageCapacity: 16e6})
	require.NoError(t, err)
	require.Equal(t, int64(2*(2*16e6+1024)), recvBudgetOf(r, 0x71).limit, "the router must derive the default cap")
}

// TestRouterRecvQueueBytesDropsOverCap checks admission against a channel's
// byte cap while its consumer is stalled: messages over the cap are dropped and
// counted, and taking the admitted ones returns every accounted byte.
func TestRouterRecvQueueBytesDropsOverCap(t *testing.T) {
	for _, queueType := range recvBudgetQueueTypes {
		t.Run(queueType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			m := newRecvBudgetMetrics()
			r := recvBudgetTestRouter(t, ctx, queueType, m.Metrics, false)
			bz := mempoolPayload(t, 1000)
			cost := recvCost(bz)
			const chID = ChannelID(0x70)
			ch, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: chID, Name: "a", Priority: 1,
				RecvMessageCapacity: 2048, RecvBufferCapacity: 64, RecvQueueBytes: 5*cost + cost/2})
			require.NoError(t, err)

			peer := &channelConn{chID: chID, payloads: repeatPayload(bz, 20)}
			require.ErrorIs(t, r.receivePeer(ctx, ctx, "peer", peer, 1), io.EOF)
			b := recvBudgetOf(r, chID)
			require.Equal(t, 5*cost, b.used())
			require.Equal(t, float64(15), m.dropped(t, chID))
			require.Equal(t, float64(5*cost), m.queued(t, chID))

			iter := ch.Receive(ctx)
			receiveN(ctx, t, iter, 5)
			requireNoMore(t, iter)
			require.Zero(t, b.used())
			require.Zero(t, m.queued(t, chID))
		})
	}
}

// TestRouterRecvQueueBytesGaugeFollowsReopenedChannel closes a channel with a
// message still queued, reopens it and takes the old message late: the gauge
// reports only the reopened channel's bytes.
func TestRouterRecvQueueBytesGaugeFollowsReopenedChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := newRecvBudgetMetrics()
	r := recvBudgetTestRouter(t, ctx, queueTypeFifo, m.Metrics, false)
	bz := mempoolPayload(t, 1000)
	cost := recvCost(bz)
	const chID = ChannelID(0x70)
	desc := &ChannelDescriptor{ID: chID, Name: "a", Priority: 1, RecvMessageCapacity: 2048, RecvBufferCapacity: 64}

	oldCtx, closeOld := context.WithCancel(ctx)
	oldCh, err := r.OpenChannel(oldCtx, desc)
	require.NoError(t, err)
	oldIter := oldCh.Receive(ctx)
	require.ErrorIs(t, r.receivePeer(ctx, ctx, "peer", &channelConn{chID: chID, payloads: repeatPayload(bz, 1)}, 1), io.EOF)
	require.Equal(t, float64(cost), m.queued(t, chID))

	closeOld()
	require.Eventually(t, func() bool { return recvBudgetOf(r, chID) == nil }, time.Second, time.Millisecond)
	require.Zero(t, m.queued(t, chID), "a closed channel must not report queued bytes")

	_, err = r.OpenChannel(ctx, desc)
	require.NoError(t, err)
	require.ErrorIs(t, r.receivePeer(ctx, ctx, "peer", &channelConn{chID: chID, payloads: repeatPayload(bz, 2)}, 1), io.EOF)
	require.Equal(t, float64(2*cost), m.queued(t, chID))

	receiveN(ctx, t, oldIter, 1)
	require.Equal(t, float64(2*cost), m.queued(t, chID), "taking a message of the closed channel must not change the gauge")
}

func TestRouterRecvQueueBytesIsolatesChannels(t *testing.T) {
	for _, queueType := range recvBudgetQueueTypes {
		t.Run(queueType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r := recvBudgetTestRouter(t, ctx, queueType, NopMetrics(), false)
			bz := mempoolPayload(t, 1000)
			cost := recvCost(bz)
			const full, other = ChannelID(0x70), ChannelID(0x71)
			_, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: full, Name: "full", Priority: 1,
				RecvMessageCapacity: 2048, RecvBufferCapacity: 64, RecvQueueBytes: 2 * cost})
			require.NoError(t, err)
			otherCh, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: other, Name: "other", Priority: 1,
				RecvMessageCapacity: 2048, RecvBufferCapacity: 64})
			require.NoError(t, err)

			require.ErrorIs(t, r.receivePeer(ctx, ctx, "peer",
				&channelConn{chID: full, payloads: repeatPayload(bz, 10)}, 1), io.EOF)
			require.ErrorIs(t, r.receivePeer(ctx, ctx, "peer",
				&channelConn{chID: other, payloads: repeatPayload(bz, 1)}, 1), io.EOF)

			iter := otherCh.Receive(ctx)
			receiveN(ctx, t, iter, 1)
			require.Equal(t, 2*cost, recvBudgetOf(r, full).used())
		})
	}
}

// TestRouterRecvQueueBytesBoundsQueuedMemory has several peers send on one
// channel whose consumer is stalled. The bytes queued for that channel stay
// within its cap throughout, and another channel keeps delivering.
func TestRouterRecvQueueBytesBoundsQueuedMemory(t *testing.T) {
	for _, queueType := range recvBudgetQueueTypes {
		t.Run(queueType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			m := newRecvBudgetMetrics()
			r := recvBudgetTestRouter(t, ctx, queueType, m.Metrics, false)
			bz := mempoolPayload(t, 1000)
			cost := recvCost(bz)
			const stalled, other = ChannelID(0x70), ChannelID(0x71)
			limit := 5*cost + cost/2
			stalledCh, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: stalled, Name: "stalled", Priority: 1,
				RecvMessageCapacity: 2048, RecvBufferCapacity: 64, RecvQueueBytes: limit})
			require.NoError(t, err)
			otherCh, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: other, Name: "other", Priority: 1,
				RecvMessageCapacity: 2048, RecvBufferCapacity: 64})
			require.NoError(t, err)
			b := recvBudgetOf(r, stalled)

			const peers, perPeer = 4, 50
			var done atomic.Bool
			sampled := make(chan struct{})
			go func() {
				defer close(sampled)
				for !done.Load() {
					if used := b.used(); used > limit {
						t.Errorf("queued bytes %d exceed the channel cap %d", used, limit)
						return
					}
					runtime.Gosched()
				}
			}()
			var wg sync.WaitGroup
			for i := 0; i < peers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					peerConn := &channelConn{chID: stalled, payloads: repeatPayload(bz, perPeer)}
					assert.ErrorIs(t, r.receivePeer(ctx, ctx, types.NodeID(fmt.Sprint("peer", i)), peerConn, 1), io.EOF)
				}(i)
			}
			wg.Wait()
			done.Store(true)
			<-sampled

			require.Equal(t, 5*cost, b.used())
			require.Equal(t, float64(peers*perPeer-5), m.dropped(t, stalled))

			require.ErrorIs(t, r.receivePeer(ctx, ctx, "other",
				&channelConn{chID: other, payloads: repeatPayload(bz, 1)}, 1), io.EOF)
			receiveN(ctx, t, otherCh.Receive(ctx), 1)

			iter := stalledCh.Receive(ctx)
			receiveN(ctx, t, iter, 5)
			requireNoMore(t, iter)
			require.Zero(t, b.used())
		})
	}
}

func TestRouterRecvQueueBytesDisabled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m := newRecvBudgetMetrics()
	r := recvBudgetTestRouter(t, ctx, queueTypePriority, m.Metrics, true)
	bz := mempoolPayload(t, 1000)
	cost := recvCost(bz)
	const chID = ChannelID(0x70)
	ch, err := r.OpenChannel(ctx, &ChannelDescriptor{ID: chID, Name: "a", Priority: 1,
		RecvMessageCapacity: 2048, RecvBufferCapacity: 64, RecvQueueBytes: 2 * cost})
	require.NoError(t, err)
	require.Nil(t, recvBudgetOf(r, chID))

	require.ErrorIs(t, r.receivePeer(ctx, ctx, "peer", &channelConn{chID: chID, payloads: repeatPayload(bz, 20)}, 1), io.EOF)
	receiveN(ctx, t, ch.Receive(ctx), 20)
	require.Zero(t, m.dropped(t, chID))
}

// TestReceivePeerReleasesRecvChargeOnDrop covers drops before and during enqueue.
func TestReceivePeerReleasesRecvChargeOnDrop(t *testing.T) {
	valid := mempoolPayload(t, 100)
	tooManyAttributes := map[string]string{}
	for i := 0; i <= maxEnvelopeAttributes; i++ {
		tooManyAttributes[fmt.Sprint(i)] = ""
	}
	attributes, err := (&p2pproto.Envelope{Attributes: tooManyAttributes}).Marshal()
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		payload  []byte
		timeout  time.Duration
		closed   bool
		ioCancel bool
		trim     bool
	}{
		{name: "undecodable bytes", payload: []byte{0xff, 0xff, 0xff, 0xff}},
		{name: "too many attributes", payload: attributes},
		{name: "unknown payload", payload: []byte{}},
		{name: "enqueue timeout", payload: valid, timeout: time.Millisecond},
		{name: "queue closed", payload: valid, closed: true},
		{name: "connection closing", payload: valid, ioCancel: true},
		{name: "simple-priority trim", payload: valid, trim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			f := newPunishFixture(ctx, t, 10)
			q := newFIFOQueue(0) // never read, so a valid message cannot be queued
			if tc.trim {
				// With no heap space every accepted envelope is trimmed.
				q = newSimplePriorityQueue(ctx, 0, NopMetrics(), f.router.channelPriority, overflowWait)
			}
			if tc.closed {
				q.close()
			}
			b := newChannelRecvBudget(1<<20, discard.NewGauge())
			f.router.chDescs[1] = &ChannelDescriptor{ID: 1, Name: "test", EnqueueTimeout: tc.timeout}
			f.router.channelQueues[1] = q
			f.router.channelRecvBudgets = map[ChannelID]*channelRecvBudget{1: b}

			ioCtx := ctx
			if tc.ioCancel {
				var ioCancel context.CancelFunc
				ioCtx, ioCancel = context.WithCancel(ctx)
				ioCancel()
			}
			_ = f.router.receivePeer(ctx, ioCtx, f.peerID, &fakeConn{payloads: [][]byte{tc.payload}}, f.connID)
			q.close()
			<-q.closed()
			require.Zero(t, b.used(), "a dropped message must release its charge")
		})
	}
}

func chargedEnvelope(t *testing.T, b *channelRecvBudget, n int64) Envelope {
	t.Helper()
	charge, ok := b.charge(n)
	require.True(t, ok)
	return Envelope{ChannelID: 1, Message: &testMessage{Value: "foo"}, recvCharge: charge}
}

func TestSimpleQueueTrimReleasesRecvCharge(t *testing.T) {
	b := newChannelRecvBudget(1000, discard.NewGauge())
	q := simpleQueue{maxSize: 1, metrics: NopMetrics()}
	pq := q.trim(priorityQueue{
		{envelope: chargedEnvelope(t, b, 10), priority: 1},
		{envelope: chargedEnvelope(t, b, 20), priority: 2},
	})
	require.Len(t, pq, 1)
	require.Equal(t, int64(20), b.used(), "only the retained message should remain charged")
	pq[0].envelope.releaseRecvCharge()
	require.Zero(t, b.used())
}

func TestSimpleQueueCloseReleasesRecvCharge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := newChannelRecvBudget(1000, discard.NewGauge())
	q := newSimplePriorityQueue(ctx, 2, NopMetrics(), func(ChannelID) uint { return 0 }, overflowWait)
	q.output <- chargedEnvelope(t, b, 10)
	enqueueSimpleQueue(t, ctx, q, chargedEnvelope(t, b, 20))
	waitSimpleQueueInput(t, ctx, q)
	for range cap(q.input) {
		enqueueSimpleQueue(t, ctx, q, chargedEnvelope(t, b, 30))
	}
	q.close()
	<-q.closed()
	require.Zero(t, b.used(), "shutdown must release the heap and both buffers")
}

func TestSimpleQueueLateEnqueueReleasesRecvCharge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := newPunishFixture(ctx, t, 10)
	q := newSimplePriorityQueue(ctx, 2, NopMetrics(), f.router.channelPriority, overflowWait)
	b := newChannelRecvBudget(1<<20, discard.NewGauge())
	f.router.chDescs[1] = &ChannelDescriptor{ID: 1, Name: "test"}
	f.router.channelQueues[1] = q
	f.router.channelRecvBudgets = map[ChannelID]*channelRecvBudget{1: b}

	// Pause shutdown while releasing the output, after the input drain
	// and before closed() signals the sender.
	out := newChannelRecvBudget(1000, discard.NewGauge())
	q.output <- chargedEnvelope(t, out, 10)
	out.gaugeMtx.Lock()
	defer func() { out.gaugeMtx.Unlock(); <-q.closed() }()
	q.close()
	require.Eventually(t, func() bool { return out.used() == 0 }, time.Second, time.Millisecond)

	peer := &fakeConn{payloads: [][]byte{mempoolPayload(t, 100)}}
	require.ErrorIs(t, f.router.receivePeer(ctx, ctx, f.peerID, peer, f.connID), io.EOF)
	require.Zero(t, b.used(), "an enqueue after the input drain must release its charge")
}

func TestPQSchedulerDropsReleaseRecvCharge(t *testing.T) {
	b := newChannelRecvBudget(1000, discard.NewGauge())
	s := newPQScheduler(NopMetrics(), newMetricsLabelCache(), testPQPriority, 1, 1, 5, 1, overflowWait)
	oversize := chargedEnvelope(t, b, 10)
	oversize.Message = &testMessage{Value: "too large"}
	s.admit(oversize)
	require.Zero(t, b.used(), "an oversized message must release its charge")

	// Fill the output buffer, the queue, the pending slot and the input buffer.
	s.admit(chargedEnvelope(t, b, 10))
	s.admit(chargedEnvelope(t, b, 10))
	s.admit(chargedEnvelope(t, b, 10))
	s.enqueue() <- chargedEnvelope(t, b, 10)
	require.Equal(t, int64(40), b.used())
	s.release()
	require.Zero(t, b.used(), "shutdown must release every message still held")
}

// Each consensus cap must cover the configured buffers and any pending message.
// The priority scheduler can also queue messages internally up to the byte cap.
func TestConsensusRecvQueueBytesAdmitConfiguredBuffers(t *testing.T) {
	hash := make([]byte, 32)
	aunts := make([][]byte, 11) // proof depth for MaxBlockPartsCount parts
	for i := range aunts {
		aunts[i] = hash
	}
	// Sized for signature-request extensions: the most a vote may carry, each
	// with a 32-byte payload.
	extensions := make([]*tmproto.VoteExtension, types.MaxVoteExtensions)
	for i := range extensions {
		extensions[i] = &tmproto.VoteExtension{
			Type:           tmproto.VoteExtensionType_THRESHOLD_RECOVER_RAW,
			Extension:      hash,
			Signature:      make([]byte, bls12381.SignatureSize),
			XSignRequestId: &tmproto.VoteExtension_SignRequestId{SignRequestId: append([]byte("dpevote"), hash...)},
		}
	}
	blockID := tmproto.BlockID{Hash: hash, StateID: hash,
		PartSetHeader: tmproto.PartSetHeader{Total: types.MaxBlockPartsCount, Hash: hash}}
	vote := &tmproto.Vote{Type: tmproto.PrecommitType, Height: math.MaxInt64, Round: math.MaxInt32,
		BlockID: blockID, ValidatorProTxHash: hash, ValidatorIndex: math.MaxInt32,
		BlockSignature: make([]byte, bls12381.SignatureSize), VoteExtensions: extensions}
	domainVote, err := types.VoteFromProto(vote)
	require.NoError(t, err)
	require.NoError(t, domainVote.ValidateWithExtension())

	bitArray := func(n int) tmbits.BitArray { return tmbits.BitArray{Bits: int64(n), Elems: make([]uint64, (n+63)/64)} }
	parts := bitArray(int(types.MaxBlockPartsCount))
	honestMax := map[ChannelID]Envelope{
		ConsensusStateChannel: {Message: &tmcons.NewValidBlock{Height: math.MaxInt64, Round: math.MaxInt32,
			BlockPartSetHeader: blockID.PartSetHeader, BlockParts: &parts, IsCommit: true}},
		ConsensusDataChannel: {Message: &tmcons.BlockPart{Height: math.MaxInt64, Round: math.MaxInt32,
			Part: tmproto.Part{Index: types.MaxBlockPartsCount, Bytes: make([]byte, types.BlockPartSizeBytes),
				Proof: tmcrypto.Proof{Total: int64(types.MaxBlockPartsCount), Index: int64(types.MaxBlockPartsCount),
					LeafHash: hash, Aunts: aunts}}}},
		ConsensusVoteChannel: {Message: &tmcons.Vote{Vote: vote}},
		VoteSetBitsChannel: {Message: &tmcons.VoteSetBits{Height: math.MaxInt64, Round: math.MaxInt32,
			Type: tmproto.PrecommitType, BlockID: blockID, Votes: bitArray(types.MaxVotesCount)}},
	}
	// Minimum number of messages each byte cap must admit.
	bufferDepth := map[string]func(size int) int{
		queueTypeFifo: func(size int) int { return size },
		// Enqueue and dequeue buffers of half the even-rounded size, plus the
		// message the scheduler holds while the dequeue buffer is full.
		queueTypePriority: func(size int) int { return size + size%2 + 1 },
	}
	// Use an upper bound on the assembly buffer capacity. Growth on the final
	// packet can allocate exactly the remaining space instead of doubling.
	packet := conn.DefaultMConnConfig().MaxPacketMsgPayloadSize
	assemblyCap := func(n, maxCap int) int {
		if n <= packet {
			return n
		}
		c := packet
		for c < n {
			c *= 2
		}
		return min(c, maxCap)
	}

	descs := ConsensusChannelDescriptors()
	for _, queueType := range []string{queueTypeFifo, queueTypePriority} {
		for chID, desc := range descs {
			t.Run(fmt.Sprintf("%s/%s", queueType, desc.Name), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				envelope := honestMax[chID]
				envelope.ChannelID = chID
				pe, err := envelope.ToProto()
				require.NoError(t, err)
				size := pe.Size()

				r := &Router{logger: log.NewNopLogger(), metrics: NopMetrics(), lc: newMetricsLabelCache(),
					options: RouterOptions{QueueType: queueType}, chDescs: descs}
				factory, err := r.createQueueFactory(ctx)
				require.NoError(t, err)
				q := factory(desc.RecvBufferCapacity, overflowWait)
				defer func() { q.close(); <-q.closed() }()
				held := bufferDepth[queueType](desc.RecvBufferCapacity)
				for i := 0; i < held; i++ {
					select {
					case q.enqueue() <- envelope:
					case <-time.After(time.Second):
						t.Fatalf("the queue held %d messages, expected %d", i, held)
					}
				}

				limit, err := resolveRecvQueueBytes(*desc)
				require.NoError(t, err)
				charge := recvChargeBytes(assemblyCap(size, desc.RecvMessageCapacity), size)
				require.GreaterOrEqual(t, limit, int64(held)*charge,
					"%d queued messages of %d bytes do not fit the byte cap", held, size)
			})
		}
	}
}
