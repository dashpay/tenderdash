package consensus

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/internal/p2p"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const (
	envelopeTagWitnessPart       = 34
	envelopeTagWitnessRequest    = 35
	envelopeTagWitnessResponse   = 36
	envelopeTagNoWitnessResponse = 37
)

// envelopeWireFieldTag wraps msg in a p2pproto.Envelope, marshals it, and
// returns the top-level protobuf field number on the wire.
func envelopeWireFieldTag(msg proto.Message) (uint64, error) {
	var env p2pproto.Envelope
	if err := env.Wrap(msg); err != nil {
		return 0, err
	}
	bz, err := env.Marshal()
	if err != nil {
		return 0, err
	}
	tag, n := binary.Uvarint(bz)
	if n <= 0 {
		return 0, errors.New("envelope must start with a valid protobuf varint tag")
	}
	return tag >> 3, nil
}

// mockActivatingConsensusParamsUpdate returns a complete CONSENSUS_VERSION_3
// activating parameter update round-tripped through protobuf encoding.
func mockActivatingConsensusParamsUpdate(t *testing.T, base types.ConsensusParams) tmproto.ConsensusParams {
	t.Helper()
	// MOCK: TODO(PL-8): replace with the golden bytes of Drive's activating update from PL-8 (plan: segwit-plan-team/plan.md PL-8); until then this test uses mock bytes generated here
	t.Log("using mock activating consensus-params update bytes (TODO(PL-8))")
	full := base
	full.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	if full.Validator.VotingPowerThreshold == nil {
		zero := uint64(0)
		full.Validator.VotingPowerThreshold = &zero
	}
	full.Block.MaxWitnessBytes = 1 << 20
	full.Block.WitnessRetention = 10
	full.Timeout.ProposerHeartbeat = 2 * time.Second
	full.Timeout.ProposerSilence = 9 * time.Second

	raw := full.ToProto()
	bz, err := raw.Marshal()
	require.NoError(t, err, "marshal mock activating update")
	var decoded tmproto.ConsensusParams
	require.NoError(t, decoded.Unmarshal(bz), "unmarshal mock activating update")
	return decoded
}

type recordedWireTag struct {
	nodeID       types.NodeID
	senderHeight int64
	partHeight   int64
	tag          uint64
}

type wireTagRecorder struct {
	mu      sync.Mutex
	err     error
	states  map[types.NodeID]*State
	records []recordedWireTag
}

func (r *wireTagRecorder) record(nodeID types.NodeID, msg proto.Message) {
	tag, err := envelopeWireFieldTag(msg)
	if err != nil {
		r.mu.Lock()
		if r.err == nil {
			r.err = fmt.Errorf("recording %T from node %s: %w", msg, nodeID, err)
		}
		r.mu.Unlock()
		return
	}
	if tag < envelopeTagWitnessPart || tag > envelopeTagNoWitnessResponse {
		return
	}
	rec := recordedWireTag{nodeID: nodeID, tag: tag}
	r.mu.Lock()
	cs := r.states[nodeID]
	r.mu.Unlock()
	if cs != nil {
		rec.senderHeight = cs.GetStateData().Height
	}
	if part, ok := msg.(*tmcons.WitnessPart); ok {
		rec.partHeight = part.Height
	}
	r.mu.Lock()
	r.records = append(r.records, rec)
	r.mu.Unlock()
}

func (r *wireTagRecorder) snapshot() ([]recordedWireTag, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedWireTag, len(r.records))
	copy(out, r.records)
	return out, r.err
}

type wireTagRecordingChannel struct {
	p2p.Channel
	nodeID   types.NodeID
	recorder *wireTagRecorder
}

func (ch *wireTagRecordingChannel) Send(ctx context.Context, envelope p2p.Envelope) error {
	ch.recorder.record(ch.nodeID, envelope.Message)
	return ch.Channel.Send(ctx, envelope)
}

// TestEnvelopeWitnessWireTags verifies the exact protobuf field numbers
// (34-37) for witness messages on the P2P Envelope wire format.
func TestEnvelopeWitnessWireTags(t *testing.T) {
	for want, msg := range map[uint64]proto.Message{
		envelopeTagWitnessPart:       &tmcons.WitnessPart{Height: 1},
		envelopeTagWitnessRequest:    &bcproto.WitnessRequest{Height: 1},
		envelopeTagWitnessResponse:   &bcproto.WitnessResponse{Height: 1},
		envelopeTagNoWitnessResponse: &bcproto.NoWitnessResponse{Height: 1},
	} {
		tag, err := envelopeWireFieldTag(msg)
		require.NoError(t, err)
		require.Equal(t, want, tag, "%T", msg)
	}
}

func TestWireTagRecorderReportsErrors(t *testing.T) {
	var recorder wireTagRecorder
	recorder.record("peer", &tmproto.ConsensusParams{})
	_, err := recorder.snapshot()
	require.Error(t, err)
}

// TestNoWitnessEnvelopeTagsBeforeActivation runs a 4-node network starting at
// CONSENSUS_VERSION_2, activates CONSENSUS_VERSION_3 at height 3 via a complete
// parameter update returned at height 2, and asserts that no P2P Envelope with
// tags 34-37 is sent before activation while tag 34 (WitnessPart) is sent once
// version 3 blocks with sidecars begin at height 3.
func TestNoWitnessEnvelopeTagsBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const (
		nodes            = 4
		activationHeight = int64(3) // update returned at height 2 takes effect at height 3
		finalHeight      = int64(4)
	)

	v2Params := factory.ConsensusParams(func(cp *types.ConsensusParams) {
		cp.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		cp.Block.MaxWitnessBytes = 0
		cp.Block.WitnessRetention = 0
		cp.Timeout.Propose = 3 * time.Second
		cp.Timeout.Vote = 1 * time.Second
	})
	activatingUpdate := mockActivatingConsensusParamsUpdate(t, *v2Params)

	genDoc, privVals := factory.RandGenesisDoc(nodes, v2Params)
	logger := consensusLogger(t)
	envelopePrepare := prepareWithEnvelope(testWitnessSize)
	prepareFn := func(req abci.RequestPrepareProposal) ([]*abci.TxRecord, error) {
		if req.Height >= activationHeight {
			return envelopePrepare(req)
		}
		records := make([]*abci.TxRecord, 0, len(req.Txs))
		for _, tx := range req.Txs {
			records = append(records, &abci.TxRecord{Action: abci.TxRecord_UNMODIFIED, Tx: tx})
		}
		return records, nil
	}

	states := make([]*State, nodes)
	for i := range states {
		state, err := sm.MakeGenesisState(genDoc)
		require.NoError(t, err)
		cfg, err := ResetConfig(t, fmt.Sprintf("consensus_v3_wire_tags_%d", i))
		require.NoError(t, err)
		ensureDir(t, filepath.Dir(cfg.Consensus.WalFile()), 0700)
		app, err := kvstore.NewMemoryApp(
			kvstore.WithLogger(logger),
			kvstore.WithPrepareTxsFunc(prepareFn),
			kvstore.WithDuplicateRequestDetection(false),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = app.Close() })
		app.AddConsensusParamsUpdate(activatingUpdate, activationHeight-1)
		vals := types.TM2PB.ValidatorUpdates(state.Validators)
		_, err = app.InitChain(ctx, &abci.RequestInitChain{ValidatorSet: &vals})
		require.NoError(t, err)
		proTxHash, err := privVals[i].GetProTxHash(ctx)
		require.NoError(t, err)
		states[i] = newStateWithConfigAndBlockStore(
			dash.ContextWithProTxHash(ctx, proTxHash), t,
			logger.With("validator", i), cfg, state, privVals[i], app,
			store.NewBlockStore(dbm.NewMemDB()),
			WithTimeoutTicker(newTickerFunc()()),
		)
	}

	recorder := &wireTagRecorder{states: make(map[types.NodeID]*State, nodes)}
	rts := setupWithChannels(ctx, t, nodes, states, 100,
		func(nodeID types.NodeID, _ p2p.ChannelID, ch p2p.Channel) p2p.Channel {
			return &wireTagRecordingChannel{Channel: ch, nodeID: nodeID, recorder: recorder}
		})
	recorder.mu.Lock()
	for nodeID, st := range rts.states {
		recorder.states[nodeID] = st
	}
	recorder.mu.Unlock()
	rts.switchToConsensus(ctx)

	for height := int64(1); height <= finalHeight; height++ {
		var hash []byte
		for _, sub := range rts.subs {
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			if height < activationHeight {
				require.Nil(t, block.WitnessPartSetHeader, "height %d below activation must have no sidecar", height)
			} else {
				require.NotNil(t, block.WitnessPartSetHeader, "height %d at/after activation must have a sidecar", height)
			}
			if hash == nil {
				hash = block.Hash()
			}
			require.Equal(t, hash, []byte(block.Hash()), "block hash mismatch at height %d", height)
		}
	}

	records, err := recorder.snapshot()
	require.NoError(t, err)
	require.NotEmpty(t, records, "Envelope tag 34 (WitnessPart) must be sent once version 3 sidecars activate")
	for _, rec := range records {
		require.GreaterOrEqual(t, rec.senderHeight, activationHeight,
			"witness Envelope tag %d sent at height %d before activation height %d",
			rec.tag, rec.senderHeight, activationHeight)
		require.Equal(t, uint64(envelopeTagWitnessPart), rec.tag)
		require.GreaterOrEqual(t, rec.partHeight, activationHeight, "node %s sent a pre-activation part", rec.nodeID)
	}
}

// TestMixedVersionUpdateRejected verifies against the production
// types.MaxConsensusVersion limit that a consensus parameter update to an
// unsupported version (MaxConsensusVersion + 1) is refused in InitChain,
// PrepareProposal, and ProcessProposal so a node stops instead of forking.
func TestMixedVersionUpdateRejected(t *testing.T) {
	ctx := t.Context()
	unsupportedVersion := types.MaxConsensusVersion + 1
	unsupportedUpdate := tmproto.ConsensusParams{
		Version: &tmproto.VersionParams{
			ConsensusVersion: tmproto.VersionParams_ConsensusVersion(unsupportedVersion),
		},
	}
	wantErr := fmt.Sprintf("unknown consensus version %d", unsupportedVersion)

	t.Run("InitChain refuses unsupported version", func(t *testing.T) {
		vset, _ := factory.MockValidatorSet()
		threshold := vset.VotingPowerThreshold
		params := *types.DefaultConsensusParams()
		version3Params(&params)
		params.Validator.VotingPowerThreshold = &threshold
		st, err := initChainState(t, params, &unsupportedUpdate)
		require.ErrorContains(t, err, wantErr)
		require.True(t, st.IsEmpty(), "a refused InitChain response stores no state")
	})

	t.Run("PrepareProposal and ProcessProposal refuse unsupported version", func(t *testing.T) {
		params := factory.ConsensusParams(version3Params)
		genDoc, _ := factory.RandGenesisDoc(1, params)
		genesis, err := sm.MakeGenesisState(genDoc)
		require.NoError(t, err)

		withUnsupported := func(app *kvstore.Application) error {
			app.AddConsensusParamsUpdate(unsupportedUpdate, 1)
			return nil
		}

		// Proposer refuses to create a proposal whose update raises consensus
		// version above MaxConsensusVersion.
		proposer := newChainNode(t, genesis, withUnsupported)
		proTxHash := proposer.state.GetProposerFromState(1, 0).ProTxHash
		lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
		_, _, _, err = proposer.exec.CreateProposalBlock(ctx, 1, 0, proposer.state, lastCommit, proTxHash, kvstore.ProtocolVersion)
		require.ErrorContains(t, err, wantErr)

		// Validator refuses to accept a proposal whose ProcessProposal returns
		// an update raising consensus version above MaxConsensusVersion.
		cleanProposer := newChainNode(t, genesis)
		block, witnessParts, _, err := cleanProposer.exec.CreateProposalBlock(ctx, 1, 0, cleanProposer.state, lastCommit, proTxHash, kvstore.ProtocolVersion)
		require.NoError(t, err)

		validator := newChainNode(t, genesis, withUnsupported)
		_, err = validator.exec.ProcessProposal(ctx, block, sm.BlockWitnesses{Parts: witnessParts}, 0, validator.state, true, types.VerifiedCommit{})
		require.ErrorIs(t, err, sm.ErrMalformedResponse)
		require.ErrorContains(t, err, wantErr)
		require.Equal(t, int64(0), validator.state.LastBlockHeight, "validator must not advance height on unsupported version update")
	})
}
