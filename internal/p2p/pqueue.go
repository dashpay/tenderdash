package p2p

import (
	"context"
	"slices"
	"sort"
	"strconv"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	"github.com/cosmos/gogoproto/proto"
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

func (pq priorityQueue) Len() int { return len(pq) }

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

// pqScheduler keeps one FIFO of Envelopes per channel priority and hands out
// the oldest Envelope of the highest priority first.
type pqScheduler struct {
	metrics    *Metrics
	lc         *metricsLabelCache
	priorityFn func(ChannelID) uint
	capacity   uint
	maxLen     int
	overflow   queueOverflow

	size   uint
	length int
	// fifos holds the queued Envelopes by priority; priorities lists its keys
	// in descending order.
	fifos      map[uint]*pqFIFO
	priorities []uint
	// pending is the Envelope waiting for room; no input is taken meanwhile.
	pending *pqEnvelope

	enqueueCh chan Envelope
	dequeueCh chan Envelope

	closeFn func()
	closeCh <-chan struct{}
	done    chan struct{}
}

// newPQScheduler returns a scheduler holding at most capacity bytes of
// messages and maxLen envelopes, besides those in its enqueue and dequeue
// buffers. priorityFn gives the priority of each envelope's channel; overflow
// selects whether an envelope past these bounds is dropped or waits for room.
func newPQScheduler(
	m *Metrics,
	lc *metricsLabelCache,
	priorityFn func(ChannelID) uint,
	enqueueBuf, dequeueBuf, capacity uint,
	maxLen int,
	overflow queueOverflow,
) *pqScheduler {
	closeCh := make(chan struct{})
	once := &sync.Once{}

	return &pqScheduler{
		metrics:    m,
		lc:         lc,
		priorityFn: priorityFn,
		capacity:   capacity,
		maxLen:     maxLen,
		overflow:   overflow,
		fifos:      make(map[uint]*pqFIFO),
		enqueueCh:  make(chan Envelope, enqueueBuf),
		dequeueCh:  make(chan Envelope, dequeueBuf),
		closeFn:    func() { once.Do(func() { close(closeCh) }) },
		closeCh:    closeCh,
		done:       make(chan struct{}),
	}
}

// start starts non-blocking process that starts the priority queue scheduler.
func (s *pqScheduler) start(ctx context.Context) { go s.process(ctx) }
func (s *pqScheduler) enqueue() chan<- Envelope  { return s.enqueueCh }
func (s *pqScheduler) dequeue() <-chan Envelope  { return s.dequeueCh }
func (s *pqScheduler) close()                    { s.closeFn() }
func (s *pqScheduler) closed() <-chan struct{}   { return s.done }

// process admits incoming Envelopes and hands queued ones to dequeueCh, so the
// producer does not wait for the consumer. While an Envelope waits for room
// (see place), it takes no input. Envelopes still held when the scheduler
// stops are released.
func (s *pqScheduler) process(ctx context.Context) {
	defer close(s.done)
	defer s.release()

	for {
		// Sending on a nil channel blocks forever, so the send case stays disabled
		// while the queue is empty.
		var out chan<- Envelope
		var next Envelope
		if s.length > 0 {
			out, next = s.dequeueCh, s.next().envelope
		}
		in := s.enqueueCh
		if s.pending != nil {
			in = nil
		}

		select {
		case e := <-in:
			s.admit(e)

		case out <- next:
			s.pop()
			if pqEnv := s.pending; pqEnv != nil {
				s.pending = nil
				s.place(pqEnv)
			}

		case <-ctx.Done():
			return
		case <-s.closeCh:
			return
		}
	}
}

func (s *pqScheduler) admit(e Envelope) {
	s.place(&pqEnvelope{
		envelope: e,
		size:     uint(proto.Size(e.Message)),
		priority: s.priorityFn(e.ChannelID),
	})
}

// place enqueues pqEnv, first making room by handing Envelopes to a dequeueCh
// with free slots, pqEnv itself once it outranks every queued one and fits an
// empty queue. With overflowWait, pqEnv then waits for room if it fits an empty
// queue. Otherwise lower-priority Envelopes are dropped, lowest priority and
// oldest first, if that makes room; if not, pqEnv is dropped.
func (s *pqScheduler) place(pqEnv *pqEnvelope) {
	for !s.fits(pqEnv.size, 0, 0) && s.length > 0 {
		if pqEnv.priority > s.next().priority && s.fits(pqEnv.size, s.size, s.length) {
			if s.send(pqEnv) {
				return
			}
			break
		}
		if !s.handoff() {
			break
		}
	}
	if !s.fits(pqEnv.size, 0, 0) {
		if s.overflow == overflowWait && s.fits(pqEnv.size, s.size, s.length) {
			s.pending = pqEnv
			return
		}
		var lowerSize uint
		var lowerLen int
		for _, priority := range s.priorities {
			if priority < pqEnv.priority {
				lowerSize += s.fifos[priority].size
				lowerLen += s.fifos[priority].len()
			}
		}
		if !s.fits(pqEnv.size, lowerSize, lowerLen) {
			s.drop(pqEnv)
			return
		}
		for i := len(s.priorities) - 1; i >= 0 && s.priorities[i] < pqEnv.priority; i-- {
			fifo := s.fifos[s.priorities[i]]
			for fifo.len() > 0 && !s.fits(pqEnv.size, 0, 0) {
				s.drop(s.remove(fifo))
			}
		}
	}
	s.push(pqEnv)
}

// fits reports whether an Envelope of size fits once Envelopes totalling
// freedSize bytes and freedLen in number are removed.
func (s *pqScheduler) fits(size, freedSize uint, freedLen int) bool {
	return s.size-freedSize+size <= s.capacity && s.length-freedLen+1 <= s.maxLen
}

func (s *pqScheduler) push(pqEnv *pqEnvelope) {
	fifo, ok := s.fifos[pqEnv.priority]
	if !ok {
		fifo = &pqFIFO{}
		s.fifos[pqEnv.priority] = fifo
		i := sort.Search(len(s.priorities), func(i int) bool { return s.priorities[i] < pqEnv.priority })
		s.priorities = slices.Insert(s.priorities, i, pqEnv.priority)
	}
	fifo.push(pqEnv)
	s.size += pqEnv.size
	s.length++
	s.metrics.PeerQueueMsgSize.With("ch_id", strconv.Itoa(int(pqEnv.envelope.ChannelID))).Add(float64(pqEnv.size))
	s.metrics.PeerPendingSendBytes.With("peer_id", string(pqEnv.envelope.To)).Add(float64(pqEnv.size))
}

// next returns the oldest Envelope of the highest priority; the queue must not
// be empty.
func (s *pqScheduler) next() *pqEnvelope {
	for _, priority := range s.priorities {
		if fifo := s.fifos[priority]; fifo.len() > 0 {
			return fifo.front()
		}
	}
	panic("pqScheduler: next on an empty queue")
}

// handoff moves the next Envelope to dequeueCh if it has room.
func (s *pqScheduler) handoff() bool {
	if s.length == 0 {
		return false
	}
	select {
	case s.dequeueCh <- s.next().envelope:
		s.pop()
		return true
	default:
		return false
	}
}

// send hands pqEnv, which was never queued, to dequeueCh if it has room.
func (s *pqScheduler) send(pqEnv *pqEnvelope) bool {
	select {
	case s.dequeueCh <- pqEnv.envelope:
		s.metrics.PeerQueueMsgSize.With("ch_id", strconv.Itoa(int(pqEnv.envelope.ChannelID))).Add(float64(pqEnv.size))
		s.countSent(pqEnv)
		return true
	default:
		return false
	}
}

// pop removes the Envelope next returned, once it was sent on dequeueCh.
func (s *pqScheduler) pop() {
	s.countSent(s.remove(s.fifos[s.next().priority]))
}

func (s *pqScheduler) countSent(pqEnv *pqEnvelope) {
	s.metrics.PeerSendBytesTotal.With(
		"chID", strconv.Itoa(int(pqEnv.envelope.ChannelID)),
		"peer_id", string(pqEnv.envelope.To),
		"message_type", s.lc.ValueToMetricLabel(pqEnv.envelope.Message)).Add(float64(pqEnv.size))
}

// remove takes the oldest Envelope out of fifo and the pending byte count.
func (s *pqScheduler) remove(fifo *pqFIFO) *pqEnvelope {
	pqEnv := fifo.pop()
	s.size -= pqEnv.size
	s.length--
	s.metrics.PeerPendingSendBytes.With("peer_id", string(pqEnv.envelope.To)).Add(-float64(pqEnv.size))
	return pqEnv
}

func (s *pqScheduler) drop(pqEnv *pqEnvelope) {
	s.metrics.PeerQueueDroppedMsgs.With("ch_id", strconv.Itoa(int(pqEnv.envelope.ChannelID))).Add(1)
	pqEnv.envelope.NotifyDelivery()
	pqEnv.envelope.releaseRecvCharge()
}

// release unblocks the senders of the Envelopes still queued or buffered.
// Envelopes sent on enqueueCh from now on are not released.
func (s *pqScheduler) release() {
	if s.pending != nil {
		s.pending.envelope.NotifyDelivery()
		s.pending.envelope.releaseRecvCharge()
		s.pending = nil
	}
	for _, fifo := range s.fifos {
		for fifo.len() > 0 {
			pqEnv := s.remove(fifo)
			pqEnv.envelope.NotifyDelivery()
			pqEnv.envelope.releaseRecvCharge()
		}
	}
	for _, ch := range []chan Envelope{s.dequeueCh, s.enqueueCh} {
		for range len(ch) {
			select {
			case e := <-ch:
				e.NotifyDelivery()
				e.releaseRecvCharge()
			default:
			}
		}
	}
}

// pqFIFO is a first-in, first-out queue of Envelopes of one priority.
type pqFIFO struct {
	items []*pqEnvelope
	head  int
	size  uint
}

func (f *pqFIFO) len() int               { return len(f.items) - f.head }
func (f *pqFIFO) front() *pqEnvelope     { return f.items[f.head] }
func (f *pqFIFO) push(pqEnv *pqEnvelope) { f.items = append(f.items, pqEnv); f.size += pqEnv.size }

func (f *pqFIFO) pop() *pqEnvelope {
	pqEnv := f.items[f.head]
	f.items[f.head] = nil
	f.head++
	f.size -= pqEnv.size
	switch {
	case f.head == len(f.items):
		f.items, f.head = f.items[:0], 0
	case f.head > len(f.items)/2:
		// Reclaim the consumed front once it outweighs the live entries.
		n := copy(f.items, f.items[f.head:])
		clear(f.items[n:])
		f.items, f.head = f.items[:n], 0
	}
	return pqEnv
}
