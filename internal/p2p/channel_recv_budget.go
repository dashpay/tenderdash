package p2p

import (
	"fmt"
	"sync/atomic"

	"github.com/go-kit/kit/metrics"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/internal/p2p/conn"
)

const (
	// recvChargeOverhead is the flat per-message part of an inbound charge,
	// covering the decoded envelope and its bookkeeping.
	recvChargeOverhead = 1024
	// minRecvQueueBytes is the smallest default inbound byte cap of a channel.
	minRecvQueueBytes = 16 << 20
)

// twoMessagesRecvBytes is a byte cap with room for two decoded messages of the
// given capacity, and at least minRecvQueueBytes.
func twoMessagesRecvBytes(capacity int) int64 {
	return max(2*recvChargeBytes(capacity, capacity)+decodeMargin, minRecvQueueBytes)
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

// channelRecvBudget bounds the bytes of inbound messages a channel holds from
// the moment the router receives them until a reactor takes them or they are
// dropped. A nil budget admits every message.
type channelRecvBudget struct {
	budget *conn.RecvBudget
	limit  int64

	// gaugeMtx orders gauge updates so the last one reports the latest total.
	// It is never held while taking another lock.
	gaugeMtx sync.Mutex
	gauge    metrics.Gauge
	retired  bool // the channel is closed; its gauge belongs to any reopened instance
}

func newChannelRecvBudget(limit int64, gauge metrics.Gauge) *channelRecvBudget {
	return &channelRecvBudget{budget: conn.NewRecvBudget(limit), limit: limit, gauge: gauge}
}

// charge accounts n bytes and returns the charge to release later. It returns
// false, without accounting, when the charge would exceed the cap.
func (b *channelRecvBudget) charge(n int64) (*recvCharge, bool) {
	if b == nil {
		return nil, true
	}
	if !b.budget.Reserve(n) {
		return nil, false
	}
	b.publish()
	c := &recvCharge{budget: b}
	c.n.Store(n)
	return c, true
}

func (b *channelRecvBudget) used() int64 { return b.budget.Used() }

// publish sets the gauge to the accounted bytes.
func (b *channelRecvBudget) publish() {
	b.gaugeMtx.Lock()
	defer b.gaugeMtx.Unlock()
	if !b.retired {
		b.gauge.Set(float64(b.budget.Used()))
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
	n      atomic.Int64
}

// chargeDecoded raises the charge of the message encoded in bz where decoding it
// is estimated to take more memory than recvChargeBytes accounts for. It must be
// called before the charge is shared. It returns false when the message must not
// be decoded: because the difference exceeds the cap or, with an error, because
// the message is invalid.
func (c *recvCharge) chargeDecoded(bz []byte) (bool, error) {
	if c == nil {
		return true, nil
	}
	cost, valid := envelopeDecodeCost(bz)
	if !valid {
		return false, errMalformedEnvelope
	}
	extra := max(0, cost-recvChargeBytes(0, len(bz)))
	if !c.budget.budget.Reserve(extra) {
		if n := countAttributes(bz); n > maxEnvelopeAttributes {
			return false, fmt.Errorf("%w: %d attributes, max %d", ErrTooManyEnvelopeAttributes, n, maxEnvelopeAttributes)
		}
		return false, nil
	}
	c.n.Add(extra)
	c.budget.publish()
	return true, nil
}

func (c *recvCharge) release() {
	if c == nil {
		return
	}
	if n := c.n.Swap(0); n > 0 {
		c.budget.budget.Release(n)
		c.budget.publish()
	}
}
