package p2p

import (
	"fmt"
	"sync/atomic"

	"github.com/go-kit/kit/metrics"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/types"
)

const (
	// recvChargeOverhead is the flat per-message part of an inbound charge,
	// covering the decoded envelope and its bookkeeping.
	recvChargeOverhead = 1024
	// minRecvQueueBytes is the smallest default inbound byte cap of a channel.
	minRecvQueueBytes = 16 << 20
	// minRecvResponseShare is the least share of one peer on a channel sized by
	// its largest regular message. It holds two seconds of receiving large
	// messages at the default recv-rate.
	minRecvResponseShare = 32 << 20
)

// twoMessagesPerPeerRecvBytes is a byte cap that lets one peer hold two decoded
// messages of the given capacity, and at least minRecvQueueBytes, and leaves
// half as much for the other peers.
func twoMessagesPerPeerRecvBytes(capacity int) int64 {
	share := max(2*recvChargeBytes(capacity, capacity)+decodeMargin, minRecvQueueBytes)
	return share + (share+1)/2
}

// recvChargeBytes is the least charge of an inbound message held in a buffer of
// the given capacity and length: the buffer, a decoded copy of the same length
// and a flat overhead. recvCharge.chargeDecoded adds what decoding takes beyond that.
func recvChargeBytes(capacity, length int) int64 {
	return int64(capacity) + int64(length) + recvChargeOverhead
}

// resolveRecvQueueBytes returns the inbound byte cap of a channel: the
// descriptor's RecvQueueBytes, or by default room for two maximum-size
// messages and at least minRecvQueueBytes. A cap that cannot hold one
// maximum-size message at its least charge is an error.
func resolveRecvQueueBytes(chDesc ChannelDescriptor) (int64, error) {
	desc := chDesc.FillDefaults()
	maxCharge := recvChargeBytes(desc.RecvMessageCapacity, desc.RecvMessageCapacity)
	if desc.RecvQueueBytes == 0 {
		return max(2*maxCharge, minRecvQueueBytes), nil
	}
	if desc.RecvQueueBytes < maxCharge {
		return 0, fmt.Errorf("channel %v: inbound byte cap %d is below %d, the charge of one maximum-size message",
			desc.ID, desc.RecvQueueBytes, maxCharge)
	}
	return desc.RecvQueueBytes, nil
}

// recvPeerShare returns how much of a channel's inbound byte cap one peer may
// hold: two thirds, but at least one maximum-size message where the cap has
// room for it. The rest stays free for the other peers.
func recvPeerShare(limit int64, chDesc ChannelDescriptor) int64 {
	capacity := chDesc.FillDefaults().RecvMessageCapacity
	return min(limit, max(limit-limit/3, recvChargeBytes(capacity, capacity)+decodeMargin))
}

// recvPeerMessages returns how many messages of a channel one peer may have
// queued: two thirds of what the channel's queue holds. It returns 0, no limit,
// for a FIFO queue: that holds only the receive buffer, and a share of it could
// refuse a regular burst of small messages. The queue's byte limit,
// defaultCapacity, is not divided between peers.
func recvPeerMessages(queueType string, chDesc ChannelDescriptor) int64 {
	if queueType != queueTypePriority {
		return 0
	}
	// Besides its own limit, a priority queue has buffers of one receive buffer.
	return int64(chDesc.RecvBufferCapacity) * (priorityQueueCapacityMultiplier + 1) * 2 / 3
}

// responseRecvLimits returns the inbound byte cap of a channel whose largest
// regular message has the given size, and one peer's share of it. The share has
// room for one such message, in an assembly buffer of up to twice its size, and
// the cap for two. Neither is below that of a minRecvResponseShare share.
func responseRecvLimits(size, capacity int) (limit, peerShare int64) {
	size = min(size, capacity)
	peerShare = max(recvChargeBytes(min(2*size, capacity), size)+decodeMargin, minRecvResponseShare)
	return 2 * peerShare, peerShare
}

// channelRecvBudget bounds the bytes of inbound messages a channel holds from
// the moment the router receives them until a reactor takes them or they are
// dropped, in total and for each peer. A nil budget admits every message.
type channelRecvBudget struct {
	// peerMessages is how many messages one peer may have accounted; 0 disables
	// the limit.
	peerMessages int64

	// peerMtx guards limit, peerShare, peers and changes of total. A peer has an
	// entry only while it has bytes accounted, whether or not it is still connected.
	peerMtx   sync.Mutex
	limit     int64
	peerShare int64
	peers     map[types.NodeID]peerRecvUsage
	total     atomic.Int64 // the accounted bytes of all peers

	// gaugeMtx orders gauge updates so the last one reports the latest total.
	// It is never held while taking another lock.
	gaugeMtx sync.Mutex
	gauge    metrics.Gauge
	retired  bool // the channel is closed; its gauge belongs to any reopened instance
}

// peerRecvUsage is what one peer has accounted on a channel.
type peerRecvUsage struct {
	bytes    int64
	messages int64
}

func newChannelRecvBudget(limit, peerShare, peerMessages int64, gauge metrics.Gauge) *channelRecvBudget {
	return &channelRecvBudget{limit: limit, peerShare: peerShare, peerMessages: peerMessages,
		peers: make(map[types.NodeID]peerRecvUsage), gauge: gauge}
}

// resize changes the cap and the peers' share of it. Accounted messages stay
// accounted, also above a lower cap; new ones are then refused until they fit.
func (b *channelRecvBudget) resize(limit, peerShare int64) {
	b.peerMtx.Lock()
	defer b.peerMtx.Unlock()
	b.limit, b.peerShare = limit, peerShare
}

// charge accounts a message of n bytes to peer and returns the charge to release
// later. It returns false, without accounting, when the message would exceed the
// cap or the peer's share of it, in bytes or messages.
func (b *channelRecvBudget) charge(peer types.NodeID, n int64) (*recvCharge, bool) {
	if b == nil {
		return nil, true
	}
	if !b.reserve(peer, n, 1) {
		return nil, false
	}
	c := &recvCharge{budget: b, peer: peer}
	c.n.Store(n)
	return c, true
}

func (b *channelRecvBudget) reserve(peer types.NodeID, n, messages int64) bool {
	if n <= 0 {
		return true
	}
	b.peerMtx.Lock()
	usage := b.peers[peer]
	ok := n <= b.peerShare-usage.bytes && n <= b.limit-b.total.Load() &&
		(b.peerMessages == 0 || usage.messages+messages <= b.peerMessages)
	if ok {
		b.peers[peer] = peerRecvUsage{bytes: usage.bytes + n, messages: usage.messages + messages}
		b.total.Add(n)
	}
	b.peerMtx.Unlock()
	if ok {
		b.publish()
	}
	return ok
}

// release returns the n bytes of one message of peer.
func (b *channelRecvBudget) release(peer types.NodeID, n int64) {
	b.peerMtx.Lock()
	b.total.Add(-n)
	usage := b.peers[peer]
	usage.bytes -= n
	usage.messages--
	if usage.bytes > 0 {
		b.peers[peer] = usage
	} else {
		delete(b.peers, peer)
	}
	b.peerMtx.Unlock()
	b.publish()
}

func (b *channelRecvBudget) used() int64 { return b.total.Load() }

// publish sets the gauge to the accounted bytes.
func (b *channelRecvBudget) publish() {
	b.gaugeMtx.Lock()
	defer b.gaugeMtx.Unlock()
	if !b.retired {
		b.gauge.Set(float64(b.total.Load()))
	}
}

// retire zeroes the gauge of a closed channel and stops later releases of its
// messages from updating it.
func (b *channelRecvBudget) retire() {
	b.gaugeMtx.Lock()
	defer b.gaugeMtx.Unlock()
	b.retired = true
	b.gauge.Set(0)
}

// recvCharge is the inbound charge of one message, shared by every copy of its
// Envelope and released at most once.
type recvCharge struct {
	budget *channelRecvBudget
	peer   types.NodeID
	n      atomic.Int64
}

// chargeDecoded raises the charge of the message encoded in bz where decoding it
// is estimated to take more memory than recvChargeBytes accounts for. It must be
// called before the charge is shared. It returns false when the message must not
// be decoded: because the difference exceeds the cap or the peer's share or,
// with an error, because the message is invalid.
func (c *recvCharge) chargeDecoded(bz []byte) (bool, error) {
	if c == nil {
		return true, nil
	}
	cost, valid := envelopeDecodeCost(bz)
	if !valid {
		return false, errMalformedEnvelope
	}
	extra := max(0, cost-recvChargeBytes(0, len(bz)))
	if !c.budget.reserve(c.peer, extra, 0) {
		if n := countAttributes(bz); n > maxEnvelopeAttributes {
			return false, fmt.Errorf("%w: %d attributes, max %d", ErrTooManyEnvelopeAttributes, n, maxEnvelopeAttributes)
		}
		return false, nil
	}
	c.n.Add(extra)
	return true, nil
}

func (c *recvCharge) release() {
	if c == nil {
		return
	}
	if n := c.n.Swap(0); n > 0 {
		c.budget.release(c.peer, n)
	}
}
