package client

import (
	"context"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/mocks"
	protomem "github.com/dashpay/tenderdash/proto/tendermint/mempool"
	"github.com/dashpay/tenderdash/types"
)

// A transaction without a witness is sent in today's bytes; a witness travels
// beside its transaction.
func TestSendTxsWitness(t *testing.T) {
	tx := types.Tx("sender=key=1")
	legacy, err := proto.Marshal(&protomem.Txs{Txs: [][]byte{tx}})
	require.NoError(t, err)

	testCases := []struct {
		name    string
		witness []byte
		want    *protomem.Txs
	}{
		{name: "no witness", want: &protomem.Txs{Txs: [][]byte{tx}}},
		{name: "witness", witness: []byte("w"), want: &protomem.Txs{Txs: [][]byte{tx}, Witnesses: [][]byte{[]byte("w")}}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			channel := mocks.NewChannel(t)
			var sent p2p.Envelope
			channel.On("Send", mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { sent = args.Get(1).(p2p.Envelope) }).
				Once().
				Return(nil)
			client := New(
				map[p2p.ChannelID]*p2p.ChannelDescriptor{p2p.MempoolChannel: {ID: p2p.MempoolChannel, Name: "mempool"}},
				func(context.Context, *p2p.ChannelDescriptor) (p2p.Channel, error) { return channel, nil },
			)

			require.NoError(t, client.SendTxs(context.Background(), "peer", tx, tc.witness))

			require.Equal(t, types.NodeID("peer"), sent.To)
			require.Equal(t, tc.want, sent.Message)
			if tc.witness == nil {
				bz, err := proto.Marshal(sent.Message)
				require.NoError(t, err)
				require.Equal(t, legacy, bz)
			}
		})
	}
}

// An actual envelope sent by Client.SendTxs for a transaction and witness at
// mempool.max-tx-bytes together must fit within the configured mempool channel
// receive capacity, including the standard RequestID attribute.
func TestSendTxsEnvelopeFitsMempoolChannelCapacity(t *testing.T) {
	const maxTxBytes = 4 << 10
	cfg := config.DefaultConfig()
	cfg.Mempool.MaxTxBytes = maxTxBytes
	descriptors := p2p.ChannelDescriptors(cfg)
	mempoolDesc := descriptors[p2p.MempoolChannel]
	require.NotNil(t, mempoolDesc)

	channel := mocks.NewChannel(t)
	var sent p2p.Envelope
	channel.On("Send", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { sent = args.Get(1).(p2p.Envelope) }).
		Once().
		Return(nil)

	client := New(
		descriptors,
		func(context.Context, *p2p.ChannelDescriptor) (p2p.Channel, error) { return channel, nil },
	)

	tx := make(types.Tx, maxTxBytes/2)
	witness := make([]byte, maxTxBytes-len(tx))

	require.NoError(t, client.SendTxs(context.Background(), "peer", tx, witness))
	require.NotEmpty(t, sent.Attributes[RequestIDAttribute])

	protoEnv, err := sent.ToProto()
	require.NoError(t, err)
	bz, err := proto.Marshal(protoEnv)
	require.NoError(t, err)

	assert.LessOrEqual(t, len(bz), mempoolDesc.RecvMessageCapacity)
}
