package blocksync

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/eventbus"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	clientmocks "github.com/dashpay/tenderdash/internal/p2p/client/mocks"
	p2pmocks "github.com/dashpay/tenderdash/internal/p2p/mocks"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	statefactory "github.com/dashpay/tenderdash/internal/state/test/factory"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/promise"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	"github.com/dashpay/tenderdash/types"
)

// withWitnessField returns the canonical bytes of block with a witness part set
// header set, as a proposer may commit them before activation: earlier
// releases skip the field.
func withWitnessField(t *testing.T, block *types.Block) []byte {
	t.Helper()
	block.WitnessPartSetHeader = &types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{7}, 32)}
	defer func() { block.WitnessPartSetHeader = nil }()
	return blockBytes(t, block)
}

// processProposalRecorder records the ProcessProposal requests it accepts.
type processProposalRecorder struct {
	abci.BaseApplication
	mtx      sync.Mutex
	requests []*abci.RequestProcessProposal
}

func (app *processProposalRecorder) ProcessProposal(
	ctx context.Context,
	req *abci.RequestProcessProposal,
) (*abci.ResponseProcessProposal, error) {
	app.mtx.Lock()
	app.requests = append(app.requests, req)
	app.mtx.Unlock()
	return app.BaseApplication.ProcessProposal(ctx, req)
}

// newRealApplier returns an applier at the genesis state of genDoc, backed by a
// real block store, state store and executor, and the application app. adjust
// changes the genesis state first.
func newRealApplier(
	ctx context.Context,
	t *testing.T,
	genDoc *types.GenesisDoc,
	app abci.Application,
	adjust ...func(*sm.State),
) (*blockApplier, *store.BlockStore) {
	t.Helper()
	logger := log.NewNopLogger()
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	for _, fn := range adjust {
		fn(&state)
	}
	stateStore := sm.NewStore(dbm.NewMemDB())
	require.NoError(t, stateStore.Save(state))
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
	mp := &mpmocks.Mempool{}
	mp.On("Lock").Return()
	mp.On("Unlock").Return()
	mp.On("FlushAppConn", mock.Anything).Return(nil)
	mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	blockExec := sm.NewBlockExecutor(stateStore, proxyApp, mp, sm.EmptyEvidencePool{}, blockStore, eventBus)
	return newBlockApplier(blockExec, blockStore, applierWithState(state)), blockStore
}

// Before activation a block whose committed bytes carry a witness part set
// header is applied as earlier releases apply it: the same block ID and hash,
// the bytes stored as served, no witness fields sent to the application and no
// witness keys stored.
func TestApplyBlockCarryingWitnessFieldBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	app := &processProposalRecorder{}
	applier, blockStore := newRealApplier(ctx, t, genDoc, app)
	require.False(t, applier.State().ConsensusParams.Version.SegregatedWitnessEnabled())

	block, blockID, _, seenCommit := makeNextBlockWithBytes(ctx, t, applier.State(), privVals[0], 1,
		types.NewCommit(0, 0, types.BlockID{}, nil, nil), withWitnessField)
	served := withWitnessField(t, block)

	require.NoError(t, applier.ApplyBytes(ctx, served, seenCommit, nil))

	require.Equal(t, int64(1), blockStore.Height())
	require.Equal(t, served, loadBlockBytes(blockStore, 1), "stored bytes")
	meta := blockStore.LoadBlockMeta(1)
	require.True(t, blockID.Equals(meta.BlockID), "block ID")
	require.Equal(t, block.Hash(), meta.Header.Hash(), "block hash")
	require.Equal(t, types.WitnessStatusNone, blockStore.LoadWitnessStatus(1))
	witnessBase, ok := blockStore.WitnessBase()
	require.True(t, ok)
	require.Equal(t, int64(1), witnessBase, "a pre-activation block is no witness gap")

	require.Len(t, app.requests, 1)
	req := app.requests[0]
	require.Empty(t, req.Witnesses)
	require.False(t, req.WitnessesOmitted)
	require.Nil(t, req.WitnessPartSetHeader)
}

// A block response whose block bytes carry a witness part set header is
// accepted with its bytes kept as served, as earlier releases accept it.
func TestBlockResponseCarryingWitnessFieldKeepsItsBytes(t *testing.T) {
	ctx := context.Background()
	valSet, privVals := factory.MockValidatorSet()
	state := fakeInitialState(valSet)
	blocks := statefactory.MakeBlocks(ctx, t, 2, &state, privVals, 1)
	served := withWitnessField(t, blocks[0])

	resp, err := BlockResponseFromProto(&bcproto.BlockResponse{
		Block:  served,
		Commit: blocks[1].LastCommit.ToProto(),
	}, "peer")
	require.NoError(t, err)
	require.Equal(t, served, resp.BlockBytes)
	require.Equal(t, blocks[0].Height, resp.Height)
}

// legacyStatusResponse returns the encoding of a StatusResponse in releases
// without segregated witness: height and base only.
func legacyStatusResponse(height, base int64) []byte {
	var bz []byte
	if height != 0 {
		bz = binary.AppendUvarint(append(bz, 1<<3), uint64(height))
	}
	if base != 0 {
		bz = binary.AppendUvarint(append(bz, 2<<3), uint64(base))
	}
	return bz
}

// sentMessages returns a client whose block sync channel records the messages
// sent through it.
func sentMessages(t *testing.T) (*client.Client, func() []proto.Message) {
	t.Helper()
	var (
		mtx  sync.Mutex
		sent []proto.Message
	)
	channel := p2pmocks.NewChannel(t)
	channel.On("Send", mock.Anything, mock.Anything).Maybe().Run(func(args mock.Arguments) {
		envelope := args.Get(1).(p2p.Envelope)
		mtx.Lock()
		sent = append(sent, envelope.Message)
		mtx.Unlock()
		envelope.NotifyDelivery()
	}).Return(nil)
	p2pClient := client.New(p2p.ChannelDescriptors(config.TestConfig()),
		func(context.Context, *p2p.ChannelDescriptor) (p2p.Channel, error) { return channel, nil })
	return p2pClient, func() []proto.Message {
		mtx.Lock()
		defer mtx.Unlock()
		return append([]proto.Message(nil), sent...)
	}
}

// Before activation the status a node sends, to a new peer and in answer to a
// status request, has the bytes earlier releases send.
func TestStatusResponseBytesBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blockStore := mocks.NewBlockStore(t)
	blockStore.On("Height").Return(int64(1001))
	blockStore.On("Base").Return(int64(1000))
	p2pClient, sent := sentMessages(t)
	handler := newBlockP2PMessageHandler(ctx, log.NewNopLogger(), blockStore, newMockPeerAdder(t))
	t.Cleanup(handler.stop)
	reactor := &Reactor{logger: log.NewNopLogger(), store: blockStore}

	reactor.processPeerUpdate(ctx, p2p.PeerUpdate{NodeID: "peer", Status: p2p.PeerStatusUp, ConnID: 1},
		p2pClient, handler)
	require.NoError(t, handler.Handle(ctx, p2pClient, &p2p.Envelope{
		Attributes: map[string]string{client.RequestIDAttribute: "request"},
		From:       "peer",
		ConnID:     1,
		Message:    &bcproto.StatusRequest{},
		ChannelID:  p2p.BlockSyncChannel,
	}))

	messages := sent()
	require.Len(t, messages, 2)
	for _, msg := range messages {
		bz, err := proto.Marshal(msg)
		require.NoError(t, err)
		require.Equal(t, legacyStatusResponse(1001, 1000), bz)
	}
}

// Before activation block sync sends no witness request, also for blocks whose
// committed bytes carry a witness part set header: the strict client mock
// fails on any call but GetBlock.
func TestSyncBeforeActivationRequestsBlocksOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	source, _ := newRealApplier(ctx, t, genDoc, &abci.BaseApplication{})
	const blocks = 3
	responses := make([]*bcproto.BlockResponse, 0, blocks)
	commit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for height := int64(1); height <= blocks; height++ {
		block, _, _, seenCommit := makeNextBlockWithBytes(ctx, t, source.State(), privVals[0], height, commit,
			withWitnessField)
		served := withWitnessField(t, block)
		require.NoError(t, source.ApplyBytes(ctx, served, seenCommit, nil))
		responses = append(responses, &bcproto.BlockResponse{Block: served, Commit: seenCommit.ToProto()})
		commit = seenCommit
	}

	app := &processProposalRecorder{}
	applier, blockStore := newRealApplier(ctx, t, genDoc, app)
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("GetBlock", mock.Anything, mock.Anything, mock.Anything).Maybe().
		Return(func(_ context.Context, height int64, _ types.NodeID) *promise.Promise[*bcproto.BlockResponse] {
			return promise.New(func(resolve func(*bcproto.BlockResponse), _ func(error)) {
				resolve(responses[height-1])
			})
		}, nil)
	sync := NewSynchronizer(1, blockClient, applier)
	require.NoError(t, sync.Start(ctx))
	t.Cleanup(func() { sync.Stop(); sync.Wait() })
	sync.AddPeer(newPeerData("peer", 1, blocks))

	require.Eventually(t, func() bool { return blockStore.Height() == blocks }, 5*time.Second, 10*time.Millisecond)
	app.mtx.Lock()
	defer app.mtx.Unlock()
	for _, req := range app.requests {
		require.Empty(t, req.Witnesses)
		require.Nil(t, req.WitnessPartSetHeader)
	}
}

// The witness base is reported once CONSENSUS_VERSION_3 is in force at the
// latest stored height, and from then on.
func TestWitnessBaseReportedFromActivation(t *testing.T) {
	version := int32(2)
	blockStore := mocks.NewBlockStore(t)
	height := int64(10)
	blockStore.On("Height").Return(func() int64 { return height })
	blockStore.On("WitnessBase").Return(int64(4), true)
	lookups := 0
	report := &witnessBaseReport{store: blockStore, params: func(h int64) (types.ConsensusParams, error) {
		lookups++
		require.Equal(t, height, h)
		params := *types.DefaultConsensusParams()
		params.Version.ConsensusVersion = version
		return params, nil
	}}

	require.Zero(t, report.base())
	require.Zero(t, report.base())
	require.Equal(t, 1, lookups, "the version is looked up once per height")

	version, height = 3, 11
	require.Equal(t, int64(4), report.base())
	version, height = 2, 12
	require.Equal(t, int64(4), report.base(), "the version never goes down")
	require.Equal(t, 2, lookups)
}

// A store that holds no full block reports no witness base.
func TestWitnessBaseNotReportedWithoutFullBlock(t *testing.T) {
	blockStore := mocks.NewBlockStore(t)
	blockStore.On("Height").Return(int64(10))
	blockStore.On("WitnessBase").Return(int64(0), false)
	report := &witnessBaseReport{store: blockStore, params: func(int64) (types.ConsensusParams, error) {
		params := *types.DefaultConsensusParams()
		params.Version.ConsensusVersion = 3
		return params, nil
	}}
	require.Zero(t, report.base())
}

// malformedWitnessFields are encodings of block field 6 that do not decode as
// a witness part set header.
var malformedWitnessFields = map[string][]byte{
	"varint":           {0x30, 0x01},
	"nested wire type": {0x32, 0x02, 0x0a, 0x00},
}

// withRawField returns a blockBytesFunc that appends field to a block's bytes.
func withRawField(field []byte) blockBytesFunc {
	return func(t *testing.T, block *types.Block) []byte {
		return append(blockBytes(t, block), field...)
	}
}

// Before activation a block whose committed field 6 does not decode as a
// witness part set header is received and applied as earlier releases receive
// and apply it: they skip the field unparsed.
func TestMalformedWitnessFieldIgnoredBeforeActivation(t *testing.T) {
	for name, field := range malformedWitnessFields {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
			app := &processProposalRecorder{}
			applier, blockStore := newRealApplier(ctx, t, genDoc, app)
			block, blockID, _, seenCommit := makeNextBlockWithBytes(ctx, t, applier.State(), privVals[0], 1,
				types.NewCommit(0, 0, types.BlockID{}, nil, nil), withRawField(field))
			served := withRawField(field)(t, block)

			resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: served, Commit: seenCommit.ToProto()}, "peer")
			require.NoError(t, err)
			require.Equal(t, served, resp.BlockBytes)
			require.Nil(t, resp.WitnessHeader)

			require.NoError(t, applier.ApplyBytes(ctx, served, seenCommit, nil))
			require.Equal(t, served, loadBlockBytes(blockStore, 1), "stored bytes")
			require.True(t, blockID.Equals(blockStore.LoadBlockMeta(1).BlockID), "block ID")
			require.Len(t, app.requests, 1)
			require.Nil(t, app.requests[0].WitnessPartSetHeader)
		})
	}
}
