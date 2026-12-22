package p2p

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
)

// TestPQSchedulerAdmitInvariants checks admit against its contract on random
// sequences: the queue stays within its limits, except for the size of an
// envelope queued alone, keeps arrival order within a priority, and drops only
// envelopes of lower priority than the incoming one, lowest priority and oldest
// first and no more than needed, or else the incoming one.
func TestPQSchedulerAdmitInvariants(t *testing.T) {
	priorities := map[ChannelID]uint{1: 1, 2: 2, 3: 3, 4: 4}
	for seed := int64(1); seed <= 200; seed++ {
		rng := rand.New(rand.NewSource(seed))
		capacity, maxLen := uint(30+rng.Intn(400)), 1+rng.Intn(12)
		// Nothing reads the unbuffered output, so admit never hands off.
		s := newPQScheduler(NopMetrics(), newMetricsLabelCache(),
			func(chID ChannelID) uint { return priorities[chID] }, 0, 0, capacity, maxLen, overflowDrop)
		arrival := map[*testMessage]int{}
		for step := range 300 {
			if rng.Intn(4) == 0 && s.length > 0 {
				s.pop()
				continue
			}
			chID := ChannelID(1 + rng.Intn(4))
			msg := &testMessage{Value: strings.Repeat("x", rng.Intn(60))}
			arrival[msg] = step
			e := Envelope{ChannelID: chID, Message: msg}
			done := e.EnableDeliveryNotification()
			before := heldPQ(s)
			s.admit(e)
			after := heldPQ(s)

			var size uint
			for i, held := range after {
				size += held.size
				if i > 0 && held.priority == after[i-1].priority {
					require.Less(t, arrival[after[i-1].msg()], arrival[held.msg()], "seed %d: arrival order", seed)
				}
			}
			require.Equal(t, size, s.size, "seed %d", seed)
			require.Equal(t, len(after), s.length, "seed %d", seed)
			require.True(t, s.size <= capacity || s.length == 1, "seed %d", seed)
			require.LessOrEqual(t, s.length, maxLen, "seed %d", seed)

			kept := map[*testMessage]bool{}
			for _, held := range after {
				kept[held.msg()] = true
			}
			var lost []*pqEnvelope
			for _, held := range before {
				if !kept[held.msg()] {
					lost = append(lost, held)
					requireDelivered(t, held.envelope, seed)
				}
			}
			incoming := priorities[chID]
			if !kept[msg] {
				require.Empty(t, lost, "seed %d: incoming dropped together with held envelopes", seed)
				lowerSize, lowerLen := size, len(before)
				for _, held := range before {
					if held.priority < incoming {
						lowerSize -= held.size
						lowerLen--
					}
				}
				require.True(t, lowerLen > 0 && lowerSize+uint(proto.Size(msg)) > capacity || lowerLen+1 > maxLen,
					"seed %d: incoming dropped although dropping lower priorities made room", seed)
				select {
				case <-done:
				default:
					t.Fatalf("seed %d: incoming drop not notified", seed)
				}
				continue
			}
			var last *pqEnvelope
			for _, l := range lost {
				require.Less(t, l.priority, incoming, "seed %d: dropped an envelope of equal or higher priority", seed)
				for _, held := range after {
					if held.priority < incoming {
						require.True(t, held.priority > l.priority ||
							held.priority == l.priority && arrival[held.msg()] > arrival[l.msg()],
							"seed %d: dropped an envelope before a lower-priority or older one", seed)
					}
				}
				if last == nil || l.priority > last.priority ||
					l.priority == last.priority && arrival[l.msg()] > arrival[last.msg()] {
					last = l
				}
			}
			// Drops go lowest priority and oldest first, so the last one dropped
			// must have been needed: keeping it would exceed a limit.
			if last != nil {
				require.True(t, s.size+last.size > capacity || s.length+1 > maxLen,
					"seed %d: dropped more than needed", seed)
			}
		}
	}
}

// heldPQ lists the queued envelopes by descending priority, in arrival order.
func heldPQ(s *pqScheduler) []*pqEnvelope {
	var held []*pqEnvelope
	for _, priority := range s.priorities {
		fifo := s.fifos[priority]
		held = append(held, fifo.items[fifo.head:]...)
	}
	return held
}

func (e *pqEnvelope) msg() *testMessage { return e.envelope.Message.(*testMessage) }

func requireDelivered(t *testing.T, e Envelope, seed int64) {
	t.Helper()
	select {
	case <-e.EnableDeliveryNotification():
	default:
		t.Fatalf("seed %d: dropped envelope not notified", seed)
	}
}
