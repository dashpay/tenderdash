package p2p

import (
	"container/heap"
	"context"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/cosmos/gogoproto/proto"
)

// simpleQueueCapacityMultiplier bounds heap occupancy relative to the configured buffer size.
const simpleQueueCapacityMultiplier = 32

type simpleQueue struct {
	input    chan Envelope
	output   chan Envelope
	closeFn  func()
	closeCh  chan struct{}
	draining atomic.Bool

	maxSize    int
	metrics    *Metrics
	priorityFn func(ChannelID) uint
}

func newSimplePriorityQueue(
	ctx context.Context, size int, metrics *Metrics, priorityFn func(ChannelID) uint, overflow queueOverflow,
) *simpleQueue {
	maxSize := size * simpleQueueCapacityMultiplier
	if size%2 != 0 {
		size++
	}

	ctx, cancel := context.WithCancel(ctx)
	q := &simpleQueue{
		input:      make(chan Envelope, size*2),
		output:     make(chan Envelope, size/2),
		maxSize:    maxSize,
		metrics:    metrics,
		priorityFn: priorityFn,
		closeCh:    make(chan struct{}),
		closeFn:    cancel,
	}

	// Only inbound queues own receive charges. Leave outbound buffers
	// available to sendPeer during peer eviction.
	go q.run(ctx, overflow == overflowWait)
	return q
}

func (q *simpleQueue) enqueue() chan<- Envelope { return q.input }
func (q *simpleQueue) dequeue() <-chan Envelope { return q.output }
func (q *simpleQueue) close()                   { q.closeFn() }
func (q *simpleQueue) closed() <-chan struct{}  { return q.closeCh }

func (q *simpleQueue) run(ctx context.Context, inbound bool) {
	defer close(q.closeCh)
	defer q.closeFn()

	pq := make(priorityQueue, 0, q.maxSize)
	heap.Init(&pq)
	for {
		// Sending on a nil channel blocks forever, so the send case stays disabled
		// while the heap is empty.
		var out chan<- Envelope
		var next Envelope
		if len(pq) > 0 {
			out, next = q.output, pq[0].envelope
		}

		select {
		case <-ctx.Done():
			if inbound {
				q.draining.Store(true)
				q.releaseRecvCharges(pq)
			}
			return
		case e := <-q.input:
			// enqueue the incoming Envelope
			heap.Push(&pq, &pqEnvelope{
				envelope:  e,
				size:      uint(proto.Size(e.Message)),
				priority:  q.priorityFn(e.ChannelID),
				timestamp: time.Now().UTC(),
			})

			// Trim every push to bound the heap even while output is blocked.
			if len(pq) > q.maxSize {
				pq = q.trim(pq)
			}

		case out <- next:
			heap.Pop(&pq)
		}
	}
}

func (q *simpleQueue) trim(pq priorityQueue) priorityQueue {
	sort.Sort(pq)
	for _, dropped := range pq[q.maxSize:] {
		q.metrics.PeerQueueDroppedMsgs.With("ch_id", strconv.Itoa(int(dropped.envelope.ChannelID))).Add(1)
		dropped.envelope.NotifyDelivery()
		dropped.envelope.releaseRecvCharge()
	}
	clear(pq[q.maxSize:])
	return pq[:q.maxSize]
}

func (q *simpleQueue) releaseRecvCharges(pq priorityQueue) {
	for _, e := range pq {
		e.envelope.releaseRecvCharge()
	}
	// Bound the drain even if a producer races shutdown. A consumer may
	// take a buffered output concurrently and release its charge itself.
	for _, ch := range []chan Envelope{q.input, q.output} {
		for range len(ch) {
			select {
			case e := <-ch:
				e.releaseRecvCharge()
			default:
			}
		}
	}
}
