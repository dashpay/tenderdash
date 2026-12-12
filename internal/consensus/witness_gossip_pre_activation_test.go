package consensus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/internal/p2p"
	sm "github.com/dashpay/tenderdash/internal/state"
	statemocks "github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/bits"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// version2Params are genesis parameters before CONSENSUS_VERSION_3.
func version2Params(c *types.ConsensusParams) {
	c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
}

// fixedGossipParts is a complete part set of three block parts with fixed bytes.
func fixedGossipParts() *types.PartSet {
	data := bytes.Repeat([]byte{0x5a}, 2*int(types.BlockPartSizeBytes)+100)
	return types.NewPartSetFromData(data, types.BlockPartSizeBytes)
}

func sha256Hex(bz []byte) string {
	sum := sha256.Sum256(bz)
	return hex.EncodeToString(sum[:])
}

// Before CONSENSUS_VERSION_3 a node announces its round, and records what a
// peer holds, in the bytes earlier releases use: the NewValidBlock on the
// wire and the peer state that dump_consensus_state shows.
func TestGossipBytesUnchangedBeforeActivation(t *testing.T) {
	parts := fixedGossipParts()
	rs := cstypes.RoundState{Height: 7, Round: 2, Step: cstypes.RoundStepPrevote, ProposalBlockParts: parts}
	nvb, err := proto.Marshal(rs.NewValidBlockMessage())
	require.NoError(t, err)
	assert.Equal(t, "039e8f7dbee5642b8590082613496f6e971ef214c87d4f6c5794d16eea412129", sha256Hex(nvb))

	ps := NewPeerState(log.NewNopLogger(), "peer")
	ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: 7, Round: 2, Step: cstypes.RoundStepPropose})
	blockID := types.BlockID{Hash: bytes.Repeat([]byte{0x11}, 32), PartSetHeader: parts.Header()}
	ps.SetHasProposal(&types.Proposal{Height: 7, Round: 2, POLRound: -1, BlockID: blockID})
	ps.SetHasProposalBlockPart(7, 2, 1)
	announced := bits.NewBitArray(int(parts.Total()))
	announced.SetIndex(0, true)
	ps.ApplyNewValidBlockMessage(&NewValidBlockMessage{
		Height: 7, Round: 2, BlockPartSetHeader: parts.Header(), BlockParts: announced,
	})
	ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.StartTime = time.Time{} })
	dump, err := ps.ToJSON()
	require.NoError(t, err)
	assert.Equal(t, "3a832b47fcee9956b619a3121279bea32292c73d1b8ee69fbc7c7cf574384cc7", sha256Hex(dump), "%s", dump)
}

// Before CONSENSUS_VERSION_3 a node reads a NewValidBlock as earlier releases
// do: decodable witness fields, valid or not, change nothing.
func TestNewValidBlockWitnessFieldsIgnoredBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, _, _ := newPreActivationState(ctx, t)
	stateData := cs.GetStateData()
	parts := fixedGossipParts()
	header := newTestWitnessHeader()
	blockHeader := parts.Header()
	legacy := &tmcons.NewValidBlock{
		Height:             stateData.Height,
		Round:              stateData.Round,
		BlockPartSetHeader: blockHeader.ToProto(),
		BlockParts:         parts.BitArray().ToProto(),
	}
	withFields := func(h *tmproto.PartSetHeader, b *bits.BitArray) *tmcons.NewValidBlock {
		msg := *legacy
		msg.WitnessPartSetHeader, msg.WitnessParts = h, b.ToProto()
		return &msg
	}
	headerPB := header.ToProto()
	testCases := map[string]*tmcons.NewValidBlock{
		"well formed":              withFields(&headerPB, bits.NewBitArray(int(header.Total))),
		"bits of the wrong length": withFields(&headerPB, bits.NewBitArray(int(header.Total)+5)),
		"bits without a header":    withFields(nil, bits.NewBitArray(3)),
		"header without bits":      withFields(&headerPB, nil),
	}
	apply := func(t *testing.T, msg proto.Message) []byte {
		t.Helper()
		ps := NewPeerState(log.NewNopLogger(), "peer")
		ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: stateData.Height, Round: stateData.Round, Step: cstypes.RoundStepPropose})
		ps.UpdateRoundState(func(prs *cstypes.PeerRoundState) { prs.StartTime = time.Time{} })
		r := &Reactor{logger: log.NewNopLogger(), state: cs, peers: map[types.NodeID]*PeerState{"peer": ps}}
		envelope := &p2p.Envelope{From: "peer", ChannelID: p2p.ConsensusStateChannel, Message: msg}
		require.NoError(t, r.handleMessage(ctx, envelope, channelBundle{}))
		dump, err := ps.ToJSON()
		require.NoError(t, err)
		return dump
	}
	want := apply(t, legacy)
	for name, msg := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, string(want), string(apply(t, msg)))
		})
	}
}

// recordingChannel records the messages a node sends on one channel and
// passes them on.
type recordingChannel struct {
	p2p.Channel
	mtx  *sync.Mutex
	sent *[]proto.Message
}

func (ch *recordingChannel) Send(ctx context.Context, envelope p2p.Envelope) error {
	ch.mtx.Lock()
	*ch.sent = append(*ch.sent, envelope.Message)
	ch.mtx.Unlock()
	if ch.Channel == nil {
		return nil
	}
	return ch.Channel.Send(ctx, envelope)
}

// Before CONSENSUS_VERSION_3 a node sends no message that only a later version
// knows (S "Sending before activation"): no WitnessPart, which an earlier
// release drops as unrecognized and charges to the sender, and no witness field
// in a NewValidBlock or a Proposal.
func TestNoWitnessMessagesSentBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const nodes = 4
	states := makeConsensusStateWithParams(ctx, t, nodes, "consensus_witness_g3_test", newTickerFunc(),
		factory.ConsensusParams(version2Params))
	var (
		mtx  sync.Mutex
		sent []proto.Message
	)
	rts := setupWithChannels(ctx, t, nodes, states, 100,
		func(_ types.NodeID, _ p2p.ChannelID, ch p2p.Channel) p2p.Channel {
			return &recordingChannel{Channel: ch, mtx: &mtx, sent: &sent}
		})
	rts.switchToConsensus(ctx)

	for height := int64(1); height <= 3; height++ {
		for _, state := range states {
			tx := []byte{byte(height), 'k', '=', 'v'}
			// A copy may already be in this mempool through gossip.
			_ = assertMempool(t, state.txNotifier).CheckTx(ctx, tx, nil, mempool.TxInfo{})
		}
		for _, sub := range rts.subs {
			require.Equal(t, height, nextBlock(ctx, t, sub).Height)
		}
	}

	mtx.Lock()
	defer mtx.Unlock()
	counts := map[string]int{}
	for _, msg := range sent {
		switch m := msg.(type) {
		case *tmcons.WitnessPart:
			counts["witness part"]++
		case *tmcons.NewValidBlock:
			counts["new valid block"]++
			assert.Nil(t, m.WitnessPartSetHeader, "NewValidBlock field 6")
			assert.Nil(t, m.WitnessParts, "NewValidBlock field 7")
		case *tmcons.Proposal:
			counts["proposal"]++
			assert.Nil(t, m.Proposal.WitnessPartSetHeader, "Proposal field 10")
		case *tmcons.BlockPart:
			counts["block part"]++
		}
	}
	assert.Zero(t, counts["witness part"], "witness parts sent before activation")
	assert.Positive(t, counts["proposal"])
	assert.Positive(t, counts["block part"])
}

// Before CONSENSUS_VERSION_3 a peer's gossip pass sends what it sends in earlier
// releases, one block part, whatever witness state the round could hold.
func TestDataGossipPassUnchangedBeforeActivation(t *testing.T) {
	ctx := context.Background()
	logger := log.NewNopLogger()
	valSet, _ := factory.MockValidatorSet()
	parts := fixedGossipParts()
	witnessParts := types.NewPartSetFromData(bytes.Repeat([]byte{0x77}, 100), types.BlockPartSizeBytes)
	params := factory.ConsensusParams(version2Params)

	ps := NewPeerState(logger, "peer")
	ps.ProTxHash = valSet.GetProTxHashes()[0]
	ps.ApplyNewRoundStepMessage(&NewRoundStepMessage{Height: 7, Round: 2, Step: cstypes.RoundStepPropose})
	ps.InitProposalBlockParts(parts.Header())
	var (
		mtx  sync.Mutex
		sent []proto.Message
	)
	rec := &recordingChannel{mtx: &mtx, sent: &sent}
	blockStore := statemocks.NewBlockStore(t)
	blockStore.On("Base").Return(int64(1)).Maybe()
	gossiper := &msgGossiper{
		logger:     logger,
		ps:         ps,
		msgSender:  &p2pMsgSender{logger: logger, ps: ps, chans: channelBundle{state: rec, data: rec, vote: rec, voteSet: rec}},
		blockStore: &blockRepository{BlockStore: blockStore, logger: logger},
		optimistic: true,
		clock:      clockwork.NewFakeClock(),
	}
	stateData := StateData{
		RoundState: cstypes.RoundState{
			Height: 7, Round: 2, Step: cstypes.RoundStepPrevote, ProposalBlockParts: parts,
			ProposalWitness: &cstypes.BlockWitness{Header: witnessParts.Header(), Parts: witnessParts, Verdict: cstypes.WitnessValid},
		},
		state: sm.State{Validators: valSet, ConsensusParams: *params},
	}
	handler := dataGossipHandler(ps, logger, blockStore, gossiper)
	for pass := 1; pass <= int(parts.Total()); pass++ {
		handler(ctx, stateData)
		require.Len(t, sent, pass, "pass %d", pass)
		require.IsType(t, &tmcons.BlockPart{}, sent[pass-1], "pass %d", pass)
	}
	handler(ctx, stateData)
	require.Len(t, sent, int(parts.Total()), "nothing is left to send")
}
