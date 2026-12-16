package p2p

import (
	sync "github.com/sasha-s/go-deadlock"
)

// defaultCapacity is the byte capacity of a priority queue: 20 MB. It must hold
// the largest single message on Dash networks, a state-sync chunk, with a
// quarter to spare for its encoding; otherwise even an empty queue refuses it.
// Block-sync responses for blocks larger than this are refused too.
const defaultCapacity = uint(chunkMsgSize + chunkMsgSize/4)

// priorityQueueCapacityMultiplier bounds queued envelopes relative to the configured buffer size.
const priorityQueueCapacityMultiplier = 32

// queueOverflow selects what a queue does with an Envelope arriving past its
// bounds. Only the priority queue applies it.
type queueOverflow int

const (
	// overflowDrop drops Envelopes by priority, so the producer does not wait.
	overflowDrop queueOverflow = iota
	// overflowWait makes the producer wait until the Envelope fits.
	overflowWait
)

// queue does QoS scheduling for Envelopes, enqueueing and dequeueing according
// to some policy. Queues are used at contention points, i.e.:
//
// - Receiving inbound messages to a single channel from all peers.
// - Sending outbound messages to a single peer from all channels.
type queue interface {
	// enqueue returns a channel for submitting envelopes.
	enqueue() chan<- Envelope

	// dequeue returns a channel ordered according to some queueing policy.
	dequeue() <-chan Envelope

	// close closes the queue. After this call enqueue() will block, so the
	// caller must select on closed() as well to avoid blocking forever. The
	// enqueue() and dequeue() channels will not be closed.
	close()

	// closed returns a channel that's closed when the scheduler is closed.
	closed() <-chan struct{}
}

// fifoQueue is a simple unbuffered lossless queue that passes messages through
// in the order they were received, and blocks until message is received.
type fifoQueue struct {
	queueCh chan Envelope
	closeFn func()
	closeCh <-chan struct{}
}

func newFIFOQueue(size int) queue {
	closeCh := make(chan struct{})
	once := &sync.Once{}

	return &fifoQueue{
		queueCh: make(chan Envelope, size),
		closeFn: func() { once.Do(func() { close(closeCh) }) },
		closeCh: closeCh,
	}
}

func (q *fifoQueue) enqueue() chan<- Envelope { return q.queueCh }
func (q *fifoQueue) dequeue() <-chan Envelope { return q.queueCh }
func (q *fifoQueue) close()                   { q.closeFn() }
func (q *fifoQueue) closed() <-chan struct{}  { return q.closeCh }
