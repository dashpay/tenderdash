package p2p

import (
	"reflect"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	"github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/proto/tendermint/mempool"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
)

// A generic client (p2pclient.Client.Send) picks the channel of an envelope
// that names none with ResolveChannelID, which panics on a message type it does
// not know. This fails as soon as a consensus message type is added without a
// channel.
func TestResolveChannelIDKnowsEveryConsensusMessage(t *testing.T) {
	consensusChannels := map[ChannelID]bool{
		ConsensusStateChannel: true,
		ConsensusDataChannel:  true,
		ConsensusVoteChannel:  true,
		VoteSetBitsChannel:    true,
	}
	wrappers := (&consensus.Message{}).XXX_OneofWrappers()
	require.NotEmpty(t, wrappers)

	for _, wrapper := range wrappers {
		field := reflect.TypeOf(wrapper).Elem().Field(0)
		msg, ok := reflect.New(field.Type.Elem()).Interface().(proto.Message)
		require.True(t, ok, "%s does not hold a proto message", field.Name)

		t.Run(field.Name, func(t *testing.T) {
			var channel ChannelID
			require.NotPanics(t, func() { channel = ResolveChannelID(msg) })
			assert.True(t, consensusChannels[channel], "resolved to channel %#x", channel)
		})
	}
}

func TestResolveChannelIDSendsWitnessMessagesOnTheBlockSyncChannel(t *testing.T) {
	for _, msg := range []proto.Message{
		&blocksync.WitnessRequest{},
		&blocksync.WitnessResponse{},
		&blocksync.NoWitnessResponse{},
	} {
		assert.Equal(t, BlockSyncChannel, ResolveChannelID(msg), "%T", msg)
	}
}

func TestResolveChannelIDSendsLivenessMessagesOnTheStateChannel(t *testing.T) {
	for _, msg := range []proto.Message{
		&consensus.ProposerHeartbeat{},
		&consensus.RoundSkipVote{},
		&consensus.RoundSkipCertificate{},
	} {
		assert.Equal(t, ConsensusStateChannel, ResolveChannelID(msg), "%T", msg)
	}
}

// The mempool channel accepts one transaction and its witness whose lengths
// sum to mempool.max-tx-bytes, however the bytes are split.
func TestMempoolChannelCarriesOnePair(t *testing.T) {
	const maxTxBytes = 1 << 20
	capacity := mempoolBatchSize(maxTxBytes)

	for _, witnessLen := range []int{0, 1, 127, 128, 16383, 16384, maxTxBytes / 2, maxTxBytes - 1, maxTxBytes} {
		txs := &mempool.Txs{Txs: [][]byte{make([]byte, maxTxBytes-witnessLen)}}
		if witnessLen > 0 {
			txs.Witnesses = [][]byte{make([]byte, witnessLen)}
		}
		msg := p2pproto.Envelope{Sum: &p2pproto.Envelope_MempoolTxs{MempoolTxs: txs}}
		assert.LessOrEqual(t, msg.Size(), capacity, "witness of %d bytes", witnessLen)
	}
}
