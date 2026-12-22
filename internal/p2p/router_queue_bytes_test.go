package p2p

import (
	"context"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// sendConn passes on the messages sent to a peer.
type sendConn struct {
	Connection
	sent chan []byte
}

func (c *sendConn) SendMessage(_ context.Context, _ ChannelID, bz []byte) error {
	c.sent <- bz
	return nil
}

// TestRouterDeliversLargestBlockResponse sends block responses larger than
// defaultCapacity through the queues of the serving and the requesting node.
func TestRouterDeliversLargestBlockResponse(t *testing.T) {
	for name, blockBytes := range map[string]int64{
		"default Block.MaxBytes": types.DefaultBlockParams().MaxBytes,
		// What the channel's message capacity leaves for the block, less its framing.
		"largest message": types.MaxBlockSizeBytes - 1<<20,
	} {
		for _, budgetDisabled := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: " without receive budget"}[budgetDisabled], func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				require.Greater(t, blockBytes, int64(defaultCapacity))
				desc := ChannelDescriptors(config.DefaultConfig())[BlockSyncChannel]

				server := recvBudgetTestRouter(t, ctx, queueTypePriority, NopMetrics(), budgetDisabled)
				out, err := server.OpenChannel(ctx, desc)
				require.NoError(t, err)
				queue := server.getOrMakeQueue("client", ChannelIDSet{desc.ID: {}})
				conn := &sendConn{sent: make(chan []byte, 1)}
				go func() { _ = server.sendPeer(ctx, "client", conn, queue) }()
				require.NoError(t, out.Send(ctx, Envelope{To: "client",
					Message: &blocksync.BlockResponse{Block: make([]byte, blockBytes)}}))
				var bz []byte
				select {
				case bz = <-conn.sent:
				case <-ctx.Done():
					t.Fatal("the serving node did not send the block response")
				}

				client := recvBudgetTestRouter(t, ctx, queueTypePriority, NopMetrics(), budgetDisabled)
				in, err := client.OpenChannel(ctx, desc)
				require.NoError(t, err)
				require.ErrorIs(t, client.receivePeer(ctx, ctx, "server",
					&channelConn{chID: desc.ID, payloads: [][]byte{bz}}, 1), io.EOF)
				iter := in.Receive(ctx)
				require.True(t, iter.Next(ctx), "the block response was not received")
				require.Len(t, iter.Envelope().Message.(*blocksync.BlockResponse).Block, int(blockBytes))
			})
		}
	}
}

// TestInboundQueueBytes has one peer send block parts of 32 MB in total, while no
// reactor takes any. With a receive budget they are all queued, as is a message
// of another peer. Without one, the queue's own byte limit makes the peer wait.
func TestInboundQueueBytes(t *testing.T) {
	const parts = 1600
	payload := func(size int) []byte {
		e := Envelope{Message: &tmcons.BlockPart{Height: 1, Part: tmproto.Part{Bytes: make([]byte, size)}}}
		pe, err := e.ToProto()
		require.NoError(t, err)
		bz, err := proto.Marshal(pe)
		require.NoError(t, err)
		return bz
	}
	payloads := make([][]byte, parts)
	for i := range payloads {
		payloads[i] = payload(20_000)
	}
	for _, budgetDisabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "receive budget", true: "no receive budget"}[budgetDisabled], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			m := newRecvBudgetMetrics()
			r := recvBudgetTestRouter(t, ctx, queueTypePriority, m.Metrics, budgetDisabled)
			desc := ConsensusChannelDescriptors()[ConsensusDataChannel]
			ch, err := r.OpenChannel(ctx, desc)
			require.NoError(t, err)
			receive := func(peer types.NodeID, payloads [][]byte) <-chan error {
				done := make(chan error, 1)
				go func() {
					done <- r.receivePeer(ctx, ctx, peer, &channelConn{chID: desc.ID, payloads: payloads}, 1)
				}()
				return done
			}

			busy := receive("busy", payloads)
			if budgetDisabled {
				select {
				case err := <-busy:
					t.Fatalf("the queue took more than its byte limit: %v", err)
				case <-time.After(500 * time.Millisecond):
				}
				receiveN(ctx, t, ch.Receive(ctx), parts)
				require.ErrorIs(t, <-busy, io.EOF)
				return
			}
			for _, done := range []<-chan error{busy, receive("other", payloads[:1])} {
				select {
				case err := <-done:
					require.ErrorIs(t, err, io.EOF)
				case <-time.After(5 * time.Second):
					t.Fatal("receiving waited for the reactor")
				}
			}
			require.Zero(t, m.dropped(t, desc.ID))
			require.LessOrEqual(t, recvBudgetOf(r, desc.ID).used(), desc.RecvQueueBytes)
			receiveN(ctx, t, ch.Receive(ctx), parts+1)
			require.Zero(t, recvBudgetOf(r, desc.ID).used())
		})
	}
}

// TestOutboundQueueBytes offers a peer queue 100 MB while nothing is sent. No
// receive budget covers these messages, so the queue's own byte limit applies.
func TestOutboundQueueBytes(t *testing.T) {
	const offered, messageBytes = 100, 1_000_000
	for _, budgetDisabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "receive budget", true: "no receive budget"}[budgetDisabled], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			metrics, drops := metricsCountingDrops()
			r := recvBudgetTestRouter(t, ctx, queueTypePriority, metrics, budgetDisabled)
			q := r.getOrMakeQueue("peer", nil).(*pqScheduler)
			message := &blocksync.BlockResponse{Block: make([]byte, messageBytes)}
			for range offered {
				enqueuePQ(t, ctx, q, Envelope{ChannelID: BlockSyncChannel, To: "peer", Message: message})
			}
			waitPQAdmitted(t, ctx, q)

			// The output buffer is full, and the queue holds what fits its limit.
			held := cap(q.dequeueCh) + int(defaultCapacity)/proto.Size(message)
			requireQueueDrops(t, drops, map[string]float64{strconv.Itoa(int(BlockSyncChannel)): float64(offered - held)})
		})
	}
}
