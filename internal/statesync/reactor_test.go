package statesync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/fortytw2/leaktest"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	abci "github.com/dashpay/tenderdash/abci/types"
	abcimocks "github.com/dashpay/tenderdash/abci/types/mocks"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	dashcore "github.com/dashpay/tenderdash/dash/core"

	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/evidence"
	mpmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	smmocks "github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/statesync/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	"github.com/dashpay/tenderdash/light/provider"
	ssproto "github.com/dashpay/tenderdash/proto/tendermint/statesync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	rpcserver "github.com/dashpay/tenderdash/rpc/jsonrpc/server"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

const (
	chainID        = "test-chain"
	llmqType       = btcjson.LLMQType_5_60
	testAppVersion = 9
)

var (
	m = PrometheusMetrics(config.TestConfig().Instrumentation.Namespace)
)

type reactorTestSuite struct {
	reactor *Reactor
	syncer  *syncer

	conn          *clientmocks.Client
	stateProvider *mocks.StateProvider

	snapshotChannel   p2p.Channel
	snapshotInCh      chan p2p.Envelope
	snapshotOutCh     chan p2p.Envelope
	snapshotPeerErrCh chan p2p.PeerError

	chunkChannel   p2p.Channel
	chunkInCh      chan p2p.Envelope
	chunkOutCh     chan p2p.Envelope
	chunkPeerErrCh chan p2p.PeerError

	blockChannel   p2p.Channel
	blockInCh      chan p2p.Envelope
	blockOutCh     chan p2p.Envelope
	blockPeerErrCh chan p2p.PeerError

	paramsChannel   p2p.Channel
	paramsInCh      chan p2p.Envelope
	paramsOutCh     chan p2p.Envelope
	paramsPeerErrCh chan p2p.PeerError

	peerUpdateCh chan p2p.PeerUpdate
	peerUpdates  *p2p.PeerUpdates

	stateStore *smmocks.Store
	blockStore *store.BlockStore

	dashcoreClient dashcore.Client
	privVal        *types.MockPV
}

func setup(
	ctx context.Context,
	t *testing.T,
	conn *clientmocks.Client,
	stateProvider *mocks.StateProvider,
	csState ConsensusStateProvider,
	chBuf uint,
) *reactorTestSuite {
	t.Helper()

	if conn == nil {
		conn = clientmocks.NewClient(t)
	}

	rts := &reactorTestSuite{
		snapshotInCh:      make(chan p2p.Envelope, chBuf),
		snapshotOutCh:     make(chan p2p.Envelope, chBuf),
		snapshotPeerErrCh: make(chan p2p.PeerError, chBuf),
		chunkInCh:         make(chan p2p.Envelope, chBuf),
		chunkOutCh:        make(chan p2p.Envelope, chBuf),
		chunkPeerErrCh:    make(chan p2p.PeerError, chBuf),
		blockInCh:         make(chan p2p.Envelope, chBuf),
		blockOutCh:        make(chan p2p.Envelope, chBuf),
		blockPeerErrCh:    make(chan p2p.PeerError, chBuf),
		paramsInCh:        make(chan p2p.Envelope, chBuf),
		paramsOutCh:       make(chan p2p.Envelope, chBuf),
		paramsPeerErrCh:   make(chan p2p.PeerError, chBuf),
		conn:              conn,
		stateProvider:     stateProvider,
	}

	rts.peerUpdateCh = make(chan p2p.PeerUpdate, chBuf)
	rts.peerUpdates = p2p.NewPeerUpdates(rts.peerUpdateCh, int(chBuf), "statesync")

	rts.snapshotChannel = p2p.NewChannel(
		SnapshotChannel,
		"snapshot",
		rts.snapshotInCh,
		rts.snapshotOutCh,
		rts.snapshotPeerErrCh,
	)

	rts.chunkChannel = p2p.NewChannel(
		ChunkChannel,
		"chunk",
		rts.chunkInCh,
		rts.chunkOutCh,
		rts.chunkPeerErrCh,
	)

	rts.blockChannel = p2p.NewChannel(
		LightBlockChannel,
		"lightblock",
		rts.blockInCh,
		rts.blockOutCh,
		rts.blockPeerErrCh,
	)

	rts.paramsChannel = p2p.NewChannel(
		ParamsChannel,
		"params",
		rts.paramsInCh,
		rts.paramsOutCh,
		rts.paramsPeerErrCh,
	)

	rts.stateStore = smmocks.NewStore(t)
	rts.stateStore.
		On("Load").
		Maybe().
		Return(sm.State{Validators: types.NewEmptyValidatorSet(), ConsensusParams: *types.DefaultConsensusParams()}, nil)
	rts.blockStore = store.NewBlockStore(dbm.NewMemDB())

	cfg := config.DefaultStateSyncConfig()

	rts.privVal = types.NewMockPV()
	rts.dashcoreClient = dashcore.NewMockClient(chainID, llmqType, rts.privVal, false)

	chCreator := func(_ctx context.Context, desc *p2p.ChannelDescriptor) (p2p.Channel, error) {
		switch desc.ID {
		case SnapshotChannel:
			return rts.snapshotChannel, nil
		case ChunkChannel:
			return rts.chunkChannel, nil
		case LightBlockChannel:
			return rts.blockChannel, nil
		case ParamsChannel:
			return rts.paramsChannel, nil
		default:
			return nil, fmt.Errorf("invalid channel; %v", desc.ID)
		}
	}

	logger := log.NewTestingLogger(t)

	rts.reactor = NewReactor(
		factory.DefaultTestChainID,
		1,
		*cfg,
		logger.With("component", "reactor"),
		conn,
		chCreator,
		func(context.Context, string) *p2p.PeerUpdates { return rts.peerUpdates },
		rts.stateStore,
		rts.blockStore,
		"",
		m,
		nil,   // eventbus can be nil
		nil,   // post-sync-hook
		false, // run Sync during Start()
		rts.dashcoreClient,
		csState,
	)

	rts.syncer = &syncer{
		logger:        logger,
		stateProvider: stateProvider,
		conn:          conn,
		snapshots:     newSnapshotPool(),
		snapshotCh:    rts.snapshotChannel,
		chunkCh:       rts.chunkChannel,
		tempDir:       t.TempDir(),
		fetchers:      cfg.Fetchers,
		retryTimeout:  cfg.ChunkRequestTimeout,
		metrics:       rts.reactor.metrics,
	}

	ctx, cancel := context.WithCancel(ctx)

	require.NoError(t, rts.reactor.Start(ctx))
	require.True(t, rts.reactor.IsRunning())

	t.Cleanup(cancel)
	t.Cleanup(rts.reactor.Wait)
	t.Cleanup(leaktest.Check(t))

	return rts
}

func TestReactor_Sync(t *testing.T) {
	for _, limits := range [][2]int64{{1000, 1000}, {0, 1000}, {1000, 0}} {
		t.Run(fmt.Sprintf("evidence_%d_to_%d", limits[0], limits[1]), func(t *testing.T) {
			testReactorSync(t, limits[0], limits[1])
		})
	}
}

func testReactorSync(t *testing.T, before, after int64) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const snapshotHeight = 7
	rts := setup(ctx, t, nil, nil, nil, 100)
	local := sm.State{
		Validators:      types.NewEmptyValidatorSet(),
		ConsensusParams: *types.DefaultConsensusParams(),
	}
	local.ConsensusParams.Evidence.MaxBytes = before
	rts.stateStore.On("Load").Unset()
	rts.stateStore.On("Load").Return(local, nil)
	pool := evidence.NewPool(
		log.NewNopLogger(),
		dbm.NewMemDB(),
		rts.stateStore,
		rts.blockStore,
		evidence.NopMetrics(),
		nil,
	)
	require.NoError(t, pool.Start(local))
	defer pool.Close()
	hookCalled := false
	rts.reactor.postSyncHook = func(ctx context.Context, restored sm.State) error {
		pool.Update(ctx, restored, nil)
		require.Equal(t, after, pool.State().ConsensusParams.Evidence.MaxBytes)
		require.Equal(t, restored.LastBlockHeight, pool.State().LastBlockHeight)
		hookCalled = true
		return nil
	}

	chain := buildLightBlockChain(ctx, t, 1, 10, time.Now(), rts.privVal)
	registerMockCoreQuorums(t, rts.dashcoreClient, chain)
	// app accepts any snapshot
	rts.conn.
		On("OfferSnapshot", ctx, mock.IsType(&abci.RequestOfferSnapshot{})).
		Return(&abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_ACCEPT}, nil)

	rts.conn.
		On("ApplySnapshotChunk", ctx, mock.IsType(&abci.RequestApplySnapshotChunk{})).
		Once().
		Return(&abci.ResponseApplySnapshotChunk{Result: abci.ResponseApplySnapshotChunk_COMPLETE_SNAPSHOT}, nil)

	// app query returns valid state app hash
	rts.conn.
		On("Info", mock.Anything, &proxy.RequestInfo).
		Return(&abci.ResponseInfo{
			AppVersion:       testAppVersion,
			LastBlockHeight:  snapshotHeight,
			LastBlockAppHash: chain[snapshotHeight+1].AppHash,
		}, nil)

	// store accepts state and validator sets
	rts.stateStore.
		On("Bootstrap", mock.AnythingOfType("state.State")).
		Return(nil)
	rts.stateStore.
		On("SaveValidatorSets",
			mock.AnythingOfType("int64"),
			mock.AnythingOfType("int64"),
			mock.AnythingOfType("*types.ValidatorSet")).
		Return(nil)

	closeCh := make(chan struct{})
	defer close(closeCh)

	appHash := []byte{1, 2, 3}

	go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, 0, 0)
	go graduallyAddPeers(ctx, t, rts.peerUpdateCh, closeCh, 1*time.Second)
	go handleSnapshotRequests(ctx, t, rts.snapshotOutCh, rts.snapshotInCh, closeCh, []snapshot{
		{
			Height:  uint64(snapshotHeight),
			Version: 1,
			Hash:    appHash,
		},
	})

	go handleChunkRequests(ctx, t, rts.chunkOutCh, rts.chunkInCh, closeCh, appHash, []byte("abc"))

	go handleConsensusParamsRequest(ctx, t, rts.paramsOutCh, rts.paramsInCh, closeCh, after)

	// update the config to use the p2p provider
	rts.reactor.cfg.UseP2P = true
	rts.reactor.cfg.DiscoveryTime = 1 * time.Second

	// Run state sync
	_, err := rts.reactor.Sync(ctx)
	require.NoError(t, err)
	require.True(t, hookCalled)

	// The sync metrics must survive the completed sync (the syncer is dropped
	// by syncComplete, but its final values are snapshotted first), so /status
	// keeps reporting them for the life of the process.
	require.Nil(t, rts.reactor.getSyncer())
	require.Equal(t, int64(1), rts.reactor.TotalSnapshots())
	require.Equal(t, int64(snapshotHeight), rts.reactor.SnapshotHeight())
	require.Equal(t, int64(1), rts.reactor.SnapshotChunksCount())
	require.Greater(t, rts.reactor.ChunkProcessAvgTime(), time.Duration(0))
}

func TestReactor_ChunkRequest_InvalidRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rts := setup(ctx, t, nil, nil, nil, 2)

	rts.chunkInCh <- p2p.Envelope{
		From:      types.NodeID("aa"),
		ConnID:    7,
		ChannelID: ChunkChannel,
		Message:   &ssproto.SnapshotsRequest{},
	}

	response := <-rts.chunkPeerErrCh
	require.Error(t, response.Err)
	require.Empty(t, rts.chunkOutCh)
	require.Contains(t, response.Err.Error(), "received unknown message")
	require.Equal(t, types.NodeID("aa"), response.NodeID)
	require.Equal(t, uint64(7), response.ConnID, "the report must name the sending connection")
}

func TestReactor_ChunkRequest(t *testing.T) {
	chunkID := []byte{1, 2, 3, 4}
	testcases := map[string]struct {
		request        *ssproto.ChunkRequest
		chunk          []byte
		expectResponse *ssproto.ChunkResponse
	}{
		"chunk is returned": {
			&ssproto.ChunkRequest{Height: 1, Version: 1, ChunkId: chunkID},
			[]byte{1, 2, 3},
			&ssproto.ChunkResponse{Height: 1, Version: 1, ChunkId: chunkID, Chunk: []byte{1, 2, 3}},
		},
		"empty chunk is returned, as empty": {
			&ssproto.ChunkRequest{Height: 1, Version: 1, ChunkId: chunkID},
			[]byte{},
			&ssproto.ChunkResponse{Height: 1, Version: 1, ChunkId: chunkID, Chunk: []byte{}},
		},
		"nil (missing) chunk is returned as missing": {
			&ssproto.ChunkRequest{Height: 1, Version: 1, ChunkId: chunkID},
			nil,
			&ssproto.ChunkResponse{Height: 1, Version: 1, ChunkId: chunkID, Missing: true},
		},
		"invalid request": {
			&ssproto.ChunkRequest{Height: 1, Version: 1, ChunkId: chunkID},
			nil,
			&ssproto.ChunkResponse{Height: 1, Version: 1, ChunkId: chunkID, Missing: true},
		},
	}

	bctx, bcancel := context.WithCancel(context.Background())
	defer bcancel()

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(bctx)
			defer cancel()

			// mock ABCI connection to return local snapshots
			conn := &clientmocks.Client{}
			conn.On("LoadSnapshotChunk", mock.Anything, &abci.RequestLoadSnapshotChunk{
				Height:  tc.request.Height,
				Version: tc.request.Version,
				ChunkId: tc.request.ChunkId,
			}).Return(&abci.ResponseLoadSnapshotChunk{Chunk: tc.chunk}, nil)

			rts := setup(ctx, t, conn, nil, nil, 2)

			rts.chunkInCh <- p2p.Envelope{
				From:      types.NodeID("aa"),
				ChannelID: ChunkChannel,
				Message:   tc.request,
			}

			response := <-rts.chunkOutCh
			require.Equal(t, tc.expectResponse, response.Message)
			require.Empty(t, rts.chunkOutCh)

			conn.AssertExpectations(t)
		})
	}
}

func TestReactor_SnapshotsRequest_InvalidRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rts := setup(ctx, t, nil, nil, nil, 2)

	rts.snapshotInCh <- p2p.Envelope{
		From:      types.NodeID("aa"),
		ChannelID: SnapshotChannel,
		Message:   &ssproto.ChunkRequest{},
	}

	response := <-rts.snapshotPeerErrCh
	require.Error(t, response.Err)
	require.Empty(t, rts.snapshotOutCh)
	require.Contains(t, response.Err.Error(), "received unknown message")
	require.Equal(t, types.NodeID("aa"), response.NodeID)
}

func TestReactor_SnapshotsRequest(t *testing.T) {
	testcases := map[string]struct {
		snapshots       []*abci.Snapshot
		expectResponses []*ssproto.SnapshotsResponse
		currentHeight   int64
	}{
		"no snapshots": {nil, []*ssproto.SnapshotsResponse{}, 1},
		">10 unordered snapshots": {
			[]*abci.Snapshot{
				{Height: 1, Version: 2, Hash: []byte{1, 2}, Metadata: []byte{1}},
				{Height: 2, Version: 2, Hash: []byte{2, 2}, Metadata: []byte{2}},
				{Height: 3, Version: 2, Hash: []byte{3, 2}, Metadata: []byte{3}},
				{Height: 1, Version: 1, Hash: []byte{1, 1}, Metadata: []byte{4}},
				{Height: 2, Version: 1, Hash: []byte{2, 1}, Metadata: []byte{5}},
				{Height: 3, Version: 1, Hash: []byte{3, 1}, Metadata: []byte{6}},
				{Height: 1, Version: 4, Hash: []byte{1, 4}, Metadata: []byte{7}},
				{Height: 2, Version: 4, Hash: []byte{2, 4}, Metadata: []byte{8}},
				{Height: 3, Version: 4, Hash: []byte{3, 4}, Metadata: []byte{9}},
				{Height: 1, Version: 3, Hash: []byte{1, 3}, Metadata: []byte{10}},
				{Height: 2, Version: 3, Hash: []byte{2, 3}, Metadata: []byte{11}},
				{Height: 3, Version: 3, Hash: []byte{3, 3}, Metadata: []byte{12}},
			},
			[]*ssproto.SnapshotsResponse{
				{Height: 3, Version: 4, Hash: []byte{3, 4}, Metadata: []byte{9}},
				{Height: 3, Version: 3, Hash: []byte{3, 3}, Metadata: []byte{12}},
				{Height: 3, Version: 2, Hash: []byte{3, 2}, Metadata: []byte{3}},
				{Height: 3, Version: 1, Hash: []byte{3, 1}, Metadata: []byte{6}},
				{Height: 2, Version: 4, Hash: []byte{2, 4}, Metadata: []byte{8}},
				{Height: 2, Version: 3, Hash: []byte{2, 3}, Metadata: []byte{11}},
				{Height: 2, Version: 2, Hash: []byte{2, 2}, Metadata: []byte{2}},
				{Height: 2, Version: 1, Hash: []byte{2, 1}, Metadata: []byte{5}},
				{Height: 1, Version: 4, Hash: []byte{1, 4}, Metadata: []byte{7}},
				{Height: 1, Version: 3, Hash: []byte{1, 3}, Metadata: []byte{10}},
			},
			6,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			// mock ABCI connection to return local snapshots
			conn := clientmocks.NewClient(t)
			conn.On("ListSnapshots", mock.Anything, &abci.RequestListSnapshots{}).Return(&abci.ResponseListSnapshots{
				Snapshots: tc.snapshots,
			}, nil).Maybe()

			consensusStateProvider := mocks.NewConsensusStateProvider(t)
			consensusStateProvider.On("GetCurrentHeight").Return(tc.currentHeight).Maybe()

			rts := setup(ctx, t, conn, nil, consensusStateProvider, 100)

			rts.snapshotInCh <- p2p.Envelope{
				From:      types.NodeID("aa"),
				ChannelID: SnapshotChannel,
				Message:   &ssproto.SnapshotsRequest{},
			}

			if len(tc.expectResponses) > 0 {
				retryUntil(ctx, t,
					func() bool { return len(rts.snapshotOutCh) == len(tc.expectResponses) },
					time.Second,
				)
			}

			responses := make([]*ssproto.SnapshotsResponse, len(tc.expectResponses))
			for i := 0; i < len(tc.expectResponses); i++ {
				e := <-rts.snapshotOutCh
				responses[i] = e.Message.(*ssproto.SnapshotsResponse)
			}

			require.Equal(t, tc.expectResponses, responses)
			require.Empty(t, rts.snapshotOutCh)
		})
	}
}

func TestReactor_LightBlockResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ready bool
	}{
		{name: "ready", ready: true},
		{name: "unready with retained shares"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rts := setup(ctx, t, nil, nil, nil, 2)

			const height = 10
			vals, pvs := types.RandValidatorSet(3)
			nextVals, _, lb := mockLB(ctx, t, height, time.Now().UTC(), factory.MakeBlockID(), vals, pvs)
			if !tc.ready {
				vals.HasPublicKeys = false
				vals.Validators[0].PubKey = nextVals.Proposer().PubKey
				require.True(t, vals.HasCompletePublicKeys())
				require.ErrorContains(t, vals.ValidatePublicKeys(), "incorrect recovered threshold public key")
			}
			original, err := lb.ToProto()
			require.NoError(t, err)
			require.NoError(t, rts.blockStore.SaveSignedHeader(lb.SignedHeader, lb.Commit.BlockID))
			rts.stateStore.On("LoadValidators", int64(height), mock.Anything).Return(vals, nil)

			rts.blockInCh <- p2p.Envelope{
				From:      types.NodeID("aa"),
				ChannelID: LightBlockChannel,
				Message:   &ssproto.LightBlockRequest{Height: height},
			}
			require.Empty(t, rts.blockPeerErrCh)

			select {
			case response := <-rts.blockOutCh:
				require.Equal(t, types.NodeID("aa"), response.To)
				res, ok := response.Message.(*ssproto.LightBlockResponse)
				require.True(t, ok)
				receivedLB, err := types.LightBlockFromProto(res.LightBlock)
				require.NoError(t, err)
				require.NoError(t, receivedLB.ValidateBasic(lb.ChainID))
				require.Equal(t, lb.ValidatorsHash, receivedLB.ValidatorSet.Hash())
				require.Equal(t, tc.ready, receivedLB.ValidatorSet.HasPublicKeys)
				if tc.ready {
					require.Equal(t, original, res.LightBlock)
				} else {
					require.False(t, receivedLB.ValidatorSet.HasAnyPublicKeys())
					require.Nil(t, res.LightBlock.ValidatorSet.Proposer.PubKey)
				}
				stored, err := lb.ToProto()
				require.NoError(t, err)
				require.Equal(t, original, stored)
			case <-time.After(time.Second):
				t.Fatal("expected light block response")
			}
		})
	}
}

func TestReactor_BlockProviders(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rts := setup(ctx, t, nil, nil, nil, 2)
	rts.peerUpdateCh <- p2p.PeerUpdate{
		NodeID: "aa",
		Status: p2p.PeerStatusUp,
		Channels: p2p.ChannelIDSet{
			SnapshotChannel:   struct{}{},
			ChunkChannel:      struct{}{},
			LightBlockChannel: struct{}{},
			ParamsChannel:     struct{}{},
		},
	}
	rts.peerUpdateCh <- p2p.PeerUpdate{
		NodeID: "bb",
		Status: p2p.PeerStatusUp,
		Channels: p2p.ChannelIDSet{
			SnapshotChannel:   struct{}{},
			ChunkChannel:      struct{}{},
			LightBlockChannel: struct{}{},
			ParamsChannel:     struct{}{},
		},
	}

	closeCh := make(chan struct{})
	defer close(closeCh)

	chain := buildLightBlockChain(ctx, t, 1, 10, time.Now(), rts.privVal)
	registerMockCoreQuorums(t, rts.dashcoreClient, chain)
	go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, 0, 0)

	peers := rts.reactor.peers.All()
	require.Len(t, peers, 2)

	providers := make([]provider.Provider, len(peers))
	for idx, peer := range peers {
		providers[idx] = NewBlockProvider(peer, factory.DefaultTestChainID, rts.reactor.dispatcher)
	}

	wg := sync.WaitGroup{}

	for _, p := range providers {
		wg.Add(1)
		go func(t *testing.T, p provider.Provider) {
			defer wg.Done()
			for height := 2; height < 10; height++ {
				lb, err := p.LightBlock(ctx, int64(height))
				require.NoError(t, err)
				require.NotNil(t, lb)
				require.Equal(t, height, int(lb.Height))
			}
		}(t, p)
	}

	go func() { wg.Wait(); cancel() }()

	select {
	case <-time.After(time.Second):
		// not all of the requests to the dispatcher were responded to
		// within the timeout
		t.Fail()
	case <-ctx.Done():
	}

}

func TestReactor_StateProviderP2P(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rts := setup(ctx, t, nil, nil, nil, 2)
	// make syncer non nil else test won't think we are state syncing
	rts.reactor.syncer = rts.syncer
	peerA := types.NodeID(strings.Repeat("a", 2*types.NodeIDByteLength))
	peerB := types.NodeID(strings.Repeat("b", 2*types.NodeIDByteLength))
	rts.peerUpdateCh <- p2p.PeerUpdate{
		NodeID: peerA,
		Status: p2p.PeerStatusUp,
	}
	rts.peerUpdateCh <- p2p.PeerUpdate{
		NodeID: peerB,
		Status: p2p.PeerStatusUp,
	}

	closeCh := make(chan struct{})
	defer close(closeCh)

	chain := buildLightBlockChainWithAppVersions(ctx, t, 1, 10, time.Now(), rts.privVal, map[int64]uint64{
		5: testAppVersion,
		6: testAppVersion + 1,
	})
	registerMockCoreQuorums(t, rts.dashcoreClient, chain)
	go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, 0, 0)
	go handleConsensusParamsRequest(ctx, t, rts.paramsOutCh, rts.paramsInCh, closeCh)

	rts.reactor.cfg.UseP2P = true

	for _, p := range []types.NodeID{peerA, peerB} {
		if !rts.reactor.peers.Contains(p) {
			rts.reactor.peers.Append(p)
		}
	}
	require.True(t, rts.reactor.peers.Len() >= 2, "peer network not configured")

	ictx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	err := rts.reactor.initStateProvider(ictx, factory.DefaultTestChainID, 1)
	require.NoError(t, err)

	rts.reactor.getSyncer().stateProvider = rts.reactor.stateProvider

	actx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	appHash, err := rts.reactor.stateProvider.AppHash(actx, 5)
	require.NoError(t, err)
	require.Len(t, appHash, 32)

	state, err := rts.reactor.stateProvider.State(actx, 5)
	require.NoError(t, err)
	require.Equal(t, appHash, state.LastAppHash)
	require.Equal(t, types.DefaultConsensusParams(), &state.ConsensusParams)

	commit, err := rts.reactor.stateProvider.Commit(actx, 5)
	require.NoError(t, err)
	require.Equal(t, commit.BlockID, state.LastBlockID)

	require.NotEqual(t, chain[5].Version.App, chain[6].Version.App)
	appVersion, err := rts.reactor.stateProvider.AppVersion(actx, 5)
	require.NoError(t, err)
	require.Equal(t, chain[6].Version.App, appVersion)
	require.EqualValues(t, testAppVersion+1, appVersion)

	added, err := rts.reactor.getSyncer().AddSnapshot(peerA, &snapshot{
		Height: 1, Version: 2, Hash: []byte{1, 2}, Metadata: []byte{1},
	})
	require.NoError(t, err)
	require.True(t, added)
}

func TestReactor_Backfill(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		startHeight int64 = 20
		stopHeight  int64 = 10
	)
	stopTime := time.Date(2020, 1, 1, 0, 100, 0, 0, time.UTC)

	// test backfill algorithm with varying failure rates [0, 10]

	testCases := []struct {
		failureRate int
		numPeers    int
	}{
		{
			failureRate: 0,
			numPeers:    4,
		},
		{
			failureRate: 2,
			numPeers:    4,
		},
		{
			failureRate: 9,
			numPeers:    20,
		},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("failure rate: %d", tc.failureRate), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()

			t.Cleanup(leaktest.CheckTimeout(t, 1*time.Minute))
			rts := setup(ctx, t, nil, nil, nil, 21)

			peers := genPeerIDs(tc.numPeers)
			for _, peer := range peers {
				rts.peerUpdateCh <- p2p.PeerUpdate{
					NodeID: types.NodeID(peer),
					Status: p2p.PeerStatusUp,
					Channels: p2p.ChannelIDSet{
						SnapshotChannel:   struct{}{},
						ChunkChannel:      struct{}{},
						LightBlockChannel: struct{}{},
						ParamsChannel:     struct{}{},
					},
				}
			}

			trackingHeight := startHeight
			rts.stateStore.
				On("SaveValidatorSets",
					mock.AnythingOfType("int64"),
					mock.AnythingOfType("int64"),
					mock.AnythingOfType("*types.ValidatorSet")).
				Maybe().
				Return(func(lh, uh int64, _vals *types.ValidatorSet) error {
					require.Equal(t, trackingHeight, lh)
					require.Equal(t, lh, uh)
					require.GreaterOrEqual(t, lh, stopHeight)
					trackingHeight--
					return nil
				})

			chain := buildLightBlockChain(ctx, t, stopHeight-1, startHeight+1, stopTime, rts.privVal)
			registerMockCoreQuorums(t, rts.dashcoreClient, chain)

			closeCh := make(chan struct{})
			defer close(closeCh)
			go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, tc.failureRate, uint64(stopHeight))

			err := rts.reactor.backfill(
				ctx,
				factory.DefaultTestChainID,
				startHeight,
				stopHeight,
				1,
				factory.MakeBlockIDWithHash(chain[startHeight].Hash()),
				stopTime,
				10*time.Millisecond,
				100*time.Millisecond,
			)
			require.Equal(t, startHeight-stopHeight+1, rts.reactor.BackFillBlocksTotal())
			if tc.failureRate > 3 {
				require.Error(t, err)
				require.NotEqual(t, rts.reactor.BackFilledBlocks(), rts.reactor.BackFillBlocksTotal())
				return
			}
			require.NoError(t, err)
			// Backfill walks downwards, so the populated range runs from stopHeight
			// up to startHeight.
			for height := stopHeight; height <= startHeight; height++ {
				blockMeta := rts.blockStore.LoadBlockMeta(height)
				require.NotNil(t, blockMeta, "height %d must have been backfilled", height)
			}
			require.Nil(t, rts.blockStore.LoadBlockMeta(stopHeight-1))
			require.Nil(t, rts.blockStore.LoadBlockMeta(startHeight+1))
			require.Equal(t, startHeight-stopHeight+1, rts.reactor.BackFilledBlocks())
		})
	}
}

// retryUntil will continue to evaluate fn and will return successfully when true
// or fail when the timeout is reached.
func retryUntil(ctx context.Context, t *testing.T, fn func() bool, timeout time.Duration) {
	t.Helper()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		if fn() {
			return
		}
		require.NoError(t, ctx.Err())
	}
}

// handleLightBlockRequests will handle light block requests and respond with the appropriate light block
// based on the height of the request. It will also simulate failures based on the failure rate.
// The function will return when the context is done.
// # Arguments
// * `ctx` - the context
// * `t` - the testing.T instance
// * `chain` - the light block chain
// * `receiving` - the channel to receive requests
// * `sending` - the channel to send responses
// * `close` - the channel to close the function
// * `failureRate` - the rate of failure
// * `stopHeight` - minimum height for which to respond; below this height, the function will not respond to requests,
// causing timeouts. Use 0 to disable this mechanism.
func handleLightBlockRequests(
	ctx context.Context,
	t *testing.T,
	chain map[int64]*types.LightBlock,
	receiving chan p2p.Envelope,
	sending chan p2p.Envelope,
	close chan struct{},
	failureRate int,
	stopHeight uint64,
) {
	requests := 0
	errorCount := 0
	for {
		select {
		case <-ctx.Done():
			return
		case envelope := <-receiving:
			if msg, ok := envelope.Message.(*ssproto.LightBlockRequest); ok {
				if msg.Height < stopHeight {
					// this causes timeout; needed for backfill tests
					// to ensure heights below stopHeight are not processed
					// before all heights above stopHeight are processed
					continue
				}
				if requests%10 >= failureRate {
					lb, err := chain[int64(msg.Height)].ToProto()
					require.NoError(t, err)
					sendMsgToChan(ctx, sending, newLBMessage(envelope.To, lb))
				} else {
					switch errorCount % 3 {
					case 0: // send a different block
						vals, pv := types.RandValidatorSet(3)
						_, _, lb := mockLB(ctx, t, int64(msg.Height), factory.DefaultTestTime, factory.MakeBlockID(), vals, pv)
						badLB, err := lb.ToProto()
						require.NoError(t, err)
						sendMsgToChan(ctx, sending, newLBMessage(envelope.To, badLB))
					case 1: // send nil block i.e. pretend we don't have it
						sendMsgToChan(ctx, sending, newLBMessage(envelope.To, nil))
					case 2: // don't do anything
					}
					errorCount++
				}
			}
		case <-close:
			return
		}
		requests++
	}
}

func handleConsensusParamsRequest(
	ctx context.Context,
	t *testing.T,
	receiving, sending chan p2p.Envelope,
	closeCh chan struct{},
	evidenceLimits ...int64,
) {
	t.Helper()
	params := types.DefaultConsensusParams()
	if len(evidenceLimits) > 0 {
		params.Evidence.MaxBytes = evidenceLimits[0]
	}
	paramsProto := params.ToProto()
	for {
		select {
		case <-ctx.Done():
			return
		case envelope := <-receiving:
			msg, ok := envelope.Message.(*ssproto.ParamsRequest)
			if !ok {
				t.Errorf("message was %T which is not a params request", envelope.Message)
				return
			}
			select {
			case sending <- p2p.Envelope{
				From:      envelope.To,
				ChannelID: ParamsChannel,
				Message: &ssproto.ParamsResponse{
					Height:          msg.Height,
					ConsensusParams: paramsProto,
				},
			}:
			case <-ctx.Done():
				return
			case <-closeCh:
				return
			}

		case <-closeCh:
			return
		}
	}
}

func buildLightBlockChain(ctx context.Context, t *testing.T, fromHeight, toHeight int64, startTime time.Time, privVal *types.MockPV) map[int64]*types.LightBlock {
	t.Helper()
	return buildLightBlockChainWithAppVersions(ctx, t, fromHeight, toHeight, startTime, privVal, nil)
}

func buildLightBlockChainWithAppVersions(
	ctx context.Context,
	t *testing.T,
	fromHeight, toHeight int64,
	startTime time.Time,
	privVal *types.MockPV,
	appVersions map[int64]uint64,
) map[int64]*types.LightBlock {
	t.Helper()
	chain := make(map[int64]*types.LightBlock, toHeight-fromHeight)
	lastBlockID := factory.MakeBlockID()
	blockTime := startTime.Add(time.Duration(fromHeight-toHeight) * time.Minute)
	vals, pv := types.RandValidatorSet(3)
	for height := fromHeight; height < toHeight; height++ {
		pk, _ := pv[0].GetPrivateKey(ctx, vals.QuorumHash)
		privVal.UpdatePrivateKey(ctx, pk, vals.QuorumHash, vals.ThresholdPublicKey, height)
		appVersion := uint64(testAppVersion)
		if v, ok := appVersions[height]; ok {
			appVersion = v
		}
		vals, pv, chain[height] = mockLBWithAppVersion(ctx, t, height, blockTime, lastBlockID, vals, pv, appVersion)

		lastBlockID = chain[height].Commit.BlockID
		blockTime = blockTime.Add(1 * time.Minute)
	}
	return chain
}

func registerMockCoreQuorums(t *testing.T, coreClient dashcore.Client, chain map[int64]*types.LightBlock) {
	t.Helper()
	mockClient, ok := coreClient.(*dashcore.MockClient)
	require.True(t, ok)
	for _, lightBlock := range chain {
		mockClient.SetValidatorSet(lightBlock.ValidatorSet)
	}
}

func mockLB(ctx context.Context, t *testing.T, height int64, time time.Time, lastBlockID types.BlockID,
	currentVals *types.ValidatorSet, currentPrivVals []types.PrivValidator,
) (*types.ValidatorSet, []types.PrivValidator, *types.LightBlock) {
	t.Helper()
	return mockLBWithAppVersion(ctx, t, height, time, lastBlockID, currentVals, currentPrivVals, testAppVersion)
}

func mockLBWithAppVersion(ctx context.Context, t *testing.T, height int64, time time.Time, lastBlockID types.BlockID,
	currentVals *types.ValidatorSet, currentPrivVals []types.PrivValidator, appVersion uint64,
) (*types.ValidatorSet, []types.PrivValidator, *types.LightBlock) {
	t.Helper()
	header := factory.MakeHeader(t, &types.Header{
		Height:            height,
		LastBlockID:       lastBlockID,
		Time:              time,
		AppHash:           make([]byte, crypto.DefaultHashSize),
		ProposerProTxHash: currentVals.Proposer().ProTxHash,
	})
	header.Version.App = appVersion

	nextVals, nextPrivVals := types.RandValidatorSet(3)
	header.ValidatorsHash = currentVals.Hash()
	header.NextValidatorsHash = nextVals.Hash()
	header.ConsensusHash = types.DefaultConsensusParams().HashConsensusParams()
	// lastBlockID = factory.MakeBlockIDWithHash(header.Hash())
	stateID := header.StateID()
	lastBlockID = types.BlockID{
		Hash: header.Hash(),
		PartSetHeader: types.PartSetHeader{
			Total: 100,
			Hash:  factory.RandomHash(),
		},
		StateID: stateID.Hash(),
	}
	voteSet := types.NewVoteSet(factory.DefaultTestChainID, height, 0, tmproto.PrecommitType, currentVals)
	// Sign a real THRESHOLD_RECOVER vote extension into the commit so its
	// ThresholdVoteExtensions list is non-empty and its recovered signature
	// verifies - required for adversarial tests that tamper with the list.
	commit, err := factory.MakeCommit(ctx, lastBlockID, height, 0, voteSet, currentVals, currentPrivVals,
		tmproto.VoteExtension{
			Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
			Extension: []byte("mockLB threshold extension"),
		})
	require.NoError(t, err)
	return nextVals, nextPrivVals, &types.LightBlock{
		SignedHeader: &types.SignedHeader{
			Header: header,
			Commit: commit,
		},
		ValidatorSet: currentVals,
	}
}

// graduallyAddPeers delivers a new randomly-generated peer update on peerUpdateCh once
// per interval, until closeCh is closed. Each peer update is assigned a random node ID.
func graduallyAddPeers(
	ctx context.Context,
	t *testing.T,
	peerUpdateCh chan p2p.PeerUpdate,
	closeCh chan struct{},
	interval time.Duration,
) {
	ticker := time.NewTicker(interval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			return
		case <-ticker.C:
			peerUpdateCh <- p2p.PeerUpdate{
				NodeID: factory.RandomNodeID(t),
				Status: p2p.PeerStatusUp,
				Channels: p2p.ChannelIDSet{
					SnapshotChannel:   struct{}{},
					ChunkChannel:      struct{}{},
					LightBlockChannel: struct{}{},
					ParamsChannel:     struct{}{},
				},
			}
		}
	}
}

func handleSnapshotRequests(
	ctx context.Context,
	t *testing.T,
	receivingCh chan p2p.Envelope,
	sendingCh chan p2p.Envelope,
	closeCh chan struct{},
	snapshots []snapshot,
) {
	t.Helper()
	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			return
		case envelope := <-receivingCh:
			_, ok := envelope.Message.(*ssproto.SnapshotsRequest)
			require.True(t, ok)
			for _, snapshot := range snapshots {
				sendingCh <- p2p.Envelope{
					From:      envelope.To,
					ChannelID: SnapshotChannel,
					Message: &ssproto.SnapshotsResponse{
						Height:   snapshot.Height,
						Version:  snapshot.Version,
						Hash:     snapshot.Hash,
						Metadata: snapshot.Metadata,
					},
				}
			}
		}
	}
}

func handleChunkRequests(
	ctx context.Context,
	t *testing.T,
	receivingCh chan p2p.Envelope,
	sendingCh chan p2p.Envelope,
	closeCh chan struct{},
	chunkID []byte,
	chunk []byte,
) {
	t.Helper()
	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			return
		case envelope := <-receivingCh:
			msg, ok := envelope.Message.(*ssproto.ChunkRequest)
			require.True(t, ok)
			sendingCh <- p2p.Envelope{
				From:      envelope.To,
				ChannelID: ChunkChannel,
				Message: &ssproto.ChunkResponse{
					ChunkId: chunkID,
					Height:  msg.Height,
					Version: msg.Version,
					Chunk:   chunk,
					Missing: false,
				},
			}

		}
	}
}

// testLightBlockConnID is the connection generation every light block response in
// these tests arrives on.
const testLightBlockConnID = uint64(7)

func newLBMessage(peerID types.NodeID, lb *tmproto.LightBlock) p2p.Envelope {
	return p2p.Envelope{
		From:      peerID,
		ConnID:    testLightBlockConnID,
		ChannelID: LightBlockChannel,
		Message: &ssproto.LightBlockResponse{
			LightBlock: lb,
		},
	}
}

func sendMsgToChan(ctx context.Context, ch chan p2p.Envelope, msg p2p.Envelope) {
	select {
	case ch <- msg:
	case <-ctx.Done():
		return
	}
}

func genPeerIDs(num int) []string {
	if num == 0 {
		return nil
	}
	peers := make([]string, num)
	for i := 0; i < num; i++ {
		peers[i] = strconv.Itoa(i)
	}
	return peers
}

// backfillTamperedBlock runs backfill against a chain in which one height's light
// block has been altered after the chain was built, and reports the resulting error
// and the store so callers can assert whether the block was persisted. Every other
// gate passes on such a block: the headers are untouched so the trusted hash chain
// walks cleanly, and ValidateBasic reads nothing that a commit/quorum-type tamper
// changes — verifying the commit against the validator set the header pins is the
// only gate that sees the tampering at all.
// configure, when given, adapts the reactor before the run, e.g. to make peer-error
// reporting fail.
func backfillTamperedBlock(
	ctx context.Context,
	t *testing.T,
	tamper func(*types.LightBlock),
	configure ...func(*reactorTestSuite),
) (*store.BlockStore, int64, error) {
	t.Helper()

	const (
		startHeight int64 = 20
		stopHeight  int64 = 10
	)
	tamperedHeight := stopHeight + 5
	stopTime := time.Date(2020, 1, 1, 0, 100, 0, 0, time.UTC)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	t.Cleanup(leaktest.CheckTimeout(t, 1*time.Minute))
	rts := setup(ctx, t, nil, nil, nil, 21)
	for _, apply := range configure {
		apply(rts)
	}

	for _, peer := range genPeerIDs(4) {
		rts.peerUpdateCh <- p2p.PeerUpdate{
			NodeID: types.NodeID(peer),
			Status: p2p.PeerStatusUp,
			Channels: p2p.ChannelIDSet{
				SnapshotChannel:   struct{}{},
				ChunkChannel:      struct{}{},
				LightBlockChannel: struct{}{},
				ParamsChannel:     struct{}{},
			},
		}
	}
	rts.stateStore.
		On("SaveValidatorSets",
			mock.AnythingOfType("int64"),
			mock.AnythingOfType("int64"),
			mock.AnythingOfType("*types.ValidatorSet")).
		Maybe().
		Return(nil)

	chain := buildLightBlockChain(ctx, t, stopHeight-1, startHeight+1, stopTime, rts.privVal)
	registerMockCoreQuorums(t, rts.dashcoreClient, chain)
	tamper(chain[tamperedHeight])

	closeCh := make(chan struct{})
	defer close(closeCh)
	go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, 0, uint64(stopHeight))

	err := rts.reactor.backfill(
		ctx,
		factory.DefaultTestChainID,
		startHeight,
		stopHeight,
		1,
		factory.MakeBlockIDWithHash(chain[startHeight].Hash()),
		stopTime,
		10*time.Millisecond,
		100*time.Millisecond,
	)
	return rts.blockStore, tamperedHeight, err
}

// backfillTamperedCommit is backfillTamperedBlock specialized to a commit-only tamper.
func backfillTamperedCommit(ctx context.Context, t *testing.T, tamper func(*types.Commit)) (*store.BlockStore, int64, error) {
	t.Helper()
	return backfillTamperedBlock(ctx, t, func(lb *types.LightBlock) { tamper(lb.Commit) })
}

// TestReactor_Backfill_RejectsTamperedCommit asserts that a commit altered after the
// chain was built is rejected and never reaches the block store.
func TestReactor_Backfill_RejectsTamperedCommit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	for _, tc := range []struct {
		name   string
		tamper func(*types.Commit)
	}{
		{
			// A forged signature of the correct length passes Commit.ValidateBasic, which
			// only measures it, and Commit.Hash() is not what the header chain walks.
			name: "forged threshold block signature",
			tamper: func(c *types.Commit) {
				forged := make([]byte, len(c.ThresholdBlockSignature))
				copy(forged, c.ThresholdBlockSignature)
				forged[0] ^= 0xFF
				c.ThresholdBlockSignature = forged
			},
		},
		{
			// Vote extensions are covered by no hash and no ValidateBasic clause, so a peer
			// can attach whatever it likes.
			name: "injected unsigned vote extension",
			tamper: func(c *types.Commit) {
				c.ThresholdVoteExtensions = append(c.ThresholdVoteExtensions, &tmproto.VoteExtension{
					Type:      tmproto.VoteExtensionType_THRESHOLD_RECOVER,
					Extension: []byte("injected by a malicious light block peer"),
					Signature: make([]byte, types.SignatureSize),
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			blockStore, tamperedHeight, err := backfillTamperedCommit(ctx, t, tc.tamper)

			require.Error(t, err, "backfill must not complete over a commit it cannot verify")
			require.ErrorContains(t, err, "invalid commit",
				"the failure must name the commit-verification rejection, not a generic retry timeout")
			require.Nil(t, blockStore.LoadBlockMeta(tamperedHeight),
				"a commit that fails verification must never reach the block store")
		})
	}
}

// TestReactor_Backfill_RejectsOutOfRangeQuorumType asserts that a peer-supplied
// QuorumType outside the valid range is rejected rather than panicking, and that the
// run reports what was rejected.
//
// ValidatorSet.Hash() covers only ThresholdPublicKey and QuorumHash, so a flipped
// QuorumType leaves the header's ValidatorsHash intact and no part of the header
// chain notices; a range check is all that stands between the field and
// VerifyCommit's BLS sign-hash path, which panics (MustConvertUint8) on any value
// that does not fit a uint8. The check that actually fires is the one inside the
// ValidatorSet.ValidateBasic that decoding the response runs, so the block is refused
// before the reactor is ever handed one.
//
// Every peer here serves the same tampered height, which makes this the half of the
// behavior where nobody can supply it: each peer is withdrawn for sending it and the
// run must end naming that refusal rather than a retry budget it happened to exhaust.
// TestReactor_Backfill_RecoversWhenOnePeerSendsOutOfRangeQuorumType is the other half.
func TestReactor_Backfill_RejectsOutOfRangeQuorumType(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	blockStore, tamperedHeight, err := backfillTamperedBlock(ctx, t, func(lb *types.LightBlock) {
		lb.ValidatorSet.QuorumType = outOfRangeQuorumType
	})

	require.Error(t, err, "an out-of-range quorum type must abort backfill, not crash the process")
	require.ErrorContains(t, err, "unsupported quorum type",
		"the failure must name the quorum type a peer sent, not a retry budget shared with honest peers")
	require.Nil(t, blockStore.LoadBlockMeta(tamperedHeight),
		"a block with an out-of-range quorum type must never reach the block store")
}

// recordPeerErrors makes a run report its peer errors into the given slice instead of
// onto the channel, so a test can assert who was blamed and how hard.
func recordPeerErrors(mtx *sync.Mutex, reported *[]p2p.PeerError) func(*reactorTestSuite) {
	return func(rts *reactorTestSuite) {
		rts.reactor.sendBlockError = func(_ context.Context, pe p2p.PeerError) error {
			mtx.Lock()
			defer mtx.Unlock()
			*reported = append(*reported, pe)
			return nil
		}
	}
}

// TestReactor_Backfill_ReportsFenceToDeliveringConnection pins that every refusal of a
// response names the connection that delivered it. Without a generation, the peer
// manager evicts whichever connection is live: verification lags fetching, so that
// can be a replacement that never sent the refused block.
func TestReactor_Backfill_ReportsFenceToDeliveringConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	for _, tc := range []struct {
		name   string
		tamper func(*types.LightBlock)
		wantIn string
	}{
		{
			name:   "undecodable response",
			tamper: func(lb *types.LightBlock) { lb.ValidatorSet.QuorumType = outOfRangeQuorumType },
			wantIn: "unsupported quorum type",
		},
		{
			name: "fails basic validation",
			tamper: func(lb *types.LightBlock) {
				lb.Commit.BlockID.Hash = make([]byte, len(lb.Commit.BlockID.Hash))
			},
			wantIn: "received invalid light block",
		},
		{
			name: "header misses the trusted hash",
			tamper: func(lb *types.LightBlock) {
				// Outside the state ID, so the commit still binds to the new header.
				lb.ProposedAppVersion++
				lb.Commit.BlockID.Hash = lb.Hash()
			},
			wantIn: "Expected hash",
		},
		{
			name: "forged threshold block signature",
			tamper: func(lb *types.LightBlock) {
				forged := make([]byte, len(lb.Commit.ThresholdBlockSignature))
				copy(forged, lb.Commit.ThresholdBlockSignature)
				forged[0] ^= 0xFF
				lb.Commit.ThresholdBlockSignature = forged
			},
			wantIn: "invalid commit signatures",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				mtx      sync.Mutex
				reported []p2p.PeerError
			)
			_, _, err := backfillTamperedBlock(ctx, t, tc.tamper, recordPeerErrors(&mtx, &reported))
			require.Error(t, err)

			mtx.Lock()
			defer mtx.Unlock()

			matched := 0
			for _, pe := range reported {
				if strings.Contains(pe.Err.Error(), tc.wantIn) {
					matched++
				}
				require.Equal(t, testLightBlockConnID, pe.ConnID,
					"report must be fenced to the delivering connection: %v", pe.Err)
			}
			require.NotZero(t, matched, "the refusal must be reported: got %v", reported)
		})
	}
}

// TestReactor_Backfill_ReportsRefusalsBySeverity pins which refusals cost a peer its
// connection and which only score it down, because the two are not interchangeable:
// Fatal severs the connection for consensus, mempool and evidence as well, not just
// for backfill. Every case here is withdrawn from the run either way; the assertion
// is about what else it costs.
//
// The rule is whether a refusal turns on something the network fixes or on something
// this build chose. A forged threshold signature fails against the key the chain's
// own header pins, so no build produces one honestly. The other three rows all turn
// on a local choice, and each is a way an honest peer on a neighboring release trips
// this node:
//
//   - version skew is the case the whole classification rests on, and the reason a
//     blanket Fatal was wrong: Header.ValidateBasic demands Version.Block equal this
//     build's version.BlockProtocol exactly, a constant that has been bumped four
//     times, so a rolling upgrade produces peers on both sides of it by construction;
//   - a vote-extension list longer than maxThresholdVoteExtensions exceeds a ceiling
//     shared with commit verification throughout this build;
//   - an out-of-range quorum type is the one refusal during decoding that really is
//     unambiguous, and it is here to show that it still does not disconnect: the
//     decode boundary cannot tell it apart from the skew case above, which is exactly
//     why no Fatal path is carved out for "obviously malicious" decode failures.
func TestReactor_Backfill_ReportsRefusalsBySeverity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	for _, tc := range []struct {
		name      string
		tamper    func(*types.LightBlock)
		wantIn    string
		wantFatal bool
		why       string
	}{
		{
			name: "block protocol this build does not speak",
			tamper: func(lb *types.LightBlock) {
				lb.Version.Block = version.BlockProtocol - 1
			},
			wantIn:    "block protocol is incorrect",
			wantFatal: false,
			why:       "a peer one release behind must not be disconnected for speaking its own block protocol",
		},
		{
			name:      "quorum type outside the valid range",
			tamper:    func(lb *types.LightBlock) { lb.ValidatorSet.QuorumType = outOfRangeQuorumType },
			wantIn:    "unsupported quorum type",
			wantFatal: false,
			why:       "decoding cannot separate this from version skew, so it must not disconnect either",
		},
		{
			name: "more vote extensions than this build accepts",
			tamper: func(lb *types.LightBlock) {
				require.NotEmpty(t, lb.Commit.ThresholdVoteExtensions,
					"fixture must carry an extension to clone")
				genuine := lb.Commit.ThresholdVoteExtensions[0]
				for len(lb.Commit.ThresholdVoteExtensions) <= maxThresholdVoteExtensions {
					lb.Commit.ThresholdVoteExtensions = append(lb.Commit.ThresholdVoteExtensions, genuine)
				}
			},
			wantIn:    "too many threshold vote extensions",
			wantFatal: false,
			why:       "the bound is this build's ceiling on its own work, not a rule the peer broke",
		},
		{
			// A DEFAULT extension is dropped from the sign items, being no threshold
			// type, while its signature is still counted - which is how a peer running
			// a different extension configuration reaches this error.
			name: "vote-extension count this build does not agree with",
			tamper: func(lb *types.LightBlock) {
				lb.Commit.ThresholdVoteExtensions = append(lb.Commit.ThresholdVoteExtensions,
					&tmproto.VoteExtension{
						Type:      tmproto.VoteExtensionType_DEFAULT,
						Extension: []byte("an extension configuration this node does not share"),
						Signature: make([]byte, types.SignatureSize),
					})
			},
			wantIn:    "doesn't match recoverable vote extensions",
			wantFatal: false,
			why:       "an honest peer disagreeing about extension count must not be disconnected",
		},
		{
			name: "forged threshold block signature",
			tamper: func(lb *types.LightBlock) {
				forged := make([]byte, len(lb.Commit.ThresholdBlockSignature))
				copy(forged, lb.Commit.ThresholdBlockSignature)
				forged[0] ^= 0xFF
				lb.Commit.ThresholdBlockSignature = forged
			},
			wantIn:    "invalid commit signatures",
			wantFatal: true,
			why:       "a signature that fails against the chain's own key is forged, and must cost the connection",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				mtx      sync.Mutex
				reported []p2p.PeerError
			)
			_, _, err := backfillTamperedBlock(ctx, t, tc.tamper, recordPeerErrors(&mtx, &reported))
			require.Error(t, err)

			mtx.Lock()
			defer mtx.Unlock()

			// Only the reports for this tamper are the subject. A run also reports
			// peers for causes of its own - a header that misses the trusted hash, a
			// block that fails ValidateBasic - and those carry their own severity.
			var matched []p2p.PeerError
			for _, pe := range reported {
				if strings.Contains(pe.Err.Error(), tc.wantIn) {
					matched = append(matched, pe)
				}
			}
			require.NotEmpty(t, matched,
				"the peer supplying the block must be reported, naming why: got %v", reported)
			for _, pe := range matched {
				require.NotEmpty(t, pe.NodeID, "a report must name the peer it blames")
				require.Equal(t, tc.wantFatal, pe.Fatal, tc.why)
			}
		})
	}
}

// Malformed extension lists must be rejected before persistence, using the
// shared commit limit and the backfill duplicate check.
func TestReactor_Backfill_RejectsMalformedVoteExtensions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	genuineExtension := func(c *types.Commit) *tmproto.VoteExtension {
		require.NotEmpty(t, c.ThresholdVoteExtensions,
			"the fixture commit must carry an extension to clone")
		return c.ThresholdVoteExtensions[0]
	}

	for _, tc := range []struct {
		name   string
		wantIn string
		tamper func(*types.Commit)
	}{
		{
			// The list's multiplicity is not authenticated, so a genuine entry can be
			// repeated: every copy verifies against the one signature it was cloned
			// from, buying verification work the sender is never charged for.
			name:   "duplicate threshold vote extension",
			wantIn: "duplicate threshold vote extension",
			tamper: func(c *types.Commit) {
				c.ThresholdVoteExtensions = append(c.ThresholdVoteExtensions, genuineExtension(c))
			},
		},
		{
			// The length bound is checked before the duplicate scan, so an oversized
			// list of identical entries must be refused for its length.
			name:   "too many threshold vote extensions",
			wantIn: "too many threshold vote extensions",
			tamper: func(c *types.Commit) {
				extension := genuineExtension(c)
				for len(c.ThresholdVoteExtensions) <= maxThresholdVoteExtensions {
					c.ThresholdVoteExtensions = append(c.ThresholdVoteExtensions, extension)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			blockStore, tamperedHeight, err := backfillTamperedCommit(ctx, t, tc.tamper)

			require.Error(t, err, "backfill must not complete over a commit it cannot accept")
			require.ErrorContains(t, err, tc.wantIn,
				"the failure must name the bound that fired, not a generic retry timeout")
			require.Nil(t, blockStore.LoadBlockMeta(tamperedHeight),
				"a commit refused at a vote-extension bound must never reach the block store")
		})
	}
}

// TestReactor_Backfill_AttributesUnknownVoteExtensionType covers the third
// vote-extension boundary on the backfill path, which fires earlier than the other
// two: an unknown extension type fails the conversion out of proto, so the refusal
// happens while the response is being decoded and the fetcher is never handed a light
// block at all.
//
// This test previously recorded the opposite outcome as a known limitation - that the
// run aborted on the shared retry budget and the peer that caused it went unnamed,
// because a response refused during decoding was dropped and the fetch could only read
// the resulting silence as a slow peer. That is no longer how the path behaves, so the
// assertions are inverted rather than relaxed: the run must name the extension type,
// must not blame the budget, and must report the peer that sent it.
//
// The report is deliberately non-fatal. This cause is the clearest case for that: an
// extension type undefined here is defined by whatever release introduces it, so the
// peer failing this check is as likely to be an honest node one release ahead as a
// malicious one, and disconnecting it would sever consensus, mempool and evidence too.
func TestReactor_Backfill_AttributesUnknownVoteExtensionType(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mtx      sync.Mutex
		reported []p2p.PeerError
	)
	blockStore, tamperedHeight, err := backfillTamperedBlock(ctx, t,
		func(lb *types.LightBlock) {
			require.NotEmpty(t, lb.Commit.ThresholdVoteExtensions)
			lb.Commit.ThresholdVoteExtensions[0].Type = tmproto.VoteExtensionType(99)
		},
		recordPeerErrors(&mtx, &reported))

	require.Error(t, err, "an undecodable commit must abort backfill, not crash the process")
	require.ErrorContains(t, err, "unknown vote extension type",
		"the failure must name the extension type that could not be decoded")
	require.NotContains(t, err.Error(), "max retries",
		"the abort must be charged to the peer that caused it, not to the budget every peer shares")
	require.Nil(t, blockStore.LoadBlockMeta(tamperedHeight),
		"a commit that cannot be decoded must never reach the block store")

	mtx.Lock()
	defer mtx.Unlock()
	var matched []p2p.PeerError
	for _, pe := range reported {
		if strings.Contains(pe.Err.Error(), "unknown vote extension type") {
			matched = append(matched, pe)
		}
	}
	require.NotEmpty(t, matched,
		"the peer that sent the undecodable commit must be reported: got %v", reported)
	for _, pe := range matched {
		require.NotEmpty(t, pe.NodeID, "the report must name the peer it blames")
		require.False(t, pe.Fatal,
			"an extension type this build does not know may simply be newer than this build")
	}
}

// handleMaliciousLightBlockRequests answers requests destined for maliciousPeer with
// a light block whose recovered threshold block signature has been forged (the header
// chain and ValidateBasic still pass, only VerifyCommit rejects it) and serves every
// other peer the genuine block. Heights below stopHeight are left unanswered to induce
// a timeout, matching handleLightBlockRequests.
func handleMaliciousLightBlockRequests(
	ctx context.Context,
	t *testing.T,
	chain map[int64]*types.LightBlock,
	receiving chan p2p.Envelope,
	sending chan p2p.Envelope,
	closeCh chan struct{},
	maliciousPeer types.NodeID,
	stopHeight uint64,
) {
	t.Helper()
	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			return
		case envelope := <-receiving:
			msg, ok := envelope.Message.(*ssproto.LightBlockRequest)
			if !ok {
				continue
			}
			if msg.Height < stopHeight {
				continue
			}
			lb, err := chain[int64(msg.Height)].ToProto()
			require.NoError(t, err)
			if envelope.To == maliciousPeer {
				sig := lb.SignedHeader.Commit.ThresholdBlockSignature
				forged := make([]byte, len(sig))
				copy(forged, sig)
				forged[0] ^= 0xFF
				lb.SignedHeader.Commit.ThresholdBlockSignature = forged
			}
			sendMsgToChan(ctx, sending, newLBMessage(envelope.To, lb))
		}
	}
}

// TestReactor_Backfill_QuarantinesPeerSupplyingBadCommits reproduces the single
// malicious-peer denial of service: one peer answers every request with an
// unverifiable commit while the other is honest. Because the reactor quarantines the
// peer after its first fatal commit rejection and stops re-dispatching to it, backfill
// completes from the honest peer instead of exhausting the shared retry budget.
//
// Without the quarantine the malicious peer is re-offered to the fetch loop on every
// round (reactor re-appends it before verification), so it keeps draining the global
// retry budget and backfill hard-fails long before the range is filled. The height
// span here is sized so a single peer's share of bad answers exceeds
// maxLightBlockRequestRetries.
func TestReactor_Backfill_QuarantinesPeerSupplyingBadCommits(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	const (
		startHeight int64 = 60
		stopHeight  int64 = 11
	)
	stopTime := time.Date(2020, 1, 1, 0, 100, 0, 0, time.UTC)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Cleanup(leaktest.CheckTimeout(t, 1*time.Minute))
	rts := setup(ctx, t, nil, nil, nil, uint(startHeight-stopHeight)+5)

	peerIDs := genPeerIDs(2)
	maliciousPeer := types.NodeID(peerIDs[0])
	for _, peer := range peerIDs {
		rts.peerUpdateCh <- p2p.PeerUpdate{
			NodeID: types.NodeID(peer),
			Status: p2p.PeerStatusUp,
			Channels: p2p.ChannelIDSet{
				SnapshotChannel:   struct{}{},
				ChunkChannel:      struct{}{},
				LightBlockChannel: struct{}{},
				ParamsChannel:     struct{}{},
			},
		}
	}
	rts.stateStore.
		On("SaveValidatorSets",
			mock.AnythingOfType("int64"),
			mock.AnythingOfType("int64"),
			mock.AnythingOfType("*types.ValidatorSet")).
		Maybe().
		Return(nil)

	chain := buildLightBlockChain(ctx, t, stopHeight-1, startHeight+1, stopTime, rts.privVal)
	registerMockCoreQuorums(t, rts.dashcoreClient, chain)

	closeCh := make(chan struct{})
	defer close(closeCh)
	go handleMaliciousLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, maliciousPeer, uint64(stopHeight))

	err := rts.reactor.backfill(
		ctx,
		factory.DefaultTestChainID,
		startHeight,
		stopHeight,
		1,
		factory.MakeBlockIDWithHash(chain[startHeight].Hash()),
		stopTime,
		10*time.Millisecond,
		100*time.Millisecond,
	)

	require.NoError(t, err, "a single peer feeding bad commits must not stall backfill; the honest peer should complete it")
	for height := stopHeight; height <= startHeight; height++ {
		require.NotNil(t, rts.blockStore.LoadBlockMeta(height),
			"every height must be backfilled from the honest peer, height %d", height)
	}
}

// TestReactor_Backfill_AcceptsCommitWithStrippedVoteExtensions records a known gap
// rather than a desired behavior: VerifyCommit authenticates the content of every
// extension that is present, but nothing binds the list itself, so removing all of
// them still verifies. Invert both assertions once the list's completeness is
// authenticated.
func TestReactor_Backfill_AcceptsCommitWithStrippedVoteExtensions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	blockStore, tamperedHeight, err := backfillTamperedCommit(ctx, t, func(c *types.Commit) {
		require.NotEmpty(t, c.ThresholdVoteExtensions,
			"fixture must carry a real signed vote extension, otherwise stripping it is a no-op")
		c.ThresholdVoteExtensions = nil
	})

	require.NoError(t, err, "known gap: a commit stripped of every vote extension still verifies")
	require.NotNil(t, blockStore.LoadBlockMeta(tamperedHeight),
		"known gap: the stripped commit is persisted like any verified one")
}

func TestBackfillPersistsAuthenticatedValidatorControls(t *testing.T) {
	for _, field := range []string{"threshold", "membership", "proposer", "public_keys"} {
		t.Run(field, func(t *testing.T) {
			var expected *types.ValidatorSet
			var saved bool
			_, _, err := backfillTamperedBlock(context.Background(), t, func(lb *types.LightBlock) {
				expected = lb.ValidatorSet.Copy()
				switch field {
				case "threshold":
					lb.ValidatorSet.VotingPowerThreshold = uint64(lb.ValidatorSet.TotalVotingPower())
				case "membership":
					replacement, _ := types.RandValidatorSet(len(lb.ValidatorSet.Validators))
					lb.ValidatorSet.Validators = replacement.Validators
					for _, val := range lb.ValidatorSet.Validators {
						val.PubKey = nil
					}
					lb.ValidatorSet.HasPublicKeys = false
					require.NoError(t, lb.ValidatorSet.SetProposer(replacement.Validators[0].ProTxHash))
				case "proposer":
					require.NoError(t, lb.ValidatorSet.SetProposer(lb.ValidatorSet.Validators[1].ProTxHash))
				case "public_keys":
					lb.ValidatorSet.HasPublicKeys = false
				}
			}, func(rts *reactorTestSuite) {
				rts.stateStore.On("SaveValidatorSets", mock.Anything, mock.Anything, mock.Anything).
					Run(func(args mock.Arguments) {
						vals := args.Get(2).(*types.ValidatorSet)
						if !vals.QuorumHash.Equal(expected.QuorumHash) {
							return
						}
						saved = true
						require.Zero(t, vals.VotingPowerThreshold)
						require.Equal(t, expected.GetProTxHashesOrdered(), vals.GetProTxHashesOrdered())
						require.Equal(t, expected.Proposer().ProTxHash, vals.Proposer().ProTxHash)
						require.True(t, vals.HasPublicKeys)
					}).Return(nil)
			})
			require.NoError(t, err)
			require.True(t, saved)
		})
	}
}

func TestBackfillRequiresCoreBeforePersistence(t *testing.T) {
	blocks, _, err := backfillTamperedBlock(context.Background(), t, func(*types.LightBlock) {}, func(rts *reactorTestSuite) {
		rts.reactor.dashCoreClient = nil
	})
	require.ErrorContains(t, err, "without a Dash Core client")
	require.Zero(t, blocks.Height())
}

func TestStateProviderUsesCurrentLocalParamsAfterInitChain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rts := setup(ctx, t, nil, nil, nil, 2)
	genesis, _ := factory.RandGenesisDoc(4, types.DefaultConsensusParams())
	genesis.InitialHeight = 1000
	state, err := sm.MakeGenesisState(genesis)
	require.NoError(t, err)
	// InitChain can update the params before the first block has been committed.
	threshold := uint64(300)
	state.ConsensusParams.Validator.VotingPowerThreshold = &threshold
	state.LastHeightConsensusParamsChanged = state.InitialHeight + 1
	localStore := sm.NewStore(dbm.NewMemDB())
	require.NoError(t, localStore.Save(state))
	_, err = localStore.LoadConsensusParams(state.InitialHeight)
	require.Error(t, err, "fixture must cover unavailable historical params")
	rts.reactor.stateStore = localStore
	rts.reactor.cfg.UseP2P = false
	rts.reactor.cfg.RPCServers = []string{"http://127.0.0.1:26657", "http://127.0.0.1:26658"}
	require.NoError(t, rts.reactor.initStateProvider(ctx, state.ChainID, state.InitialHeight))
	sp, ok := rts.reactor.getStateProvider().(*stateProviderRPC)
	require.True(t, ok)
	require.Equal(t, &threshold, sp.trustedVotingPowerThreshold)
}

func TestStateProviderRejectsMissingLocalState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rts := setup(ctx, t, nil, nil, nil, 2)
	rts.reactor.stateStore = sm.NewStore(dbm.NewMemDB())
	require.ErrorContains(t, rts.reactor.initStateProvider(ctx, factory.DefaultTestChainID, 1000), "without locally trusted state")
	require.Nil(t, rts.reactor.getStateProvider())
}

// TestStateProviderRestoresLastCommittedAppVersion verifies both P2P and RPC
// state providers when snapshot height H and successor height H+1 carry
// deliberately different Header.Version.App values:
//   - State(H) restores H's Header.Version.App so RequestPrepareProposal for
//     height H+1 after state sync conveys H's app version (not 0 and not H+1).
//   - AppVersion(H) still returns H+1's Header.Version.App for verifyApp.
func TestStateProviderRestoresLastCommittedAppVersion(t *testing.T) {
	const (
		snapshotHeight   uint64 = 5
		snapshotAppVer   uint64 = 7
		successorAppVer  uint64 = 11
		proposedAppVer   uint64 = 13
		nextProposalAppV uint64 = 17
	)

	assertRestoredPrepareProposal := func(
		t *testing.T,
		ctx context.Context,
		sp StateProvider,
		chain map[int64]*types.LightBlock,
	) {
		t.Helper()
		require.NotEqual(t, chain[int64(snapshotHeight)].Version.App, chain[int64(snapshotHeight+1)].Version.App)

		restoredState, err := sp.State(ctx, snapshotHeight)
		require.NoError(t, err)

		commit, err := sp.Commit(ctx, snapshotHeight)
		require.NoError(t, err)

		// The separate state sync compatibility check continues to use H+1.
		compatAppVer, err := sp.AppVersion(ctx, snapshotHeight)
		require.NoError(t, err)
		require.Equal(t, successorAppVer, compatAppVer, "state sync verifyApp compatibility check must remain height H+1")

		// Persist via Bootstrap and reload, as the statesync reactor does.
		stateStore := sm.NewStore(dbm.NewMemDB())
		require.NoError(t, stateStore.Bootstrap(restoredState))
		loaded, err := stateStore.Load()
		require.NoError(t, err)

		// Prepare proposal for H+1 and capture RequestPrepareProposal.Version.App.
		logger := log.NewNopLogger()
		app := abcimocks.NewApplication(t)
		cc := abciclient.NewLocalClient(logger, app)
		proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
		require.NoError(t, proxyApp.Start(ctx))

		eventBus := eventbus.NewDefault(logger)
		require.NoError(t, eventBus.Start(ctx))

		pool := new(mpmocks.Mempool)
		pool.On("ReapMaxBytesMaxGas", mock.Anything, mock.Anything, mock.Anything).Return(types.Txs(nil), types.WitnessData(nil)).Once()

		var capturedReq *abci.RequestPrepareProposal
		app.On("PrepareProposal", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			req := args.Get(1).(*abci.RequestPrepareProposal)
			reqCopy := *req
			if req.Version != nil {
				v := *req.Version
				reqCopy.Version = &v
			}
			capturedReq = &reqCopy
		}).Return(&abci.ResponsePrepareProposal{
			AppHash:    tmrand.Bytes(crypto.DefaultAppHashSize),
			AppVersion: nextProposalAppV,
		}, nil).Once()

		blockExec := sm.NewBlockExecutor(
			stateStore,
			proxyApp,
			pool,
			sm.EmptyEvidencePool{},
			store.NewBlockStore(dbm.NewMemDB()),
			eventBus,
		)
		nextHeight := int64(snapshotHeight + 1)
		proposer := loaded.GetProposerFromState(nextHeight, 0)
		_, _, _, err = blockExec.CreateProposalBlock(ctx, nextHeight, 0, loaded, commit, proposer.ProTxHash, proposedAppVer)
		require.NoError(t, err)
		require.NotNil(t, capturedReq)
		require.NotNil(t, capturedReq.Version)
		require.Equal(t, version.BlockProtocol, capturedReq.Version.Block)
		require.Equal(
			t,
			snapshotAppVer,
			capturedReq.Version.App,
			"RequestPrepareProposal after state sync must convey snapshot height H's Header.Version.App, not 0 or H+1",
		)
		require.Equal(t, proposedAppVer, capturedReq.ProposedAppVersion)
	}

	t.Run("p2p", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rts := setup(ctx, t, nil, nil, nil, 2)

		peerA := types.NodeID(strings.Repeat("a", 2*types.NodeIDByteLength))
		peerB := types.NodeID(strings.Repeat("b", 2*types.NodeIDByteLength))
		rts.peerUpdateCh <- p2p.PeerUpdate{NodeID: peerA, Status: p2p.PeerStatusUp}
		rts.peerUpdateCh <- p2p.PeerUpdate{NodeID: peerB, Status: p2p.PeerStatusUp}

		closeCh := make(chan struct{})
		defer close(closeCh)

		chain := buildLightBlockChainWithAppVersions(ctx, t, 1, 10, time.Now(), rts.privVal, map[int64]uint64{
			int64(snapshotHeight):     snapshotAppVer,
			int64(snapshotHeight + 1): successorAppVer,
		})
		registerMockCoreQuorums(t, rts.dashcoreClient, chain)
		go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, 0, 0)
		go handleConsensusParamsRequest(ctx, t, rts.paramsOutCh, rts.paramsInCh, closeCh)

		rts.reactor.cfg.UseP2P = true
		for _, p := range []types.NodeID{peerA, peerB} {
			if !rts.reactor.peers.Contains(p) {
				rts.reactor.peers.Append(p)
			}
		}

		ictx, icancel := context.WithTimeout(ctx, 2*time.Second)
		defer icancel()
		require.NoError(t, rts.reactor.initStateProvider(ictx, factory.DefaultTestChainID, 1))

		actx, acancel := context.WithTimeout(ctx, 5*time.Second)
		defer acancel()
		assertRestoredPrepareProposal(t, actx, rts.reactor.getStateProvider(), chain)
	})

	t.Run("rpc", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		privVal := types.NewMockPV()
		chain := buildLightBlockChainWithAppVersions(ctx, t, 1, 10, time.Now(), privVal, map[int64]uint64{
			int64(snapshotHeight):     snapshotAppVer,
			int64(snapshotHeight + 1): successorAppVer,
		})
		dashCoreClient := dashcore.NewMockClient(factory.DefaultTestChainID, llmqType, privVal, true)
		registerMockCoreQuorums(t, dashCoreClient, chain)

		newLightRPCServer := func() *httptest.Server {
			mux := http.NewServeMux()
			routes := map[string]*rpcserver.RPCFunc{
				"commit": rpcserver.NewRPCFunc(func(_ context.Context, req *coretypes.RequestBlockInfo) (*coretypes.ResultCommit, error) {
					var h int64
					if req.Height == nil || *req.Height == 0 {
						h = 9
					} else {
						h = int64(*req.Height)
					}
					lb, ok := chain[h]
					if !ok {
						return nil, fmt.Errorf("light block %d not found", h)
					}
					return &coretypes.ResultCommit{
						SignedHeader:    *lb.SignedHeader,
						CanonicalCommit: true,
					}, nil
				}),
				"validators": rpcserver.NewRPCFunc(func(_ context.Context, req *coretypes.RequestValidators) (*coretypes.ResultValidators, error) {
					var h int64
					if req.Height == nil || *req.Height == 0 {
						h = 9
					} else {
						h = int64(*req.Height)
					}
					lb, ok := chain[h]
					if !ok {
						return nil, fmt.Errorf("validator set %d not found", h)
					}
					valSet := lb.ValidatorSet
					thPubKey := valSet.ThresholdPublicKey
					quorumHash := valSet.QuorumHash
					return &coretypes.ResultValidators{
						BlockHeight:        h,
						Validators:         valSet.Validators,
						Count:              len(valSet.Validators),
						Total:              len(valSet.Validators),
						ThresholdPublicKey: &thPubKey,
						QuorumType:         valSet.QuorumType,
						QuorumHash:         &quorumHash,
					}, nil
				}),
				"consensus_params": rpcserver.NewRPCFunc(func(_ context.Context, req *coretypes.RequestConsensusParams) (*coretypes.ResultConsensusParams, error) {
					h := int64(9)
					if req.Height != nil {
						h = int64(*req.Height)
					}
					return &coretypes.ResultConsensusParams{
						BlockHeight:     h,
						ConsensusParams: *types.DefaultConsensusParams(),
					}, nil
				}),
			}
			rpcserver.RegisterRPCFuncs(mux, routes, log.NewNopLogger())
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			return srv
		}

		srv1 := newLightRPCServer()
		srv2 := newLightRPCServer()

		sp, err := NewRPCStateProvider(
			ctx,
			factory.DefaultTestChainID,
			1,
			[]string{srv1.URL, srv2.URL},
			log.NewNopLogger(),
			dashCoreClient,
		)
		require.NoError(t, err)

		actx, acancel := context.WithTimeout(ctx, 5*time.Second)
		defer acancel()
		assertRestoredPrepareProposal(t, actx, sp, chain)
	})
}

func TestReactorLightBlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Before Start, LightBlock reports that the dispatcher is not started.
	unstarted := &Reactor{}
	_, err := unstarted.LightBlock(ctx, 1, "peer1")
	require.ErrorContains(t, err, "not started")

	rts := setup(ctx, t, nil, nil, nil, 4)
	peer := types.NodeID(genPeerIDs(1)[0])
	chain := buildLightBlockChain(ctx, t, 1, 3, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), rts.privVal)

	closeCh := make(chan struct{})
	defer close(closeCh)
	go handleLightBlockRequests(ctx, t, chain, rts.blockOutCh, rts.blockInCh, closeCh, 0, 1)

	lb, err := rts.reactor.LightBlock(ctx, 2, peer)
	require.NoError(t, err)
	require.NotNil(t, lb)
	require.Equal(t, int64(2), lb.Height)
	require.Equal(t, chain[2].Hash(), lb.Hash())

	// A height the peer does not hold returns (nil, nil).
	missing, err := rts.reactor.LightBlock(ctx, 99, peer)
	require.NoError(t, err)
	require.Nil(t, missing)
}

// A light block response without a signed header reaches the caller, which
// judges it, instead of leaving it to time out.
func TestReactorLightBlockResponseWithoutHeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rts := setup(ctx, t, nil, nil, nil, 4)
	peer := types.NodeID(genPeerIDs(1)[0])
	go func() {
		select {
		case <-rts.blockOutCh:
			sendMsgToChan(ctx, rts.blockInCh, newLBMessage(peer, &tmproto.LightBlock{}))
		case <-ctx.Done():
		}
	}()

	lb, err := rts.reactor.LightBlock(ctx, 2, peer)
	require.NoError(t, err)
	require.NotNil(t, lb)
	require.Nil(t, lb.SignedHeader)
}
