package consensus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto/merkle"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// Before CONSENSUS_VERSION_3 the write-ahead log keeps the bytes earlier
// releases write for the messages it already knows.
func TestWALBytesUnchangedBeforeActivation(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	fill := func(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }
	blockID := types.BlockID{
		Hash:          fill(0x11, 32),
		PartSetHeader: types.PartSetHeader{Total: 2, Hash: fill(0x22, 32)},
		StateID:       fill(0x33, 32),
	}
	proposal := types.NewProposal(5, 7, 1, -1, blockID, at)
	proposal.Signature = fill(0x44, 96)
	part := &types.Part{
		Index: 1,
		Bytes: fill(0x55, 100),
		Proof: merkle.Proof{Total: 2, Index: 1, LeafHash: fill(0x66, 32), Aunts: [][]byte{fill(0x77, 32)}},
	}
	vote := &types.Vote{
		Type:               tmproto.PrevoteType,
		Height:             5,
		Round:              1,
		BlockID:            blockID,
		ValidatorProTxHash: fill(0x88, 32),
		ValidatorIndex:     3,
		BlockSignature:     fill(0x99, 96),
	}
	msgs := []WALMessage{
		msgInfo{Msg: &ProposalMessage{Proposal: proposal}, PeerID: "peer"},
		msgInfo{Msg: &BlockPartMessage{Height: 5, Round: 1, Part: part}, PeerID: "peer"},
		msgInfo{Msg: &VoteMessage{Vote: vote}},
		timeoutInfo{Duration: time.Second, Height: 5, Round: 1, Step: cstypes.RoundStepPropose},
		EndHeightMessage{Height: 5},
	}
	var buf bytes.Buffer
	enc := NewWALEncoder(&buf)
	for _, msg := range msgs {
		require.NoError(t, enc.Encode(&TimedWALMessage{Time: at, Msg: msg}))
	}
	sum := sha256.Sum256(buf.Bytes())
	require.Equal(t, "41674b4f361aa300b40acc44fc1eff48ee117e174fee97d00238faee57a82393", hex.EncodeToString(sum[:]))
}

// newPreActivationState is a two-validator CONSENSUS_VERSION_2 state whose
// second validator proposes round 1. The state records what it writes to the
// WAL.
func newPreActivationState(ctx context.Context, t *testing.T) (*State, *validatorStub, *recordingWAL) {
	t.Helper()
	cs, vss := makeState(ctx, t, makeStateArgs{
		validators: 2,
		consensusParams: factory.ConsensusParams(func(c *types.ConsensusParams) {
			c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		}),
	})
	wal := &recordingWAL{}
	cs.wal = wal
	incrementRound(vss[1:]...)
	return cs, vss[1], wal
}

// proposeAs builds the node's next block as vs's proposal for round, lets
// mutate change the block before it is cut into parts, and signs the proposal
// as vs.
func proposeAs(
	ctx context.Context,
	t *testing.T,
	cs *State,
	vs *validatorStub,
	round int32,
	mutate func(*types.Block),
) (*types.Proposal, *types.Block, *types.PartSet) {
	t.Helper()
	stateData := cs.GetStateData()
	block, _, err := cs.blockExecutor.create(ctx, &stateData.RoundState, round)
	require.NoError(t, err)
	require.NoError(t, stateData.Save())
	proTxHash, err := vs.GetProTxHash(ctx)
	require.NoError(t, err)
	block.ProposerProTxHash = proTxHash
	if mutate != nil {
		mutate(block)
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	proposal := types.NewProposal(block.Height, block.CoreChainLockedHeight, round, -1, block.BlockID(parts), block.Time)
	signProposalAs(ctx, t, cs, vs, proposal)
	return proposal, block, parts
}

// signProposalAs signs proposal as vs, at the validator set of its height.
func signProposalAs(ctx context.Context, t *testing.T, cs *State, vs *validatorStub, proposal *types.Proposal) {
	t.Helper()
	stateData := cs.GetStateData()
	vals := stateData.state.ValidatorsAtHeight(proposal.Height)
	p := proposal.ToProto()
	_, err := vs.SignProposal(ctx, stateData.state.ChainID, vals.QuorumType, vals.QuorumHash, p)
	require.NoError(t, err)
	proposal.Signature = p.Signature
}

// receiveFromWire encodes msg as a peer sends it and decodes it as the reactor
// and WAL replay do.
func receiveFromWire(t *testing.T, msg Message) Message {
	t.Helper()
	pb, err := MsgToProto(msg)
	require.NoError(t, err)
	bz, err := proto.Marshal(pb)
	require.NoError(t, err)
	var wire tmcons.Message
	require.NoError(t, proto.Unmarshal(bz, &wire))
	received, err := MsgFromProtoMsg(&wire)
	require.NoError(t, err)
	return received
}

func walProposalBytes(t *testing.T, wal *recordingWAL) []byte {
	t.Helper()
	wal.mtx.Lock()
	defer wal.mtx.Unlock()
	for _, record := range wal.msgs {
		if mi, ok := record.(msgInfo); ok && mi.PeerID != "" {
			if pm, ok := mi.Msg.(*ProposalMessage); ok {
				pb, err := MsgToProto(pm)
				require.NoError(t, err)
				bz, err := proto.Marshal(pb)
				require.NoError(t, err)
				return bz
			}
		}
	}
	t.Fatal("no peer proposal in the WAL")
	return nil
}

func legacyBytes(t *testing.T, msg Message) []byte {
	t.Helper()
	pb, err := MsgToProto(msg)
	require.NoError(t, err)
	bz, err := proto.Marshal(pb)
	require.NoError(t, err)
	return bz
}

func newTestWitnessHeader() *types.PartSetHeader {
	return &types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{0xab}, 32)}
}

// Before CONSENSUS_VERSION_3 a node sees the witness part set header of a
// proposal (field 10) and of a block (field 6) as earlier releases do: it
// skips them. A proposal signed over the legacy bytes is accepted, logged and
// relayed without the field; one signed with it does not verify; a block that
// carries the field is voted for as the same block without it.
func TestWitnessFieldsIgnoredBeforeActivation(t *testing.T) {
	t.Run("proposal signed over the legacy bytes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cs, vs2, wal := newPreActivationState(ctx, t)
		stateData := cs.GetStateData()
		height, round := stateData.Height, int32(1)
		voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)

		proposal, block, parts := proposeAs(ctx, t, cs, vs2, round, nil)
		legacy := legacyBytes(t, &ProposalMessage{Proposal: proposal})
		withField := *proposal
		withField.WitnessPartSetHeader = newTestWitnessHeader()
		received := receiveFromWire(t, &ProposalMessage{Proposal: &withField})

		require.NoError(t, cs.msgInfoQueue.send(ctx, received, "peer"))
		for i := 0; i < int(parts.Total()); i++ {
			require.NoError(t, cs.AddProposalBlockPart(ctx, height, round, parts.GetPart(i), "peer"))
		}
		startTestRound(ctx, cs, height, round)
		ensurePrevoteMatch(t, voteCh, height, round, block.Hash())

		got := cs.GetStateData().Proposal
		require.NotNil(t, got)
		require.Nil(t, got.WitnessPartSetHeader)
		require.Equal(t, legacy, legacyBytes(t, &ProposalMessage{Proposal: got}), "relayed bytes")
		require.Equal(t, legacy, walProposalBytes(t, wal), "WAL bytes")
	})

	t.Run("proposal signed with the field", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cs, vs2, _ := newPreActivationState(ctx, t)
		stateData := cs.GetStateData()
		height, round := stateData.Height, int32(1)
		voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)

		proposal, _, parts := proposeAs(ctx, t, cs, vs2, round, nil)
		proposal.WitnessPartSetHeader = newTestWitnessHeader()
		signProposalAs(ctx, t, cs, vs2, proposal)
		received := receiveFromWire(t, &ProposalMessage{Proposal: proposal})

		require.NoError(t, cs.msgInfoQueue.send(ctx, received, "peer"))
		for i := 0; i < int(parts.Total()); i++ {
			require.NoError(t, cs.AddProposalBlockPart(ctx, height, round, parts.GetPart(i), "peer"))
		}
		startTestRound(ctx, cs, height, round)
		ensurePrevoteMatch(t, voteCh, height, round, nil)
		require.Nil(t, cs.GetStateData().Proposal)
	})

	t.Run("block carrying the field", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cs, vs2, _ := newPreActivationState(ctx, t)
		stateData := cs.GetStateData()
		height, round := stateData.Height, int32(1)
		voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)

		proposal, block, parts := proposeAs(ctx, t, cs, vs2, round, func(b *types.Block) {
			b.WitnessPartSetHeader = newTestWitnessHeader()
		})
		blockID := proposal.BlockID

		require.NoError(t, cs.SetProposalAndBlock(ctx, proposal, parts, "peer"))
		startTestRound(ctx, cs, height, round)
		ensurePrevoteMatch(t, voteCh, height, round, block.Hash())

		got := cs.GetStateData()
		require.NotNil(t, got.ProposalBlock)
		require.Nil(t, got.ProposalBlock.WitnessPartSetHeader)
		require.True(t, got.ProposalBlock.BlockID(got.ProposalBlockParts).Equals(blockID))
	})
}

// Before CONSENSUS_VERSION_3 a witness part (envelope tag 34) is refused as an
// unrecognized message, as earlier releases refuse it.
func TestReactorRefusesWitnessPartBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, _ := newPreActivationState(ctx, t)
	height := cs.GetStateData().Height
	r := &Reactor{logger: log.NewNopLogger(), state: cs}
	for _, h := range []int64{height - 1, height, height + 1} {
		envelope := &p2p.Envelope{
			ChannelID: p2p.ConsensusDataChannel,
			Message:   &tmcons.WitnessPart{Height: h, Part: *mustPartProto(t)},
		}
		err := r.handleMessage(ctx, envelope, channelBundle{})
		require.ErrorIs(t, err, p2p.ErrUnrecognizedMessage, "height %d", h)
		require.NotErrorIs(t, err, p2p.ErrInvalidData)
	}
}

func mustPartProto(t *testing.T) *tmproto.Part {
	t.Helper()
	parts := types.NewPartSetFromData([]byte("witness"), types.BlockPartSizeBytes)
	pb, err := parts.GetPart(0).ToProto()
	require.NoError(t, err)
	return pb
}

// malformedWitnessFields are encodings of block field 6 that do not decode as
// a witness part set header.
var malformedWitnessFields = map[string][]byte{
	"varint":           {0x30, 0x01},
	"nested wire type": {0x32, 0x02, 0x0a, 0x00},
}

// withRawField returns the parts of block's encoding followed by field.
func withRawField(t *testing.T, block *types.Block, field []byte) *types.PartSet {
	t.Helper()
	pb, err := block.ToProto()
	require.NoError(t, err)
	bz, err := proto.Marshal(pb)
	require.NoError(t, err)
	return types.NewPartSetFromData(append(bz, field...), types.BlockPartSizeBytes)
}

// Before CONSENSUS_VERSION_3 a block's field 6 is skipped unparsed, as earlier
// releases skip it: one that does not decode as a witness part set header
// leaves the block valid, with the block ID of its received parts.
func TestMalformedWitnessFieldIgnoredBeforeActivation(t *testing.T) {
	for name, field := range malformedWitnessFields {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cs, vs2, _ := newPreActivationState(ctx, t)
			stateData := cs.GetStateData()
			height, round := stateData.Height, int32(1)
			voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)

			_, block, _ := proposeAs(ctx, t, cs, vs2, round, nil)
			parts := withRawField(t, block, field)
			proposal := types.NewProposal(block.Height, block.CoreChainLockedHeight, round, -1, block.BlockID(parts), block.Time)
			signProposalAs(ctx, t, cs, vs2, proposal)

			require.NoError(t, cs.SetProposalAndBlock(ctx, proposal, parts, "peer"))
			startTestRound(ctx, cs, height, round)
			ensurePrevoteMatch(t, voteCh, height, round, block.Hash())

			got := cs.GetStateData()
			require.NotNil(t, got.ProposalBlock)
			require.Nil(t, got.ProposalBlock.WitnessPartSetHeader)
			require.True(t, got.ProposalBlock.BlockID(got.ProposalBlockParts).Equals(proposal.BlockID))
		})
	}
}
