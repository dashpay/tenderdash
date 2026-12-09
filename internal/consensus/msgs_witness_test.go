package consensus

import (
	"bytes"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	"github.com/dashpay/tenderdash/types"
)

// Until a version-gated decoder exists, a proposal received with
// witness_part_set_header (field 10) is verified, logged in the WAL and relayed
// exactly as earlier releases, which drop the field, see it.
func TestProposalMessageDropsReceivedWitnessPartSetHeader(t *testing.T) {
	hash := bytes.Repeat([]byte{0x11}, 32)
	proposal := types.NewProposal(10, 1, 0, -1, types.BlockID{
		Hash:          hash,
		PartSetHeader: types.PartSetHeader{Total: 1, Hash: hash},
		StateID:       hash,
	}, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	proposal.Signature = []byte{1}

	legacyWire, err := MsgToProto(&ProposalMessage{Proposal: proposal})
	require.NoError(t, err)
	legacyBz, err := proto.Marshal(legacyWire)
	require.NoError(t, err)

	withField := *proposal
	withField.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{0x22}, 32)}
	wire, err := MsgToProto(&ProposalMessage{Proposal: &withField})
	require.NoError(t, err)
	bz, err := proto.Marshal(wire)
	require.NoError(t, err)
	require.NotEqual(t, legacyBz, bz)

	var received tmcons.Message
	require.NoError(t, proto.Unmarshal(bz, &received))
	msg, err := MsgFromProtoMsg(&received)
	require.NoError(t, err)
	got, ok := msg.(*ProposalMessage)
	require.True(t, ok)
	require.Nil(t, got.Proposal.WitnessPartSetHeader)
	require.Equal(t,
		types.ProposalBlockSignBytes("chain", proposal.ToProto()),
		types.ProposalBlockSignBytes("chain", got.Proposal.ToProto()))

	relayed, err := MsgToProto(got)
	require.NoError(t, err)
	relayedBz, err := proto.Marshal(relayed)
	require.NoError(t, err)
	require.Equal(t, legacyBz, relayedBz)
}
