package p2p

import (
	"context"
	"slices"
	"sort"
	"strconv"
)

// simpleQueueCapacityMultiplier bounds buffer occupancy relative to the configured buffer size.
const simpleQueueCapacityMultiplier = 32

// sqFIFORetainedCap is the largest backing array an emptied sqFIFO keeps for reuse.
const sqFIFORetainedCap = 1024

type simpleQueue struct {
	input   chan Envelope
	output  chan Envelope
	closeFn func()
	closeCh chan struct{}

	maxSize    int
	metrics    *Metrics
	priorityFn func(ChannelID) uint
}

func newSimplePriorityQueue(ctx context.Context, size int, metrics *Metrics, priorityFn func(ChannelID) uint) *simpleQueue {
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

	go q.run(ctx)
	return q
}

func (q *simpleQueue) enqueue() chan<- Envelope { return q.input }
func (q *simpleQueue) dequeue() <-chan Envelope { return q.output }
func (q *simpleQueue) close()                   { q.closeFn() }
func (q *simpleQueue) closed() <-chan struct{}  { return q.closeCh }

func (q *simpleQueue) run(ctx context.Context) {
	defer close(q.closeCh)
	defer q.closeFn()

	var buf sqBuffer
	for {
		// Sending on a nil channel blocks forever, so the send case stays disabled
		// while the buffer is empty.
		var out chan<- Envelope
		var next Envelope
		var nextFIFO *sqFIFO
		if buf.len > 0 {
			nextFIFO = buf.highest()
			out, next = q.output, nextFIFO.front()
		}

		select {
		case <-ctx.Done():
			return
		case e := <-q.input:
			buf.push(e, q.priorityFn(e.ChannelID))
			// Trim every push to bound the buffer even while output is blocked.
			q.trim(&buf)

		case out <- next:
			buf.pop(nextFIFO)
		}
	}
}

// trim drops the oldest envelopes of the lowest priority until buf holds at most maxSize.
func (q *simpleQueue) trim(buf *sqBuffer) {
	for buf.len > q.maxSize {
		dropped := buf.pop(buf.lowest())
		q.metrics.PeerQueueDroppedMsgs.With("ch_id", strconv.Itoa(int(dropped.ChannelID))).Add(1)
		dropped.NotifyDelivery()
	}
}

// sqBuffer holds queued envelopes in one FIFO per priority.
type sqBuffer struct {
	fifos []*sqFIFO // by descending priority; emptied FIFOs are kept
	len   int
}

func (b *sqBuffer) push(e Envelope, priority uint) {
	i := sort.Search(len(b.fifos), func(i int) bool { return b.fifos[i].priority <= priority })
	if i == len(b.fifos) || b.fifos[i].priority != priority {
		b.fifos = slices.Insert(b.fifos, i, &sqFIFO{priority: priority})
	}
	b.fifos[i].envelopes = append(b.fifos[i].envelopes, e)
	b.len++
}

// highest returns the non-empty FIFO of the highest priority; buf must not be empty.
func (b *sqBuffer) highest() *sqFIFO {
	for _, f := range b.fifos {
		if f.len() > 0 {
			return f
		}
	}
	panic("sqBuffer: highest on an empty buffer")
}

// lowest returns the non-empty FIFO of the lowest priority; buf must not be empty.
func (b *sqBuffer) lowest() *sqFIFO {
	for i := len(b.fifos) - 1; i >= 0; i-- {
		if f := b.fifos[i]; f.len() > 0 {
			return f
		}
	}
	panic("sqBuffer: lowest on an empty buffer")
}

func (b *sqBuffer) pop(f *sqFIFO) Envelope {
	b.len--
	return f.pop()
}

// sqFIFO holds the queued envelopes of one priority in arrival order.
type sqFIFO struct {
	priority  uint
	envelopes []Envelope
	head      int
}

func (f *sqFIFO) len() int        { return len(f.envelopes) - f.head }
func (f *sqFIFO) front() Envelope { return f.envelopes[f.head] }

func (f *sqFIFO) pop() Envelope {
	e := f.envelopes[f.head]
	f.envelopes[f.head] = Envelope{}
	f.head++
	switch {
	case f.head == len(f.envelopes):
		// Release a backing array grown by a backlog once it drains.
		if cap(f.envelopes) > sqFIFORetainedCap {
			f.envelopes = nil
		}
		f.envelopes, f.head = f.envelopes[:0], 0
	case f.head > len(f.envelopes)/2:
		// Reclaim the consumed front once it outweighs the queued envelopes.
		n := copy(f.envelopes, f.envelopes[f.head:])
		clear(f.envelopes[n:])
		f.envelopes, f.head = f.envelopes[:n], 0
	}
	return e
}
