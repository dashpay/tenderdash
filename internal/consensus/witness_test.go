package consensus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// testWitnessSize makes a sidecar of two parts.
const testWitnessSize = int(types.BlockPartSizeBytes) + 100

// envelopeOf returns the envelope committing to witness, with body as the
// application's bytes.
func envelopeOf(witness []byte, body string) types.Tx {
	hash := sha256.Sum256(witness)
	tx := append([]byte{types.EnvelopeMarker, types.EnvelopeVersion1}, hash[:]...)
	return append(tx, body...)
}

// version3Params are the genesis parameters of CONSENSUS_VERSION_3.
func version3Params(c *types.ConsensusParams) {
	zero := uint64(0)
	c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	c.Validator.VotingPowerThreshold = &zero
	c.Timeout.ProposerHeartbeat, c.Timeout.ProposerSilence = 2*time.Second, 9*time.Second
}

// allowWitnesses sets the witness parameters of cs's first height. Parameter
// validation still refuses them in a genesis document, so they are set on the
// state the genesis produced.
func allowWitnesses(t *testing.T, cs *State) {
	t.Helper()
	stateData := cs.GetStateData()
	stateData.state.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
	stateData.state.ConsensusParams.Block.WitnessRetention = 10
	require.NoError(t, stateData.Save())
}

// prepareWithEnvelope is a kvstore PrepareProposal that adds, to the
// transactions it is given, one envelope whose witness is witnessSize bytes.
func prepareWithEnvelope(witnessSize int) kvstore.PrepareTxsFunc {
	return func(req abci.RequestPrepareProposal) ([]*abci.TxRecord, error) {
		records := make([]*abci.TxRecord, 0, len(req.Txs)+1)
		for i, tx := range req.Txs {
			records = append(records, &abci.TxRecord{
				Action:  abci.TxRecord_UNMODIFIED,
				Tx:      tx,
				Witness: kvstore.WitnessAt(req.Witnesses, i),
			})
		}
		witness := bytes.Repeat([]byte{byte(req.Height)}, witnessSize)
		records = append(records, &abci.TxRecord{
			Action:  abci.TxRecord_ADDED,
			Tx:      envelopeOf(witness, fmt.Sprintf("witness%d=%d", req.Height, req.Round)),
			Witness: witness,
		})
		return records, nil
	}
}

// witnessHarness is a two-validator CONSENSUS_VERSION_3 node, not running,
// in round 1 of its first height, whose proposer is the second validator. The
// test hands it messages one at a time. It is past the propose step, so a
// complete proposal makes it cast no vote.
type witnessHarness struct {
	t   *testing.T
	ctx context.Context
	cs  *State
	app *recordingApp
	vss []*validatorStub
	// genesis is the state the node started from, before its proposer
	// selection moved the validators' priorities.
	genesis sm.State
	vs2     *validatorStub
	wal     *recordingWAL
	sd      StateData
	round   int32
}

// recordingApp is the test application. It records the ProcessProposal
// requests it receives and can reject every block.
type recordingApp struct {
	*kvstore.Application
	mtx       sync.Mutex
	processed []*abci.RequestProcessProposal
	reject    bool
}

func (a *recordingApp) ProcessProposal(
	ctx context.Context,
	req *abci.RequestProcessProposal,
) (*abci.ResponseProcessProposal, error) {
	a.mtx.Lock()
	a.processed = append(a.processed, req)
	reject := a.reject
	a.mtx.Unlock()
	if reject {
		return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_REJECT}, nil
	}
	return a.Application.ProcessProposal(ctx, req)
}

func (a *recordingApp) requests() []*abci.RequestProcessProposal {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	return append([]*abci.RequestProcessProposal(nil), a.processed...)
}

// newWitnessNode is a node of a CONSENSUS_VERSION_3 chain of validators
// validators that allows witnesses, not started. Its application adds an
// envelope to every block it builds, and the second validator proposes round 1.
func newWitnessNode(ctx context.Context, t *testing.T, validators int) (*State, []*validatorStub, *recordingApp, sm.State) {
	t.Helper()
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	kv, err := kvstore.NewMemoryApp(kvstore.WithPrepareTxsFunc(prepareWithEnvelope(testWitnessSize)),
		kvstore.WithDuplicateRequestDetection(false))
	require.NoError(t, err)
	app := &recordingApp{Application: kv}
	cs, vss := makeState(ctx, t, makeStateArgs{
		validators:      validators,
		application:     app,
		consensusParams: factory.ConsensusParams(version3Params),
	})
	allowWitnesses(t, cs)
	genesis := cs.GetStateData().state.Copy()
	cs.config.DontAutoPropose = true
	incrementRound(vss[1:]...)
	return cs, vss, app, genesis
}

func newWitnessHarness(ctx context.Context, t *testing.T) *witnessHarness {
	t.Helper()
	cs, vss, app, genesis := newWitnessNode(ctx, t, 2)
	wal := &recordingWAL{}
	cs.wal = wal
	h := &witnessHarness{
		t:       t,
		ctx:     dash.ContextWithProTxHash(ctx, cs.privValidator.ProTxHash),
		cs:      cs,
		app:     app,
		vss:     vss,
		genesis: genesis,
		vs2:     vss[1],
		wal:     wal,
		sd:      cs.GetStateData(),
		round:   1,
	}
	require.NoError(t, cs.ctrl.Dispatch(h.ctx, &EnterNewRoundEvent{Height: h.sd.Height, Round: h.round}, &h.sd))
	h.sd.Step = cstypes.RoundStepPrevote
	return h
}

// proposal is a block of the second validator, its parts and its sidecar's.
type proposal struct {
	proposal     *types.Proposal
	block        *types.Block
	parts        *types.PartSet
	witnessParts *types.PartSet
}

// propose builds the second validator's proposal for the harness's round.
func (h *witnessHarness) propose(mutateBlock func(*types.Block), mutateProposal func(*types.Proposal)) proposal {
	h.t.Helper()
	return buildProposal(h.ctx, h.t, h.cs, &h.sd.RoundState, h.vs2, h.round, mutateBlock, mutateProposal)
}

// buildProposal builds vs's proposal for round from the next block of cs at
// rs. It lets mutateBlock change the block, then mutateProposal the proposal,
// before either is cut or signed; the proposal names the block's witness part
// set header.
func buildProposal(
	ctx context.Context,
	t *testing.T,
	cs *State,
	rs *cstypes.RoundState,
	vs *validatorStub,
	round int32,
	mutateBlock func(*types.Block),
	mutateProposal func(*types.Proposal),
) proposal {
	t.Helper()
	block, witnessParts, err := cs.blockExecutor.create(ctx, rs, round)
	require.NoError(t, err)
	require.NotNil(t, witnessParts, "the test application adds an envelope")
	proTxHash, err := vs.GetProTxHash(ctx)
	require.NoError(t, err)
	block.ProposerProTxHash = proTxHash
	if mutateBlock != nil {
		mutateBlock(block)
	}
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	p := types.NewProposal(block.Height, block.CoreChainLockedHeight, round, -1, block.BlockID(parts), block.Time)
	p.WitnessPartSetHeader = block.WitnessPartSetHeader
	if mutateProposal != nil {
		mutateProposal(p)
	}
	signProposalAs(ctx, t, cs, vs, p)
	return proposal{proposal: p, block: block, parts: parts, witnessParts: witnessParts}
}

// recv dispatches msg as received from a peer.
func (h *witnessHarness) recv(msg Message) {
	h.t.Helper()
	require.NoError(h.t, h.cs.msgDispatcher.dispatch(h.ctx, &h.sd,
		msgInfo{Msg: msg, PeerID: "peer", ReceiveTime: time.Now()}))
}

func (h *witnessHarness) recvProposal(p *types.Proposal) { h.recv(&ProposalMessage{Proposal: p}) }

func (h *witnessHarness) recvBlock(parts *types.PartSet) {
	for i := 0; i < int(parts.Total()); i++ {
		h.recv(&BlockPartMessage{Height: h.sd.Height, Round: h.round, Part: parts.GetPart(i)})
	}
}

func (h *witnessHarness) recvWitness(parts *types.PartSet) {
	for i := 0; i < int(parts.Total()); i++ {
		h.recv(&WitnessPartMessage{Height: h.sd.Height, Round: h.round, Part: parts.GetPart(i)})
	}
}

// addWitnessPart hands part straight to the state machine and returns its error.
func (h *witnessHarness) addWitnessPart(part *types.Part) error {
	msg := &WitnessPartMessage{Height: h.sd.Height, Round: h.round, Part: part}
	ctx := msgInfoWithCtx(h.ctx, msgInfo{Msg: msg, PeerID: "peer"})
	return h.cs.ctrl.Dispatch(ctx, &AddWitnessPartEvent{Msg: msg, PeerID: "peer"}, &h.sd)
}

// proposaler returns a proposal setter at the harness's committed state.
func (h *witnessHarness) proposaler() *Proposaler {
	p := NewProposaler(h.cs.logger, h.cs.metrics, h.cs.privValidator, h.cs.msgInfoQueue, h.cs.blockExecutor)
	p.committedState = h.sd.state
	return p
}

func (h *witnessHarness) verdict() cstypes.WitnessVerdict {
	h.t.Helper()
	require.NotNil(h.t, h.sd.ProposalWitness)
	return h.sd.ProposalWitness.Verdict
}

// dropLastTx removes the envelope the test application added.
func dropLastTx(b *types.Block) {
	b.Data = types.Data{Txs: b.Txs[:len(b.Txs)-1]}
	b.DataHash = b.Data.Hash()
}

// sidecarOf returns the part set of the sidecar wd.
func sidecarOf(t *testing.T, wd types.WitnessData) *types.PartSet {
	t.Helper()
	parts, err := types.MakeWitnessPartSet(wd.Encode())
	require.NoError(t, err)
	return parts
}

// witnessesOf returns the sidecar entries of block's transactions, read from
// witnessParts.
func witnessesOf(t *testing.T, block *types.Block, witnessParts *types.PartSet) types.WitnessData {
	t.Helper()
	bz := make([]byte, 0, witnessParts.ByteSize())
	for i := 0; i < int(witnessParts.Total()); i++ {
		bz = append(bz, witnessParts.GetPart(i).Bytes...)
	}
	wd, err := types.DecodeWitnessData(bz, len(block.Txs))
	require.NoError(t, err)
	return wd
}

func TestWitnessPartMessageProto(t *testing.T) {
	parts := types.NewPartSetFromData(bytes.Repeat([]byte{7}, 100), types.BlockPartSizeBytes)
	msg := &WitnessPartMessage{Height: 5, Round: 2, Part: parts.GetPart(0)}
	require.Equal(t, legacyBytes(t, msg), legacyBytes(t, receiveFromWire(t, msg)))

	var buf bytes.Buffer
	record := TimedWALMessage{Time: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), Msg: msgInfo{Msg: msg, PeerID: "peer"}}
	require.NoError(t, NewWALEncoder(&buf).Encode(&record))
	decoded, err := NewWALDecoder(&buf).Decode()
	require.NoError(t, err)
	require.Equal(t, legacyBytes(t, msg), legacyBytes(t, decoded.Msg.(msgInfo).Msg))

	h, r, err := walMsgHeight(record.Msg)
	require.NoError(t, err)
	require.Equal(t, int64(5), h)
	require.Equal(t, int32(2), r)

	require.Error(t, (&WitnessPartMessage{Height: -1, Round: 0, Part: parts.GetPart(0)}).ValidateBasic())
	require.Error(t, (&WitnessPartMessage{Height: 1, Round: -1, Part: parts.GetPart(0)}).ValidateBasic())
}

// From CONSENSUS_VERSION_3 a node reads the witness fields of proposals and
// blocks, logs them, and recognizes witness parts.
func TestWitnessFieldsReadFromActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	require.NotNil(t, p.proposal.WitnessPartSetHeader)

	h.recv(receiveFromWire(t, &ProposalMessage{Proposal: p.proposal}))
	require.NotNil(t, h.sd.Proposal)
	require.Equal(t, p.proposal.WitnessPartSetHeader, h.sd.Proposal.WitnessPartSetHeader)
	require.Equal(t, legacyBytes(t, &ProposalMessage{Proposal: p.proposal}), walProposalBytes(t, h.wal))

	h.recvBlock(p.parts)
	require.NotNil(t, h.sd.ProposalBlock)
	require.Equal(t, p.block.WitnessPartSetHeader, h.sd.ProposalBlock.WitnessPartSetHeader)

	r := &Reactor{logger: log.NewNopLogger(), state: h.cs}
	require.NoError(t, h.sd.Save())
	err := r.handleMessage(ctx, &p2p.Envelope{
		ChannelID: p2p.ConsensusDataChannel,
		Message:   &tmcons.WitnessPart{Height: h.sd.Height, Part: *mustPartProto(t)},
	}, channelBundle{})
	require.NoError(t, err, "the message reaches the data channel handler")
}

// Rule 1: a proposal's witness part set header is checked against its bounds
// before anything is allocated, and only a proposal whose signature was
// verified starts collecting the sidecar.
func TestProposalWitnessHeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for name, header := range map[string]types.PartSetHeader{
		"zero total":   {Total: 0, Hash: bytes.Repeat([]byte{1}, 32)},
		"above limit":  {Total: 17, Hash: bytes.Repeat([]byte{1}, 32)},
		"short hash":   {Total: 1, Hash: bytes.Repeat([]byte{1}, 31)},
		"maximum part": {Total: ^uint32(0), Hash: bytes.Repeat([]byte{1}, 32)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			p := h.propose(nil, func(p *types.Proposal) { p.WitnessPartSetHeader = &header })
			err := h.proposaler().Set(h.ctx, p.proposal, time.Now(), &h.sd.RoundState)
			require.ErrorIs(t, err, ErrInvalidProposalWitnessHeader)
			require.True(t, isPeerFloodableError(err))
			require.Nil(t, h.sd.Proposal)
			require.Nil(t, h.sd.ProposalBlockParts)
			require.Nil(t, h.sd.ProposalWitness)
		})
	}

	t.Run("verified", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		require.NoError(t, h.proposaler().Set(h.ctx, p.proposal, time.Now(), &h.sd.RoundState))
		require.NotNil(t, h.sd.ProposalWitness)
		require.Equal(t, *p.proposal.WitnessPartSetHeader, h.sd.ProposalWitness.Header)
		require.False(t, h.sd.ProposalWitness.FromBlock)
		require.True(t, h.sd.ProposalWitness.Collecting())
	})

	t.Run("accepted on a commit without a signature", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		vals := h.sd.Validators.Copy()
		vals.HasPublicKeys = false
		h.sd.Validators = vals
		h.sd.Commit = &types.Commit{Height: p.proposal.Height, Round: p.proposal.Round, BlockID: p.proposal.BlockID}
		require.NoError(t, h.proposaler().Set(h.ctx, p.proposal, time.Now(), &h.sd.RoundState))
		require.NotNil(t, h.sd.Proposal)
		require.Nil(t, h.sd.ProposalWitness, "the commit does not cover the witness part set header")
	})
}

// Rule 3: a proposal and the block it names must agree on the witness part set
// header, whichever arrives last, and the sidecar follows the block.
func TestProposalAndBlockWitnessHeadersAgree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	other := &types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{0xcd}, 32)}

	t.Run("proposal first", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, func(p *types.Proposal) { p.WitnessPartSetHeader = other })
		h.recvProposal(p.proposal)
		require.Equal(t, *other, h.sd.ProposalWitness.Header)

		h.recvBlock(p.parts)
		require.Nil(t, h.sd.Proposal, "the proposal names another sidecar")
		require.NotNil(t, h.sd.ProposalBlock)
		require.Equal(t, *p.block.WitnessPartSetHeader, h.sd.ProposalWitness.Header)
		require.True(t, h.sd.ProposalWitness.FromBlock)
	})

	t.Run("block first", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, func(p *types.Proposal) { p.WitnessPartSetHeader = other })
		h.sd.ProposalBlockParts = types.NewPartSetFromHeader(p.proposal.BlockID.PartSetHeader)
		h.recvBlock(p.parts)
		require.NotNil(t, h.sd.ProposalBlock)
		err := h.proposaler().Set(h.ctx, p.proposal, time.Now(), &h.sd.RoundState)
		require.ErrorIs(t, err, ErrInvalidProposalBlockID)
		require.Nil(t, h.sd.Proposal)
		require.Equal(t, *p.block.WitnessPartSetHeader, h.sd.ProposalWitness.Header)
	})

	t.Run("block without a sidecar", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) {
			dropLastTx(b)
			b.WitnessPartSetHeader = nil
		}, func(p *types.Proposal) { p.WitnessPartSetHeader = other })
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Nil(t, h.sd.Proposal)
		require.Nil(t, h.sd.ProposalWitness)
	})
}

// Rule 4: a witness part is accepted only into a sidecar under way, with a
// valid positional proof; a part with a valid proof and the wrong length shows
// a non-canonical cut, which is no fault of its sender.
func TestWitnessPartReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("no sidecar under way", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		require.NoError(t, h.addWitnessPart(p.witnessParts.GetPart(0)))
		require.Nil(t, h.sd.ProposalWitness)
	})

	t.Run("invalid proof", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		h.recvProposal(p.proposal)
		part := *p.witnessParts.GetPart(0)
		part.Bytes = append([]byte{^part.Bytes[0]}, part.Bytes[1:]...)
		err := h.addWitnessPart(&part)
		require.ErrorIs(t, err, types.ErrInvalidWitnessPart)
		require.True(t, isPeerFloodableError(err))

		moved := *p.witnessParts.GetPart(0)
		moved.Index = 1
		require.ErrorIs(t, h.addWitnessPart(&moved), types.ErrInvalidWitnessPart)
		require.Zero(t, h.sd.ProposalWitness.Parts.Count())
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
	})

	// The header commits to two parts of 40,000 and 25,640 bytes: every proof
	// holds, and the first part already breaks the fixed cut.
	nonCanonical := func(t *testing.T, p proposal) *types.PartSet {
		t.Helper()
		sidecar := witnessesOf(t, p.block, p.witnessParts).Encode()
		cut := types.NewPartSetFromData(sidecar, 40000)
		require.Equal(t, uint32(2), cut.Total())
		return cut
	}

	t.Run("non-canonical cut named by the proposal", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		var cut *types.PartSet
		p = h.propose(nil, func(pr *types.Proposal) {
			cut = nonCanonical(t, p)
			header := cut.Header()
			pr.WitnessPartSetHeader = &header
		})
		h.recvProposal(p.proposal)
		received := &recordingCounter{}
		h.cs.metrics.WitnessGossipPartsReceived = received
		require.NoError(t, h.addWitnessPart(cut.GetPart(0)), "not the sender's fault")
		require.Zero(t, received.value, "a non-canonical cut counts under neither label")
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		require.Nil(t, h.sd.Proposal, "the proposal is invalid")
		require.NoError(t, h.addWitnessPart(cut.GetPart(1)), "no longer collected")
		require.False(t, h.sd.ProposalWitness.Collecting())
	})

	t.Run("non-canonical cut committed by the block", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		cut := nonCanonical(t, p)
		p = h.propose(func(b *types.Block) {
			header := cut.Header()
			b.WitnessPartSetHeader = &header
		}, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.True(t, h.sd.ProposalWitness.FromBlock)
		require.NoError(t, h.addWitnessPart(cut.GetPart(0)))
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		require.NotNil(t, h.sd.ProposalBlock)
	})
}

// Rule 5: the sidecar is validated once both it and the block are held,
// whichever arrives last.
func TestSidecarValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("sidecar first", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		h.recvProposal(p.proposal)
		h.recvWitness(p.witnessParts)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessValid, h.verdict())
	})

	t.Run("block first", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(nil, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessCollecting, h.verdict())
		h.recvWitness(p.witnessParts)
		require.Equal(t, cstypes.WitnessValid, h.verdict())
		require.True(t, h.sd.ProposalWitness.Parts.HasHeader(*p.block.WitnessPartSetHeader))
	})

	invalid := map[string]func(types.WitnessData) types.WitnessData{
		"an entry too many": func(wd types.WitnessData) types.WitnessData { return append(wd, []byte{1}) },
		"a witness of another hash": func(wd types.WitnessData) types.WitnessData {
			last := append([]byte{}, wd[len(wd)-1]...)
			last[0] ^= 1
			return append(wd[:len(wd)-1:len(wd)-1], last)
		},
	}
	for name, mutate := range invalid {
		t.Run(name, func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			p := h.propose(nil, nil)
			sidecar := sidecarOf(t, mutate(witnessesOf(t, p.block, p.witnessParts)))
			p = h.propose(func(b *types.Block) {
				header := sidecar.Header()
				b.WitnessPartSetHeader = &header
			}, nil)
			h.recvProposal(p.proposal)
			h.recvBlock(p.parts)
			h.recvWitness(sidecar)
			require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		})
	}

	t.Run("commitment without an envelope", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) {
			dropLastTx(b)
		}, nil)
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		require.Nil(t, h.sd.ProposalWitness.Parts, "nothing is collected for an invalid commitment")
	})

	t.Run("envelope without a commitment", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) {
			b.WitnessPartSetHeader = nil
		}, nil)
		require.Nil(t, p.block.WitnessPartSetHeader)
		require.True(t, types.IsEnvelope(p.block.Txs[len(p.block.Txs)-1]))
		h.recvProposal(p.proposal)
		h.recvBlock(p.parts)
		require.Equal(t, cstypes.WitnessInvalid, h.verdict())
		require.True(t, h.sd.ProposalWitness.FromBlock)
		require.True(t, h.sd.ProposalWitness.Header.IsZero())
		require.Nil(t, h.sd.ProposalWitness.Parts, "nothing is collected for an invalid commitment")
		require.ErrorIs(t, h.sd.ProposalWitness.Fault, types.ErrInvalidWitnessCommitment)
		require.False(t, h.sd.ProposalWitness.Collecting())
		require.False(t, sidecarReady(&h.sd.RoundState))
		require.False(t, h.sd.isProposalComplete())
		_, err := blockWitnesses(&h.sd.RoundState)
		require.ErrorIs(t, err, errSidecarInvalid)
		require.ErrorIs(t, err, types.ErrInvalidWitnessCommitment)
		require.ErrorIs(t, h.sd.isValidForPrevote(), errSidecarInvalid)
		require.ErrorIs(t, h.cs.blockExecutor.ensureProcess(h.ctx, &h.sd.RoundState, h.round), errSidecarInvalid)
		require.Empty(t, h.app.requests())
		h.sd.updateValidBlock()
		h.sd.ValidBlockRecvTime = time.Now()
		require.False(t, h.proposaler().checkValidBlock(&h.sd.RoundState))
	})

	t.Run("envelope bytes without a commitment before activation", func(t *testing.T) {
		h := newWitnessHarness(ctx, t)
		p := h.propose(func(b *types.Block) {
			b.WitnessPartSetHeader = nil
		}, nil)
		require.Nil(t, p.block.WitnessPartSetHeader)
		require.True(t, types.IsEnvelope(p.block.Txs[len(p.block.Txs)-1]))
		h.sd.state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		h.sd.ProposalBlock = p.block
		h.sd.adoptBlockWitness()
		require.Nil(t, h.sd.ProposalWitness)
		require.True(t, sidecarReady(&h.sd.RoundState))
		_, err := blockWitnesses(&h.sd.RoundState)
		require.NoError(t, err)
	})
}

// A sidecar belongs to the block whose parts it was collected with, in every
// slot of the round state.
func TestBlockWitnessFollowsBlockParts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	h.recvWitness(p.witnessParts)
	held := h.sd.ProposalWitness
	require.Equal(t, cstypes.WitnessValid, held.Verdict)
	blockID := p.block.BlockID(p.parts)

	h.sd.updateValidBlock()
	h.sd.updateLockedBlock()
	require.Same(t, held, h.sd.ValidWitness)
	require.Same(t, held, h.sd.LockedWitness)

	h.sd.retargetTo(blockID, retargetOnPolka)
	require.Same(t, held, h.sd.ProposalWitness, "a retarget that keeps the parts keeps the sidecar")

	other := blockID
	other.PartSetHeader = types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{9}, 32)}
	h.sd.retargetTo(other, retargetOnPolka)
	require.Nil(t, h.sd.ProposalWitness, "a retarget that replaces the parts drops the sidecar")

	h.sd.replaceProposalBlockOnLockedBlock(blockID)
	require.Same(t, held, h.sd.ProposalWitness)
}

// The write-ahead log keeps the witness parts a node received, and replaying
// it restores the sidecar.
func TestWALReplayRestoresWitnessParts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newWitnessHarness(ctx, t)
	p := h.propose(nil, nil)
	h.recvProposal(p.proposal)
	h.recvBlock(p.parts)
	h.recvWitness(p.witnessParts)
	require.Equal(t, cstypes.WitnessValid, h.verdict())

	var buf bytes.Buffer
	enc := NewWALEncoder(&buf)
	walTime := time.Now()
	h.wal.mtx.Lock()
	witnessRecords := 0
	for _, record := range h.wal.msgs {
		if mi, ok := record.(msgInfo); ok {
			if _, ok := mi.Msg.(*WitnessPartMessage); ok {
				witnessRecords++
			}
		}
		require.NoError(t, enc.Encode(&TimedWALMessage{Time: walTime, Msg: record}))
	}
	h.wal.mtx.Unlock()
	require.Equal(t, int(p.witnessParts.Total()), witnessRecords)

	app, err := kvstore.NewMemoryApp(kvstore.WithPrepareTxsFunc(prepareWithEnvelope(testWitnessSize)),
		kvstore.WithDuplicateRequestDetection(false))
	require.NoError(t, err)
	config, err := ResetConfig(t, "consensus_replay_witness_test")
	require.NoError(t, err)
	replay := newStateWithConfigAndBlockStore(ctx, t, consensusLogger(t), config, h.genesis,
		h.cs.privValidator.PrivValidator, app, h.cs.blockStore)
	replay.config.DontAutoPropose = true
	replay.emitter.Emit(setReplayModeEventName, true)
	rctx := dash.ContextWithProTxHash(ctx, replay.privValidator.ProTxHash)
	start := replay.GetStateData()
	require.NoError(t, replay.ctrl.Dispatch(rctx, &EnterNewRoundEvent{Height: start.Height, Round: h.round}, &start))
	start.Step = cstypes.RoundStepPrevote
	require.NoError(t, start.Save())

	dec := NewWALDecoder(&buf)
	for {
		msg, err := dec.Decode()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		require.NoError(t, replay.readReplayMessage(rctx, msg, nil))
	}
	got := replay.GetStateData()
	require.NotNil(t, got.ProposalWitness)
	require.Equal(t, cstypes.WitnessValid, got.ProposalWitness.Verdict)
	require.True(t, got.ProposalWitness.Parts.HasHeader(*p.block.WitnessPartSetHeader))
}

// From CONSENSUS_VERSION_3 a block whose field 6 does not decode as a witness
// part set header does not decode.
func TestMalformedWitnessFieldRefusedFromActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for name, field := range malformedWitnessFields {
		t.Run(name, func(t *testing.T) {
			h := newWitnessHarness(ctx, t)
			p := h.propose(nil, nil)
			parts := withRawField(t, p.block, field)
			p.proposal.BlockID = p.block.BlockID(parts)
			signProposalAs(ctx, t, h.cs, h.vs2, p.proposal)
			h.recvProposal(p.proposal)
			require.NotNil(t, h.sd.Proposal)

			h.recvBlock(parts)
			require.True(t, h.sd.ProposalBlockParts.IsComplete())
			require.Nil(t, h.sd.ProposalBlock)
		})
	}
}
