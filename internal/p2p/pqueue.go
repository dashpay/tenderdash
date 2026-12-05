package p2p

import (
	"container/heap"
	"context"
	"sort"
	"strconv"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	"github.com/cosmos/gogoproto/proto"

	"github.com/dashpay/tenderdash/libs/log"
)

// pqEnvelope defines a wrapper around an Envelope with priority to be inserted
// into a priority queue used for Envelope scheduling.
type pqEnvelope struct {
	envelope  Envelope
	priority  uint
	size      uint
	timestamp time.Time

	index int
}

// priorityQueue defines a type alias for a priority queue implementation.
type priorityQueue []*pqEnvelope

func (pq priorityQueue) get(i int) *pqEnvelope { return pq[i] }
func (pq priorityQueue) Len() int              { return len(pq) }

func (pq priorityQueue) Less(i, j int) bool {
	// if both elements have the same priority, prioritize based
	// on most recent and largest
	if pq[i].priority == pq[j].priority {
		diff := pq[i].timestamp.Sub(pq[j].timestamp)
		if diff < 0 {
			diff *= -1
		}
		if diff < 10*time.Millisecond {
			return pq[i].size > pq[j].size
		}
		return pq[i].timestamp.After(pq[j].timestamp)
	}

	// otherwise, pick the pqEnvelope with the higher priority
	return pq[i].priority > pq[j].priority
}

func (pq priorityQueue) Swap(i, j int) {
	pq[i], pq[j] = pq[j], pq[i]
	pq[i].index = i
	pq[j].index = j
}

func (pq *priorityQueue) Push(x interface{}) {
	n := len(*pq)
	pqEnv := x.(*pqEnvelope)
	pqEnv.index = n
	*pq = append(*pq, pqEnv)
}

func (pq *priorityQueue) Pop() interface{} {
	old := *pq
	n := len(old)
	pqEnv := old[n-1]
	old[n-1] = nil
	pqEnv.index = -1
	*pq = old[:n-1]
	return pqEnv
}

// Assert the priority queue scheduler implements the queue interface at
// compile-time.
var _ queue = (*pqScheduler)(nil)

type pqScheduler struct {
	logger       log.Logger
	metrics      *Metrics
	lc           *metricsLabelCache
	size         uint
	pq           *priorityQueue
	capacity     uint
	maxLen       int
	chPriorities map[ChannelID]uint

	enqueueCh chan Envelope
	dequeueCh chan Envelope

	closeFn func()
	closeCh <-chan struct{}
	done    chan struct{}
}

// newPQScheduler returns a scheduler holding at most capacity bytes of
// messages and maxLen envelopes, besides those in its enqueue and dequeue
// buffers.
func newPQScheduler(
	logger log.Logger,
	m *Metrics,
	lc *metricsLabelCache,
	chDescs map[ChannelID]*ChannelDescriptor,
	enqueueBuf, dequeueBuf, capacity uint,
	maxLen int,
) *pqScheduler {
	chPriorities := make(map[ChannelID]uint, len(chDescs))
	for _, chDesc := range chDescs {
		chPriorities[chDesc.ID] = uint(chDesc.Priority)
	}

	pq := make(priorityQueue, 0)
	heap.Init(&pq)

	closeCh := make(chan struct{})
	once := &sync.Once{}

	return &pqScheduler{
		logger:       logger.With("router", "scheduler"),
		metrics:      m,
		lc:           lc,
		capacity:     capacity,
		maxLen:       maxLen,
		chPriorities: chPriorities,
		pq:           &pq,
		enqueueCh:    make(chan Envelope, enqueueBuf),
		dequeueCh:    make(chan Envelope, dequeueBuf),
		closeFn:      func() { once.Do(func() { close(closeCh) }) },
		closeCh:      closeCh,
		done:         make(chan struct{}),
	}
}

// start starts non-blocking process that starts the priority queue scheduler.
func (s *pqScheduler) start(ctx context.Context) { go s.process(ctx) }
func (s *pqScheduler) enqueue() chan<- Envelope  { return s.enqueueCh }
func (s *pqScheduler) dequeue() <-chan Envelope  { return s.dequeueCh }
func (s *pqScheduler) close()                    { s.closeFn() }
func (s *pqScheduler) closed() <-chan struct{}   { return s.done }

// process admits incoming Envelopes and hands the highest-priority one held to
// dequeueCh, so a consumer that stops reading never blocks the producer. If
// there is sufficient capacity, an incoming Envelope is enqueued; otherwise,
// lower priority Envelopes are dropped to make room for it. If there isn't
// sufficient capacity at lower priorities for the incoming Envelope, it is
// dropped. Envelopes still held when the scheduler stops are released.
func (s *pqScheduler) process(ctx context.Context) {
	defer close(s.done)
	defer s.release()

	for {
		// Sending on a nil channel blocks forever, so the send case stays disabled
		// while the queue is empty.
		var out chan<- Envelope
		var next Envelope
		if s.pq.Len() > 0 {
			out, next = s.dequeueCh, s.pq.get(0).envelope
		}

		select {
		case e := <-s.enqueueCh:
			s.admit(&pqEnvelope{
				envelope:  e,
				size:      uint(proto.Size(e.Message)),
				priority:  s.chPriorities[e.ChannelID],
				timestamp: time.Now().UTC(),
			})

		case out <- next:
			pqEnv := heap.Pop(s.pq).(*pqEnvelope)
			s.size -= pqEnv.size
			s.metrics.PeerSendBytesTotal.With(
				"chID", strconv.Itoa(int(pqEnv.envelope.ChannelID)),
				"peer_id", string(pqEnv.envelope.To),
				"message_type", s.lc.ValueToMetricLabel(pqEnv.envelope.Message)).Add(float64(pqEnv.size))
			s.metrics.PeerPendingSendBytes.With(
				"peer_id", string(pqEnv.envelope.To)).Add(float64(-pqEnv.size))

		case <-ctx.Done():
			return
		case <-s.closeCh:
			return
		}
	}
}

// admit enqueues pqEnv, then drops Envelopes until the queue is within its
// limits again: those of lower priority, lowest first, if dropping them
// suffices, or else pqEnv itself.
func (s *pqScheduler) admit(pqEnv *pqEnvelope) {
	s.push(pqEnv)
	if !s.exceeds(s.size, s.pq.Len()) {
		return
	}

	// Sorted, every lower-priority Envelope follows pqEnv.
	sort.Sort(s.pq)
	keep, size := s.pq.Len(), s.size
	for keep > 0 && s.exceeds(size, keep) && s.pq.get(keep-1).priority < pqEnv.priority {
		keep--
		size -= s.pq.get(keep).size
	}
	if s.exceeds(size, keep) {
		heap.Init(s.pq)
		heap.Remove(s.pq, pqEnv.index)
		s.drop(pqEnv)
		return
	}

	for _, dropped := range (*s.pq)[keep:] {
		s.drop(dropped)
	}
	clear((*s.pq)[keep:])
	*s.pq = (*s.pq)[:keep]
	heap.Init(s.pq)
}

func (s *pqScheduler) exceeds(size uint, length int) bool {
	return size > s.capacity || length > s.maxLen
}

// drop discards pqEnv, which the caller has already removed from the queue.
func (s *pqScheduler) drop(pqEnv *pqEnvelope) {
	s.size -= pqEnv.size
	s.metrics.PeerQueueDroppedMsgs.With("ch_id", strconv.Itoa(int(pqEnv.envelope.ChannelID))).Add(1)
	s.metrics.PeerPendingSendBytes.With("peer_id", string(pqEnv.envelope.To)).Add(float64(-pqEnv.size))
	pqEnv.envelope.NotifyDelivery()
}

// release unblocks the senders of the Envelopes still held.
func (s *pqScheduler) release() {
	for _, pqEnv := range *s.pq {
		s.metrics.PeerPendingSendBytes.With("peer_id", string(pqEnv.envelope.To)).Add(float64(-pqEnv.size))
		pqEnv.envelope.NotifyDelivery()
	}
	clear(*s.pq)
	*s.pq = (*s.pq)[:0]
	s.size = 0
}

func (s *pqScheduler) push(pqEnv *pqEnvelope) {
	// enqueue the incoming Envelope
	heap.Push(s.pq, pqEnv)
	s.size += pqEnv.size
	s.metrics.PeerQueueMsgSize.With("ch_id", strconv.Itoa(int(pqEnv.envelope.ChannelID))).Add(float64(pqEnv.size))
	s.metrics.PeerPendingSendBytes.With("peer_id", string(pqEnv.envelope.To)).Add(float64(pqEnv.size))
}
