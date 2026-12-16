package consensus

import (
	"bytes"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// A proposal is decoded with its witness_part_set_header (field 10). The rules
// in force at its height then decide whether the node reads the field: below
// CONSENSUS_VERSION_3, and for another height, the proposal is verified,
// logged and relayed exactly as earlier releases, which drop the field, see it.
func TestReceivedProposalWitnessPartSetHeader(t *testing.T) {
	hash := bytes.Repeat([]byte{0x11}, 32)
	proposal := types.NewProposal(10, 1, 0, -1, types.BlockID{
		Hash:          hash,
		PartSetHeader: types.PartSetHeader{Total: 1, Hash: hash},
		StateID:       hash,
	}, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	proposal.Signature = []byte{1}
	legacyBz := legacyBytes(t, &ProposalMessage{Proposal: proposal})

	withField := *proposal
	withField.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{0x22}, 32)}
	wire, err := MsgToProto(&ProposalMessage{Proposal: &withField})
	require.NoError(t, err)
	bz, err := proto.Marshal(wire)
	require.NoError(t, err)
	require.NotEqual(t, legacyBz, bz)

	var pb tmcons.Message
	require.NoError(t, proto.Unmarshal(bz, &pb))
	msg, err := MsgFromProtoMsg(&pb)
	require.NoError(t, err)
	decoded := msg.(*ProposalMessage).Proposal
	require.Equal(t, withField.WitnessPartSetHeader, decoded.WitnessPartSetHeader)

	stateAt := func(height int64, version tmproto.VersionParams_ConsensusVersion) *StateData {
		var state sm.State
		state.ConsensusParams.Version.ConsensusVersion = int32(version)
		return &StateData{RoundState: cstypes.RoundState{Height: height}, state: state}
	}
	for name, stateData := range map[string]*StateData{
		"version 2":      stateAt(10, tmproto.VersionParams_CONSENSUS_VERSION_2),
		"another height": stateAt(9, tmproto.VersionParams_CONSENSUS_VERSION_3),
	} {
		t.Run(name, func(t *testing.T) {
			got := receivedProposal(stateData, decoded)
			require.Nil(t, got.WitnessPartSetHeader)
			require.NotNil(t, decoded.WitnessPartSetHeader, "the decoded message is not changed")
			require.Equal(t,
				types.ProposalBlockSignBytes("chain", proposal.ToProto()),
				types.ProposalBlockSignBytes("chain", got.ToProto()))
			require.Equal(t, legacyBz, legacyBytes(t, &ProposalMessage{Proposal: got}))
		})
	}
	require.Same(t, decoded, receivedProposal(stateAt(10, tmproto.VersionParams_CONSENSUS_VERSION_3), decoded))
}
