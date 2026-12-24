package node

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	"github.com/google/orderedcode"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abcimocks "github.com/dashpay/tenderdash/abci/client/mocks"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/dash/quorum"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/evidence"
	"github.com/dashpay/tenderdash/internal/mempool"
	mempoolmocks "github.com/dashpay/tenderdash/internal/mempool/mocks"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/proxy"
	"github.com/dashpay/tenderdash/internal/pubsub"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	"github.com/dashpay/tenderdash/internal/state/indexer/sink"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/log"
	tmnet "github.com/dashpay/tenderdash/libs/net"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	"github.com/dashpay/tenderdash/libs/service"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	tmstate "github.com/dashpay/tenderdash/proto/tendermint/state"
	rpchttp "github.com/dashpay/tenderdash/rpc/client/http"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"
)

func TestNodeStartStop(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)

	ctx, bcancel := context.WithCancel(context.Background())
	defer bcancel()

	logger := log.NewTestingLogger(t)
	// create & start node
	ns, err := newDefaultNode(ctx, cfg, logger)
	require.NoError(t, err)

	n, ok := ns.(*nodeImpl)
	require.True(t, ok)

	// the state sync reactor must be wired into the RPC environment, so that
	// the /status endpoint reports state sync metrics instead of zeros
	require.NotNil(t, n.RPCEnvironment().StateSyncMetricer,
		"statesync reactor is not wired into the RPC env as StateSyncMetricer")

	t.Cleanup(func() {
		bcancel()
		n.Wait()
	})
	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	require.NoError(t, n.Start(ctx))
	// wait for the node to produce a block
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	blocksSub, err := n.EventBus().SubscribeWithArgs(tctx, pubsub.SubscribeArgs{
		ClientID: "node_test",
		Query:    types.EventQueryNewBlock,
		Limit:    1000,
	})
	require.NoError(t, err)
	_, err = blocksSub.Next(tctx)
	require.NoError(t, err, "waiting for event")

	// check if we can read node ID of this node
	va, err := types.ParseValidatorAddress(cfg.P2P.ListenAddress)
	assert.NoError(t, err)
	nodeAddress, err := quorum.NewTCPNodeIDResolver().Resolve(va)
	assert.Equal(t, n.nodeInfo.ID(), nodeAddress.NodeID)
	assert.NoError(t, err)

	cancel()  // stop the subscription context
	bcancel() // stop the base context
	n.Wait()

	require.False(t, n.IsRunning(), "node must shut down")
}

func TestNodeAsyncBroadcastLifecycleWithoutListener(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	cfg.RPC.ListenAddress = ""
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ns, err := newDefaultNode(ctx, cfg, log.NewNopLogger())
	require.NoError(t, err)
	n := ns.(*nodeImpl)
	mp := mempoolmocks.NewMempool(t)
	entered := make(chan struct{})
	finished := make(chan struct{})
	mp.EXPECT().CheckTx(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, _ types.Tx, _ func(*abci.ResponseCheckTx), _ mempool.TxInfo) error {
			close(entered)
			<-ctx.Done()
			close(finished)
			return ctx.Err()
		}).Once()
	mp.EXPECT().CheckWitness(mock.Anything, mock.Anything).Return(nil).Maybe()
	n.rpcEnv.Mempool = mp
	t.Cleanup(func() {
		cancel()
		n.Wait()
	})
	require.NoError(t, n.Start(ctx))
	res, err := n.RPCEnvironment().BroadcastTxAsync(t.Context(), &coretypes.RequestBroadcastTx{Tx: types.Tx("tx")})
	require.NoError(t, err)
	require.NotNil(t, res)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("CheckTx did not start")
	}
	cancel()
	n.Wait()
	select {
	case <-finished:
	default:
		t.Fatal("node stopped without draining its async broadcast")
	}
	_, err = n.RPCEnvironment().BroadcastTxAsync(t.Context(), &coretypes.RequestBroadcastTx{Tx: types.Tx("stopped")})
	require.ErrorIs(t, err, context.Canceled)
}

// TestNodeFullModeRequiresCoreRPCHost ensures that constructing a full node
// without a Dash Core RPC host fails with a descriptive error (instead of
// panicking) and does not leak resources: the config is validated before any
// databases or event sinks are opened.
func TestNodeFullModeRequiresCoreRPCHost(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)

	cfg.Mode = config.ModeFull
	cfg.PrivValidator.CoreRPCHost = ""

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewTestingLogger(t)

	dirEntries := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	before := dirEntries(cfg.DBDir())

	ns, err := newDefaultNode(ctx, cfg, logger)
	require.Error(t, err)
	require.Nil(t, ns)
	require.Contains(t, err.Error(), "core-rpc-host")

	// the check must run before any resources are opened: the data directory
	// must be untouched (no block/state store DBs were created) ...
	require.Equal(t, before, dirEntries(cfg.DBDir()),
		"constructor must not open databases before config validation")

	// ... and a retry must fail with the same config error, not a DB-lock
	// error from handles leaked by the first attempt
	ns, err = newDefaultNode(ctx, cfg, logger)
	require.Error(t, err)
	require.Nil(t, ns)
	require.Contains(t, err.Error(), "core-rpc-host")
}

func getTestNode(ctx context.Context, t *testing.T, conf *config.Config, logger log.Logger) *nodeImpl {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ns, err := newDefaultNode(ctx, conf, logger)
	require.NoError(t, err)

	n, ok := ns.(*nodeImpl)
	require.True(t, ok)

	t.Cleanup(func() {
		cancel()
		if n.IsRunning() {
			ns.Wait()
		}
	})

	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	return n
}

func TestNodeDelayedStart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)
	now := tmtime.Now()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()

	// create & start node
	n := getTestNode(ctx, t, cfg, logger)
	n.GenesisDoc().GenesisTime = now.Add(2 * time.Second)

	require.NoError(t, n.Start(ctx))

	startTime := tmtime.Now()
	assert.Equal(t, true, startTime.After(n.GenesisDoc().GenesisTime))
}

func TestGetRouterConfigAllowlistOnlyFilters(t *testing.T) {
	cfg := config.TestConfig()
	cfg.P2P.AllowlistOnly = true

	id1 := types.NodeID(strings.Repeat("a", 40))
	id2 := types.NodeID(strings.Repeat("b", 40))
	id3 := types.NodeID(strings.Repeat("c", 40))

	cfg.P2P.PersistentPeers = fmt.Sprintf("tcp://%s@127.0.0.1:26656", id1)
	cfg.P2P.BootstrapPeers = fmt.Sprintf("tcp://%s@127.0.0.2:26656", id2)

	opts, err := getRouterConfig(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, opts.FilterPeerByID)

	require.NoError(t, opts.FilterPeerByID(context.Background(), id1))
	require.NoError(t, opts.FilterPeerByID(context.Background(), id2))
	require.Error(t, opts.FilterPeerByID(context.Background(), id3))
}

func TestGetRouterConfigAllowlistOnlyAcceptsOnlyNodeIDs(t *testing.T) {
	cfg := config.TestConfig()
	cfg.P2P.AllowlistOnly = true

	id1 := types.NodeID(strings.Repeat("a", 40))
	cfg.P2P.PersistentPeers = fmt.Sprintf("tcp:%s", id1)

	opts, err := getRouterConfig(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, opts.FilterPeerByID)

	require.NoError(t, opts.FilterPeerByID(context.Background(), id1))
	require.Error(t, opts.FilterPeerByID(context.Background(), types.NodeID(strings.Repeat("b", 40))))
}

// TestGetRouterConfigFilterPeerByIP is a regression test for GO-004 / SEC MEDIUM:
// PR #1248 silently dropped the ABCI IP-based peer filter (opts.FilterPeerByIP).
// This test ensures the option is wired when FilterPeers is enabled with an app
// client, and that the closure queries the correct ABCI path.
func TestGetRouterConfigFilterPeerByIP(t *testing.T) {
	t.Run("non-nil when FilterPeers enabled with app client", func(t *testing.T) {
		cfg := config.TestConfig()
		cfg.FilterPeers = true

		appClient := abcimocks.NewClient(t)
		opts, err := getRouterConfig(cfg, appClient)
		require.NoError(t, err)
		require.NotNil(t, opts.FilterPeerByIP,
			"FilterPeerByIP must be non-nil when FilterPeers=true and app client is provided")
	})

	t.Run("nil when FilterPeers disabled", func(t *testing.T) {
		cfg := config.TestConfig()
		cfg.FilterPeers = false

		opts, err := getRouterConfig(cfg, nil)
		require.NoError(t, err)
		require.Nil(t, opts.FilterPeerByIP,
			"FilterPeerByIP must be nil when FilterPeers=false")
	})

	t.Run("nil when app client is nil even with FilterPeers enabled", func(t *testing.T) {
		cfg := config.TestConfig()
		cfg.FilterPeers = true

		opts, err := getRouterConfig(cfg, nil)
		require.NoError(t, err)
		require.Nil(t, opts.FilterPeerByIP,
			"FilterPeerByIP must be nil when app client is nil")
	})

	t.Run("closure accepts peer on OK ABCI response", func(t *testing.T) {
		cfg := config.TestConfig()
		cfg.FilterPeers = true

		ip := net.ParseIP("192.0.2.1")
		port := uint16(26656)
		expectedPath := fmt.Sprintf("/p2p/filter/addr/%s",
			net.JoinHostPort(ip.String(), strconv.Itoa(int(port))))

		appClient := abcimocks.NewClient(t)
		appClient.EXPECT().
			Query(mock.Anything, mock.MatchedBy(func(req *abci.RequestQuery) bool {
				return req.Path == expectedPath
			})).
			Return(&abci.ResponseQuery{Code: abci.CodeTypeOK}, nil)

		opts, err := getRouterConfig(cfg, appClient)
		require.NoError(t, err)
		require.NotNil(t, opts.FilterPeerByIP)

		require.NoError(t, opts.FilterPeerByIP(context.Background(), ip, port),
			"peer with OK ABCI response should be accepted")
	})

	t.Run("closure rejects peer on non-OK ABCI response", func(t *testing.T) {
		cfg := config.TestConfig()
		cfg.FilterPeers = true

		ip := net.ParseIP("192.0.2.2")
		port := uint16(26656)
		expectedPath := fmt.Sprintf("/p2p/filter/addr/%s",
			net.JoinHostPort(ip.String(), strconv.Itoa(int(port))))

		appClient := abcimocks.NewClient(t)
		appClient.EXPECT().
			Query(mock.Anything, mock.MatchedBy(func(req *abci.RequestQuery) bool {
				return req.Path == expectedPath
			})).
			Return(&abci.ResponseQuery{Code: 1, Log: "banned"}, nil)

		opts, err := getRouterConfig(cfg, appClient)
		require.NoError(t, err)
		require.NotNil(t, opts.FilterPeerByIP)

		require.Error(t, opts.FilterPeerByIP(context.Background(), ip, port),
			"peer with non-OK ABCI response should be rejected")
	})

	t.Run("closure propagates ABCI query error", func(t *testing.T) {
		cfg := config.TestConfig()
		cfg.FilterPeers = true

		ip := net.ParseIP("192.0.2.3")
		port := uint16(26656)

		appClient := abcimocks.NewClient(t)
		appClient.EXPECT().
			Query(mock.Anything, mock.Anything).
			Return(nil, errors.New("abci transport error"))

		opts, err := getRouterConfig(cfg, appClient)
		require.NoError(t, err)
		require.NotNil(t, opts.FilterPeerByIP)

		require.Error(t, opts.FilterPeerByIP(context.Background(), ip, port),
			"ABCI query error should propagate as rejection")
	})
}

func TestNodeSetAppVersion(t *testing.T) {
	t.Run("default_app", func(t *testing.T) {
		cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "_"))
		require.NoError(t, err)
		cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
		cfg.RPC.ListenAddress = ""

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		logger := log.NewNopLogger()

		// create node
		n := getTestNode(ctx, t, cfg, logger)

		require.NoError(t, n.Start(ctx))

		// default config uses the kvstore app
		appVersion := kvstore.ProtocolVersion

		// Node info reports the app version from the handshake alongside the
		// node's P2P and block protocol versions.
		assert.Equal(t, appVersion, n.nodeInfo.ProtocolVersion.App)
		assert.Equal(t, uint64(12), n.nodeInfo.ProtocolVersion.P2P)
		assert.Equal(t, uint64(14), n.nodeInfo.ProtocolVersion.Block)

		cancel()
		n.Wait()
	})

	t.Run("restart_with_updated_app_version", func(t *testing.T) {
		// GoLevelDB may wait a full second to drain its memory pool after close.
		t.Cleanup(leaktest.CheckTimeout(t, 5*time.Second))

		const (
			appVersionA uint64 = 7
			appVersionB uint64 = 11
		)

		cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "_"))
		require.NoError(t, err)
		cfg.DBBackend = "goleveldb"
		cfg.Consensus.CreateEmptyBlocks = false
		cfg.Consensus.CreateEmptyBlocksInterval = 0
		cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
		cfg.RPC.ListenAddress = ""

		logger := log.NewNopLogger()
		kvCfg := kvstore.DefaultConfig(cfg.DBDir())
		require.Equal(t, uint64(1), kvCfg.PersistInterval)

		var storedMeta *types.BlockMeta

		// Start with application version A and commit one block to persistent storage.
		func() {
			app, err := kvstore.NewPersistentApp(
				kvCfg,
				kvstore.WithLogger(logger.With("module", "kvstore")),
				kvstore.WithAppVersion(appVersionA),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, app.Close()) }()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			ns, err := New(ctx, cfg, logger, abciclient.NewLocalClient(logger, app), nil)
			require.NoError(t, err)
			n := ns.(*nodeImpl)
			defer func() { cancel(); n.Wait(); n.OnDrain() }()

			require.NoError(t, n.Start(ctx))
			assert.Equal(t, appVersionA, n.nodeInfo.ProtocolVersion.App)

			require.Eventually(t, func() bool {
				st, err := n.stateStore.Load()
				return err == nil && st.LastBlockHeight >= 1
			}, 10*time.Second, 10*time.Millisecond)

			storedHeight := n.blockStore.Height()
			require.Equal(t, int64(1), storedHeight)
			storedMeta = n.blockStore.LoadBlockMeta(storedHeight)
			require.NotNil(t, storedMeta)
			require.Equal(t, appVersionA, storedMeta.Header.Version.App)
			require.NotEmpty(t, storedMeta.BlockID.Hash)
		}()

		// Restart against the same persisted store with an application
		// advertising version B in ABCI Info.
		rpcPort, err := tmnet.GetFreePort()
		require.NoError(t, err)
		cfg.RPC.ListenAddress = fmt.Sprintf("tcp://127.0.0.1:%d", rpcPort)

		func() {
			app, err := kvstore.NewPersistentApp(
				kvCfg,
				kvstore.WithLogger(logger.With("module", "kvstore")),
				kvstore.WithAppVersion(appVersionB),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, app.Close()) }()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			ns, err := New(ctx, cfg, logger, abciclient.NewLocalClient(logger, app), nil)
			require.NoError(t, err)
			n := ns.(*nodeImpl)
			defer func() { cancel(); n.Wait(); n.OnDrain() }()

			require.Equal(t, storedMeta.Header.Height, n.initialState.LastBlockHeight, "restart must load persisted state")
			require.NoError(t, n.Start(ctx))

			httpClient := &http.Client{
				Transport: &http.Transport{DisableKeepAlives: true},
			}
			defer httpClient.CloseIdleConnections()

			rpcClient, err := rpchttp.NewWithClient(cfg.RPC.ListenAddress, httpClient)
			require.NoError(t, err)

			reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
			defer reqCancel()

			status, err := rpcClient.Status(reqCtx)
			require.NoError(t, err)

			require.Equal(t, storedMeta.Header.Height, status.SyncInfo.LatestBlockHeight)
			require.Equal(t, storedMeta.BlockID.Hash, status.SyncInfo.LatestBlockHash)
			assert.Equal(t, appVersionB, status.NodeInfo.ProtocolVersion.App)
			assert.Equal(t, appVersionA, status.SyncInfo.LatestAppVersion)
		}()
	})
}

type recordingPrepareProposalApp struct {
	abci.Application
	mu   sync.Mutex
	reqs []*abci.RequestPrepareProposal
}

func (a *recordingPrepareProposalApp) PrepareProposal(
	ctx context.Context,
	req *abci.RequestPrepareProposal,
) (*abci.ResponsePrepareProposal, error) {
	reqCopy := *req
	if req.Version != nil {
		v := *req.Version
		reqCopy.Version = &v
	}
	a.mu.Lock()
	a.reqs = append(a.reqs, &reqCopy)
	a.mu.Unlock()
	return a.Application.PrepareProposal(ctx, req)
}

func (a *recordingPrepareProposalApp) requestAtHeight(height int64) (*abci.RequestPrepareProposal, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, req := range a.reqs {
		if req.Height == height {
			return req, true
		}
	}
	return nil, false
}

// TestNodePrepareProposalVersionAppAcrossRestart verifies end-to-end that:
//   - a stale nonzero app version persisted in a legacy height-0 store and a
//     nonzero handshake ResponseInfo.AppVersion do not leak into height 1's
//     RequestPrepareProposal.Version.App (must be 0), and
//   - after committing block 1 with version A and restarting with an app
//     advertising version B, height 2's RequestPrepareProposal.Version.App
//     conveys block 1's committed Header.Version.App (A) while NodeInfo and
//     ProposedAppVersion reflect handshake Info (B).
func TestNodePrepareProposalVersionAppAcrossRestart(t *testing.T) {
	t.Cleanup(leaktest.CheckTimeout(t, 5*time.Second))

	const (
		staleLegacyAppVersion uint64 = 99
		appVersionA           uint64 = 7
		appVersionB           uint64 = 11
	)

	cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "_"))
	require.NoError(t, err)
	cfg.DBBackend = "goleveldb"
	cfg.Consensus.CreateEmptyBlocks = false
	cfg.Consensus.CreateEmptyBlocksInterval = 0
	cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
	cfg.RPC.ListenAddress = ""

	logger := log.NewNopLogger()
	kvCfg := kvstore.DefaultConfig(cfg.DBDir())
	require.Equal(t, uint64(1), kvCfg.PersistInterval)

	// Seed state.db with a legacy height-0 state carrying a stale nonzero
	// Version.Consensus.App (as older releases saved after Handshake/InitChain).
	func() {
		genState, err := sm.MakeGenesisStateFromFile(cfg.GenesisFile())
		require.NoError(t, err)
		stateDB, err := dbm.NewDB("state", dbm.BackendType(cfg.DBBackend), cfg.DBDir())
		require.NoError(t, err)
		defer func() { require.NoError(t, stateDB.Close()) }()

		stateStore := sm.NewStore(stateDB)
		require.NoError(t, stateStore.Save(genState))

		key, err := orderedcode.Append(nil, int64(8)) // prefixState in internal/state/store.go
		require.NoError(t, err)
		raw, err := stateDB.Get(key)
		require.NoError(t, err)
		require.NotEmpty(t, raw)

		var pb tmstate.State
		require.NoError(t, pb.Unmarshal(raw))
		require.Equal(t, genState.ChainID, pb.ChainID)
		require.Zero(t, pb.LastBlockHeight)

		pb.Version.Consensus.App = staleLegacyAppVersion
		patched, err := pb.Marshal()
		require.NoError(t, err)
		require.NoError(t, stateDB.SetSync(key, patched))
	}()

	// Run 1: start with app version A, commit block 1, inspect height-1 RequestPrepareProposal.
	func() {
		baseApp, err := kvstore.NewPersistentApp(
			kvCfg,
			kvstore.WithLogger(logger.With("module", "kvstore")),
			kvstore.WithAppVersion(appVersionA),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, baseApp.Close()) }()

		recApp := &recordingPrepareProposalApp{Application: baseApp}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		ns, err := New(ctx, cfg, logger, abciclient.NewLocalClient(logger, recApp), nil)
		require.NoError(t, err)
		n := ns.(*nodeImpl)
		defer func() { cancel(); n.Wait(); n.OnDrain() }()

		require.NoError(t, n.Start(ctx))
		assert.Equal(t, appVersionA, n.nodeInfo.ProtocolVersion.App)

		require.Eventually(t, func() bool {
			st, err := n.stateStore.Load()
			return err == nil && st.LastBlockHeight >= 1
		}, 10*time.Second, 10*time.Millisecond)

		req1, ok := recApp.requestAtHeight(1)
		require.True(t, ok, "height 1 PrepareProposal request must be captured")
		require.NotNil(t, req1.Version)
		assert.Equal(t, version.BlockProtocol, req1.Version.Block)
		assert.Zero(t, req1.Version.App, "initial height must convey 0 despite stale height-0 state and handshake Info")
		assert.Equal(t, appVersionA, req1.ProposedAppVersion)

		meta1 := n.blockStore.LoadBlockMeta(1)
		require.NotNil(t, meta1)
		require.Equal(t, appVersionA, meta1.Header.Version.App)
	}()

	// Run 2: restart against the same persisted store with an app advertising
	// version B, allow height 2 to be proposed, and inspect height-2 RequestPrepareProposal.
	cfg.Consensus.CreateEmptyBlocks = true

	func() {
		baseApp, err := kvstore.NewPersistentApp(
			kvCfg,
			kvstore.WithLogger(logger.With("module", "kvstore")),
			kvstore.WithAppVersion(appVersionB),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, baseApp.Close()) }()

		recApp := &recordingPrepareProposalApp{Application: baseApp}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		ns, err := New(ctx, cfg, logger, abciclient.NewLocalClient(logger, recApp), nil)
		require.NoError(t, err)
		n := ns.(*nodeImpl)
		defer func() { cancel(); n.Wait(); n.OnDrain() }()

		require.Equal(t, int64(1), n.initialState.LastBlockHeight, "restart must load persisted state")
		require.NoError(t, n.Start(ctx))
		assert.Equal(t, appVersionB, n.nodeInfo.ProtocolVersion.App)

		require.Eventually(t, func() bool {
			st, err := n.stateStore.Load()
			return err == nil && st.LastBlockHeight >= 2
		}, 10*time.Second, 10*time.Millisecond)

		req2, ok := recApp.requestAtHeight(2)
		require.True(t, ok, "height 2 PrepareProposal request must be captured after restart")
		require.NotNil(t, req2.Version)
		assert.Equal(t, version.BlockProtocol, req2.Version.Block)
		assert.Equal(t, appVersionA, req2.Version.App, "height 2 after restart must convey block 1 committed Header.Version.App")
		assert.Equal(t, appVersionB, req2.ProposedAppVersion)
	}()
}

// A seed runs no application, so it reports application version 0.
func TestSeedNodeInfoReportsNoAppVersion(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "seed_node_info_app_version")
	require.NoError(t, err)
	cfg.Mode = config.ModeSeed
	genDoc := &types.GenesisDoc{ChainID: "seed-node-info-app-version"}
	state := sm.State{Version: sm.InitStateVersion}

	nodeInfo, err := makeSeedNodeInfo(cfg, types.GenNodeKey(), genDoc, state)
	require.NoError(t, err)
	assert.Equal(t, version.BlockProtocol, nodeInfo.ProtocolVersion.Block)
	assert.Zero(t, nodeInfo.ProtocolVersion.App)
}

// create a proposal block using real and full
// mempool and evidence pool and validate it.
func TestCreateProposalBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)

	logger := log.NewNopLogger()

	app, err := kvstore.NewMemoryApp(
		kvstore.WithLogger(logger.With("module", "kvstore")),
	)
	require.NoError(t, err)
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err = proxyApp.Start(ctx)
	require.NoError(t, err)

	const height int64 = 1
	state, stateDB, privVals := state(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	maxBytes := 16568
	var partSize uint32 = 256
	maxEvidenceBytes := int64(maxBytes / 2)
	state.ConsensusParams.Block.MaxBytes = int64(maxBytes)
	state.ConsensusParams.Evidence.MaxBytes = maxEvidenceBytes
	proposer := state.Validators.GetByIndex(0)

	mp := mempool.NewTxMempool(
		logger.With("module", "mempool"),
		cfg.Mempool,
		proxyApp,
	)

	// Make EvidencePool
	evidenceDB := dbm.NewMemDB()
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	evidencePool := evidence.NewPool(logger, evidenceDB, stateStore, blockStore, evidence.NopMetrics(), nil)

	// fill the evidence pool with more evidence
	// than can fit in a block
	var currentBytes int64
	for currentBytes <= maxEvidenceBytes {
		ev, err := types.NewMockDuplicateVoteEvidenceWithValidator(ctx,
			height,
			time.Now(),
			privVals[0],
			"test-chain",
			state.Validators.QuorumType,
			state.Validators.QuorumHash,
		)
		require.NoError(t, err)
		currentBytes += int64(len(ev.Bytes()))
		evidencePool.ReportConflictingVotes(ev.VoteA, ev.VoteB)
	}

	evList, size := evidencePool.PendingEvidence(state.ConsensusParams.Evidence.MaxBytes)
	require.Less(t, size, state.ConsensusParams.Evidence.MaxBytes+1)
	evData := types.EvidenceList(evList)
	require.EqualValues(t, size, evData.ByteSize())

	// fill the mempool with more txs
	// than can fit in a block
	txLength := 100
	for i := 0; i <= maxBytes/txLength; i++ {
		tx := tmrand.Bytes(txLength)
		err := mp.CheckTx(ctx, tx, nil, mempool.TxInfo{})
		assert.NoError(t, err)
	}

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evidencePool,
		blockStore,
		eventBus,
	)

	proposedAppVersion := uint64(1)
	commit := types.NewCommit(height-1, 0, types.BlockID{}, nil, nil)
	block, _, _, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		0,
		state,
		commit, nil,
		proposer.ProTxHash,
		proposedAppVersion,
	)
	require.NoError(t, err)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.Less(t, partSet.ByteSize(), int64(maxBytes))

	partSetFromHeader := types.NewPartSetFromHeader(partSet.Header())
	for partSetFromHeader.Count() < partSetFromHeader.Total() {
		added, err := partSetFromHeader.AddPart(partSet.GetPart(int(partSetFromHeader.Count())))
		require.NoError(t, err)
		require.True(t, added)
	}
	assert.EqualValues(t, partSetFromHeader.ByteSize(), partSet.ByteSize())

	err = blockExec.ValidateBlock(ctx, state, block, types.VerifiedCommit{})
	assert.NoError(t, err)

	assert.EqualValues(t, block.Header.ProposedAppVersion, proposedAppVersion)
}

func TestMaxTxsProposalBlockSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)

	logger := log.NewNopLogger()

	app, err := kvstore.NewMemoryApp(
		kvstore.WithLogger(logger.With("module", "kvstore")),
	)
	require.NoError(t, err)
	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err = proxyApp.Start(ctx)
	require.NoError(t, err)

	const height int64 = 1
	state, stateDB, _ := state(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	const maxBytes int64 = 16384
	const partSize uint32 = 256
	state.ConsensusParams.Block.MaxBytes = maxBytes
	proposer := state.Validators.GetByIndex(0)

	// Make Mempool

	mp := mempool.NewTxMempool(
		logger.With("module", "mempool"),
		cfg.Mempool,
		proxyApp,
	)

	// fill the mempool with one txs just below the maximum size
	maxDataBytes, err := types.MaxDataBytesNoEvidence(maxBytes)
	require.NoError(t, err)
	txLength := int(maxDataBytes)
	tx := tmrand.Bytes(txLength - 4) // to account for the varint
	err = mp.CheckTx(ctx, tx, nil, mempool.TxInfo{})
	assert.NoError(t, err)

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	commit := types.NewCommit(height-1, 0, types.BlockID{}, nil, nil)
	block, _, _, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		0,
		state,
		commit, nil,
		proposer.ProTxHash,
		0,
	)
	require.NoError(t, err)

	pb, err := block.ToProto()
	require.NoError(t, err)
	assert.Less(t, int64(pb.Size()), maxBytes)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.EqualValues(t, partSet.ByteSize(), int64(pb.Size()))
}

func TestMaxProposalBlockSize(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)

	logger := log.NewNopLogger()

	app, err := kvstore.NewMemoryApp(
		kvstore.WithLogger(logger.With("module", "kvstore")),
		kvstore.WithState(math.MaxInt64-1, nil),
		kvstore.WithAppVersion(math.MaxUint64),
	)
	require.NoError(t, err)

	cc := abciclient.NewLocalClient(logger, app)
	proxyApp := proxy.New(cc, logger, proxy.NopMetrics())
	err = proxyApp.Start(ctx)
	require.NoError(t, err)

	state, stateDB, _ := state(t, 100, 1)

	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	const maxBytes int64 = 1024 * 1024 * 2
	state.ConsensusParams.Block.MaxBytes = maxBytes
	state.LastCoreChainLockedBlockHeight = math.MaxUint32 - 1
	proposer := state.Validators.GetByIndex(0)

	// Make Mempool
	mp := mempool.NewTxMempool(
		logger.With("module", "mempool"),
		cfg.Mempool,
		proxyApp,
	)

	// fill the mempool with one txs just below the maximum size
	txLength := cfg.Mempool.MaxTxBytes - 6
	tx := tmrand.Bytes(txLength) // to account for the varint
	err = mp.CheckTx(ctx, tx, nil, mempool.TxInfo{})
	assert.NoError(t, err)
	// now produce more txs than what a normal block can hold with 10 smaller txs
	// At the end of the test, only the single big tx should be added
	for i := 0; i < 10; i++ {
		tx := tmrand.Bytes(10)
		err = mp.CheckTx(ctx, tx, nil, mempool.TxInfo{})
		assert.NoError(t, err)
	}

	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
	)

	blockID := types.BlockID{
		Hash: crypto.Checksum([]byte("blockID_hash")),
		PartSetHeader: types.PartSetHeader{
			Total: math.MaxInt32,
			Hash:  crypto.Checksum([]byte("blockID_part_set_header_hash")),
		},
		StateID: types.RandStateID().Hash(),
	}

	// save the updated validator set for use by the block executor.
	state.LastBlockHeight = math.MaxInt64 - 2
	state.LastHeightValidatorsChanged = math.MaxInt64 - 1
	require.NoError(t, stateStore.Save(state))

	timestamp := time.Date(math.MaxInt64, 0, 0, 0, 0, 0, math.MaxInt64, time.UTC)
	// change state in order to produce the largest accepted header
	state.LastBlockID = blockID
	state.LastBlockHeight = math.MaxInt64 - 2
	state.LastBlockTime = timestamp
	state.LastResultsHash = crypto.Checksum([]byte("last_results_hash"))
	state.LastAppHash = crypto.Checksum([]byte("app_hash"))
	state.Version.Consensus.Block = math.MaxInt64
	maxChainID := ""
	for i := 0; i < types.MaxChainIDLen; i++ {
		maxChainID += "𠜎"
	}
	state.ChainID = maxChainID

	commit := &types.Commit{
		Height:                  math.MaxInt64,
		Round:                   math.MaxInt32,
		BlockID:                 blockID,
		QuorumHash:              crypto.RandQuorumHash(),
		ThresholdBlockSignature: crypto.CRandBytes(bls12381.SignatureSize),
	}

	block, _, _, err := blockExec.CreateProposalBlock(
		ctx,
		math.MaxInt64,
		0,
		state,
		commit, nil,
		proposer.ProTxHash,
		math.MaxUint64,
	)
	require.NoError(t, err)
	partSet, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	// this ensures that the header is at max size
	block.Header.Time = timestamp

	pb, err := block.ToProto()
	require.NoError(t, err)

	// require that the header and commit be the max possible size
	require.Equal(t, types.MaxHeaderBytes, int64(pb.Header.Size()))
	require.Equal(t, types.MaxCommitOverheadBytes, int64(pb.LastCommit.Size()))
	// make sure that the block is less than the max possible size
	assert.Equal(t, int64(1116+cfg.Mempool.MaxTxBytes), int64(pb.Size()))
	// because of the proto overhead we expect the part set bytes to be equal or
	// less than the pb block size
	assert.LessOrEqual(t, partSet.ByteSize(), int64(pb.Size()))

}

func TestNodeNewSeedNode(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	cfg.Mode = config.ModeSeed
	defer os.RemoveAll(cfg.RootDir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodeKey, err := types.LoadOrGenNodeKey(cfg.NodeKeyFile())
	require.NoError(t, err)

	logger := log.NewNopLogger()

	ns, err := makeSeedNode(
		ctx,
		logger,
		cfg,
		config.DefaultDBProvider,
		nodeKey,
		defaultGenesisDocProviderFunc(cfg),
	)
	t.Cleanup(ns.Wait)
	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	require.NoError(t, err)
	n, ok := ns.(*seedNodeImpl)
	require.True(t, ok)

	err = n.Start(ctx)
	require.NoError(t, err)
	assert.True(t, n.pexReactor.IsRunning())

	cancel()
	n.Wait()

	assert.False(t, n.pexReactor.IsRunning())
}

func TestNodeSetEventSink(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := log.NewNopLogger()

	setupTest := func(t *testing.T, _conf *config.Config) []indexer.EventSink {
		eventBus := eventbus.NewDefault(logger.With("module", "events"))
		require.NoError(t, eventBus.Start(ctx))

		t.Cleanup(eventBus.Wait)
		genDoc, err := types.GenesisDocFromFile(cfg.GenesisFile())
		require.NoError(t, err)

		eventSinks, err := sink.EventSinksFromConfig(cfg, config.DefaultDBProvider, genDoc.ChainID)
		require.NoError(t, err)

		return eventSinks
	}
	cleanup := func(ns service.Service) func() {
		return func() {
			n, ok := ns.(*nodeImpl)
			if !ok {
				return
			}
			if n == nil {
				return
			}
			if !n.IsRunning() {
				return
			}
			cancel()
			n.Wait()
		}
	}

	eventSinks := setupTest(t, cfg)
	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.KV, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"null"}
	eventSinks = setupTest(t, cfg)

	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.NULL, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"null", "kv"}
	eventSinks = setupTest(t, cfg)

	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.NULL, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"kvv"}
	ns, err := newDefaultNode(ctx, cfg, logger)
	assert.Nil(t, ns)
	assert.Contains(t, err.Error(), "unsupported event sink type")
	t.Cleanup(cleanup(ns))

	cfg.TxIndex.Indexer = []string{}
	eventSinks = setupTest(t, cfg)

	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.NULL, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"psql"}
	ns, err = newDefaultNode(ctx, cfg, logger)
	assert.Nil(t, ns)
	assert.Contains(t, err.Error(), "PostgreSQL event indexing has been removed")
	t.Cleanup(cleanup(ns))

	var e = errors.New("found duplicated sinks, please check the tx-index section in the config.toml")
	cfg.TxIndex.Indexer = []string{"null", "kv", "Kv"}
	ns, err = newDefaultNode(ctx, cfg, logger)
	require.Error(t, err)
	assert.Contains(t, err.Error(), e.Error())
	t.Cleanup(cleanup(ns))

	cfg.TxIndex.Indexer = []string{"Null", "kV", "kv", "nUlL"}
	ns, err = newDefaultNode(ctx, cfg, logger)
	require.Error(t, err)
	assert.Contains(t, err.Error(), e.Error())
	t.Cleanup(cleanup(ns))
}

func state(t *testing.T, nVals int, height int64) (sm.State, dbm.DB, []types.PrivValidator) {
	t.Helper()

	genDoc, privVals := factory.RandGenesisDoc(nVals, factory.ConsensusParams())
	s, _ := sm.MakeGenesisState(genDoc)

	// save validators to db for 2 heights
	stateDB := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, stateDB.Close()) })

	stateStore := sm.NewStore(stateDB)
	require.NoError(t, stateStore.Save(s))

	for i := 1; i < int(height); i++ {
		s.LastBlockHeight++
		s.LastValidators = s.Validators.Copy()
		require.NoError(t, stateStore.Save(s))
	}
	return s, stateDB, privVals
}

func TestLoadStateFromGenesis(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_ = loadStatefromGenesis(ctx, t)
}

func loadStatefromGenesis(_ctx context.Context, t *testing.T) sm.State {
	t.Helper()

	stateDB := dbm.NewMemDB()
	stateStore := sm.NewStore(stateDB)
	_, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)

	loadedState, err := stateStore.Load()
	require.NoError(t, err)
	require.True(t, loadedState.IsEmpty())

	genDoc, _ := factory.RandGenesisDoc(10, factory.ConsensusParams())

	state, err := loadStateFromDBOrGenesisDocProvider(
		stateStore,
		genDoc,
	)
	require.NoError(t, err)
	require.NotNil(t, state)

	return state
}

// TestConnectionLimitAppliesEverywhere pins that the validator, the peer manager and
// the listener createRouter builds enforce one limit. The transport reads 0 as
// unlimited, so a raw value reaching it leaves the listener accepting connections the
// peer manager will refuse.
func TestConnectionLimitAppliesEverywhere(t *testing.T) {
	defaultLimit := config.DefaultP2PConfig().MaxConnections
	for _, tc := range []struct {
		name       string
		configured uint16
		want       uint16
	}{
		{name: "zero uses the default", configured: 0, want: defaultLimit},
		{name: "explicit value", configured: 8, want: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cfg := config.DefaultConfig()
			cfg.P2P.MaxConnections = tc.configured

			t.Run("validator", func(t *testing.T) {
				cfg.P2P.MaxOutgoingConnections = tc.want
				require.NoError(t, cfg.P2P.ValidateBasic())
				cfg.P2P.MaxOutgoingConnections = tc.want + 1
				require.ErrorContains(t, cfg.P2P.ValidateBasic(), "max-outgoing-connections")
				cfg.P2P.MaxOutgoingConnections = 0
			})

			t.Run("peer manager", func(t *testing.T) {
				peerManager, closePeerManager, err := createPeerManager(ctx, cfg,
					func(*config.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil },
					types.NodeID(strings.Repeat("ff", 20)), p2p.NopMetrics(), log.NewNopLogger())
				require.NoError(t, err)
				defer func() { require.NoError(t, closePeerManager()) }()

				for i := range int(tc.want) {
					require.NoError(t, peerManager.Accepted(types.NodeID(fmt.Sprintf("%040x", i))),
						"connection %d is within the limit", i)
				}
				require.Error(t, peerManager.Accepted(types.NodeID(fmt.Sprintf("%040x", tc.want))),
					"the connection past the limit must be refused")
			})

			t.Run("listener", func(t *testing.T) {
				if runtime.GOOS != "linux" {
					t.Skip("dials from 127.0.0.0/8 source addresses, which only Linux routes by default")
				}

				port, err := tmnet.GetFreePort()
				require.NoError(t, err)
				cfg.P2P.ListenAddress = fmt.Sprintf("tcp://127.0.0.1:%d", port)

				nodeKey := types.GenNodeKey()
				peerManager, closePeerManager, err := createPeerManager(ctx, cfg,
					func(*config.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil },
					nodeKey.ID, p2p.NopMetrics(), log.NewNopLogger())
				require.NoError(t, err)
				defer func() { require.NoError(t, closePeerManager()) }()

				router, err := createRouter(log.NewNopLogger(), p2p.NopMetrics(),
					func() *types.NodeInfo { return &types.NodeInfo{NodeID: nodeKey.ID} },
					nodeKey, peerManager, cfg, nil)
				require.NoError(t, err)
				require.NoError(t, router.Start(ctx))
				defer router.Stop()

				// A distinct source address per connection keeps the per-IP connection
				// window from closing any of them. The server opens the handshake, so a
				// first byte proves that connection holds a listener slot.
				var conns []net.Conn
				defer func() {
					for _, conn := range conns {
						_ = conn.Close()
					}
				}()
				firstByte := func(source int) (int, error) {
					dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 1, byte(source)).To4()}}
					conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
					require.NoError(t, err)
					conns = append(conns, conn)
					require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
					return conn.Read(make([]byte, 1))
				}

				for i := 1; i <= int(tc.want); i++ {
					n, err := firstByte(i)
					require.NoError(t, err, "connection %d is within the limit", i)
					require.Equal(t, 1, n)
				}

				n, err := firstByte(int(tc.want) + 1)
				require.Zero(t, n, "the connection past the limit must be closed before any handshake")
				require.Error(t, err)
				require.False(t, os.IsTimeout(err), "the connection past the limit must be closed, not held: %v", err)
			})
		})
	}
}

func TestGetRouterConfigWiresMaxIncomingConnectionAttempts(t *testing.T) {
	cfg := config.TestConfig()
	cfg.P2P.MaxIncomingConnectionAttempts = 7

	opts, err := getRouterConfig(cfg, nil)
	require.NoError(t, err)
	require.Equal(t, uint(7), opts.MaxIncomingConnectionAttempts,
		"config max-incoming-connection-attempts must flow into RouterOptions")
}

func TestGetRouterConfigDisablesRecvQueueBytesWithRecvBudget(t *testing.T) {
	for _, budget := range []int64{0, 1 << 20} {
		cfg := config.TestConfig()
		cfg.P2P.RecvBudgetBytes = budget
		opts, err := getRouterConfig(cfg, nil)
		require.NoError(t, err)
		require.Equal(t, budget == 0, opts.RecvQueueBytesDisabled,
			"recv-budget-bytes = 0 must also disable the per-channel inbound byte caps")
	}
}

// TestInitDBsAppliesUnsafeNoFsyncOnlyWhenConfigured pins where the no-fsync
// policy enters the node: the block store built for the live node follows
// the config flag, and nothing else. Other tooling that opens the same
// databases builds its own stores and keeps durable writes.
func TestInitDBsAppliesUnsafeNoFsyncOnlyWhenConfigured(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		t.Run(strconv.FormatBool(unsafe), func(t *testing.T) {
			// the test root name feeds a temp dir pattern, so it cannot
			// contain the "/" a subtest name has
			cfg, err := config.ResetTestRoot(t.TempDir(), "TestInitDBsUnsafeNoFsync")
			require.NoError(t, err)
			cfg.UnsafeNoFsync = unsafe

			blockStore, _, closer, err := initDBs(cfg, config.DefaultDBProvider)
			require.NoError(t, err)
			t.Cleanup(func() { _ = closer() })

			require.Equal(t, unsafe, blockStore.UnsafeNoFsync())
		})
	}
}

func TestNodeStartRetryAfterRPCListenFailure(t *testing.T) {
	for _, multipleListeners := range []bool{false, true} {
		t.Run(fmt.Sprintf("multiple_listeners=%t", multipleListeners), func(t *testing.T) {

			cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "-"))
			require.NoError(t, err)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			cfg.RPC.ListenAddress = "tcp://" + listener.Addr().String()
			var firstAddress string
			if multipleListeners {
				first, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				firstAddress = first.Addr().String()
				cfg.RPC.ListenAddress = "tcp://" + firstAddress + "," + cfg.RPC.ListenAddress
				require.NoError(t, first.Close())
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ns, err := newDefaultNode(ctx, cfg, log.NewNopLogger())
			require.NoError(t, err)
			n := ns.(*nodeImpl)
			started := false
			defer func() {
				cancel()
				if started {
					n.Wait()
				} else {
					n.OnStop()
					n.OnDrain()
				}
			}()
			err = n.Start(ctx)
			require.ErrorContains(t, err, "address already in use")
			require.False(t, n.rpcEnv.ProxyApp.IsRunning(), "binding RPC must precede starting the app")
			require.False(t, n.rpcEnv.EventBus.IsRunning())
			require.False(t, n.router.IsRunning())
			for _, reactor := range n.services {
				require.False(t, reactor.IsRunning(), "binding RPC must precede starting reactors")
			}
			if multipleListeners {
				released, err := net.Listen("tcp", firstAddress)
				require.NoError(t, err, "a failed bind must release earlier RPC listeners")
				require.NoError(t, released.Close())
			}
			require.NoError(t, listener.Close())
			err = n.Start(ctx)
			started = err == nil
			require.NoError(t, err, "startup should be retryable after freeing the RPC port")
		})
	}
}

func TestNodeStartFailureReleasesRPCListeners(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	cfg.RPC.ListenAddress = "tcp://" + address

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ns, err := newDefaultNode(ctx, cfg, log.NewNopLogger())
	require.NoError(t, err)
	n := ns.(*nodeImpl)
	defer n.OnDrain()
	defer n.OnStop()
	app := abcimocks.NewClient(t)
	appErr := errors.New("application unavailable")
	app.On("Wait").Return()
	app.On("Start", mock.Anything).Run(func(mock.Arguments) {
		probe, bindErr := net.Listen("tcp", address)
		if bindErr == nil {
			require.NoError(t, probe.Close())
		}
		require.Error(t, bindErr, "RPC addresses must be reserved before application startup")
	}).Return(appErr).Once()
	n.rpcEnv.ProxyApp = app

	require.ErrorIs(t, n.Start(ctx), appErr)
	listener, err = net.Listen("tcp", address)
	require.NoError(t, err, "startup failure must release the reserved RPC address")
	require.NoError(t, listener.Close())
}

// finalizePausedClient holds the first commit between block-store and state-store writes.
type finalizePausedClient struct {
	abciclient.Client
	entered     chan struct{}
	release     chan struct{}
	finalizeCtx context.Context
}

func (c *finalizePausedClient) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	if req.Block.Header.Height == 1 {
		c.finalizeCtx = ctx
		close(c.entered)
		<-c.release
	}
	return c.Client.FinalizeBlock(ctx, req)
}

type startupPausedService struct {
	service.Service
	entered <-chan struct{}
}

func (s startupPausedService) Start(ctx context.Context) error {
	if err := s.Service.Start(ctx); err != nil {
		return err
	}
	select {
	case <-s.entered:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestNodeStartDuringFirstCommit(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	cfg.Consensus = config.DefaultConsensusConfig()
	cfg.SetRoot(cfg.RootDir)
	cfg.RPC.ListenAddress = ""
	cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logger := log.NewNopLogger()
	client, _, err := proxy.ClientFactory(logger, *cfg.Abci, cfg.DBDir())
	require.NoError(t, err)
	app := &finalizePausedClient{Client: client, entered: make(chan struct{}), release: make(chan struct{})}
	ns, err := New(ctx, cfg, logger, app, nil)
	require.NoError(t, err)
	n := ns.(*nodeImpl)
	for i, reactor := range n.services {
		if reactor == n.rpcEnv.ConsensusReactor {
			n.services[i] = startupPausedService{Service: reactor, entered: app.entered}
		}
	}
	started := false
	defer func() {
		close(app.release)
		cancel()
		if started {
			n.Wait()
		} else {
			n.OnStop()
			n.OnDrain()
		}
	}()
	err = n.Start(ctx)
	started = err == nil
	require.NoError(t, err, "startup must succeed while consensus finalizes its first block")
	require.EqualValues(t, 1, n.rpcEnv.BlockStore.Height())
	state, err := n.stateStore.Load()
	require.NoError(t, err)
	require.Zero(t, state.LastBlockHeight, "the application has not completed FinalizeBlock")
}

type shutdownPausedService struct {
	entered chan struct{}
	release chan struct{}
}

func (*shutdownPausedService) Start(context.Context) error { return nil }
func (*shutdownPausedService) IsRunning() bool             { return true }
func (s *shutdownPausedService) Wait()                     { close(s.entered); <-s.release }

// Node shutdown may cancel an in-flight commit (see State.Start), but Wait must
// still join it before later services and stores are released.
func TestNodeWaitJoinsFinalization(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "-"))
			require.NoError(t, err)
			cfg.Consensus = config.DefaultConsensusConfig()
			cfg.SetRoot(cfg.RootDir)
			cfg.RPC.ListenAddress = ""
			cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			logger := log.NewNopLogger()
			client, _, err := proxy.ClientFactory(logger, *cfg.Abci, cfg.DBDir())
			require.NoError(t, err)
			app := &finalizePausedClient{Client: client, entered: make(chan struct{}), release: make(chan struct{})}
			unpauseApp := sync.OnceFunc(func() { close(app.release) })
			gate := &shutdownPausedService{entered: make(chan struct{}), release: make(chan struct{})}
			unpauseShutdown := sync.OnceFunc(func() { close(gate.release) })
			ns, err := New(ctx, cfg, logger, app, nil)
			require.NoError(t, err)
			n := ns.(*nodeImpl)
			for i, reactor := range n.services {
				if reactor == n.rpcEnv.ConsensusReactor {
					n.services[i] = startupPausedService{Service: reactor, entered: app.entered}
				}
			}
			n.services = append(n.services, gate)
			require.NoError(t, n.Start(ctx))
			t.Cleanup(func() { unpauseApp(); unpauseShutdown(); cancel(); n.Wait() })
			stopped := make(chan struct{})
			if manual {
				go n.Stop()
			} else {
				cancel()
			}
			go func() { n.Wait(); close(stopped) }()
			select {
			case <-stopped:
				t.Fatal("node Wait returned during finalization")
			case <-time.After(25 * time.Millisecond):
			}
			select {
			case <-gate.entered:
				t.Fatal("node released later services while finalization was still running")
			default:
			}
			unpauseApp()
			select {
			case <-gate.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("consensus did not drain after finalization returned")
			}
			unpauseShutdown()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("node shutdown did not finish")
			}
		})
	}
}

type startupBlockedClient struct {
	abciclient.Client
	entered chan struct{}
	release chan struct{}
}

func (c *startupBlockedClient) Start(ctx context.Context) error {
	close(c.entered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.release:
		return errors.New("startup unblocked by test cleanup")
	}
}

func (*startupBlockedClient) Wait() {}

func TestNodeCancellationInterruptsApplicationStartup(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "-"))
			require.NoError(t, err)
			cfg.RPC.ListenAddress = ""
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ns, err := newDefaultNode(ctx, cfg, log.NewNopLogger())
			require.NoError(t, err)
			n := ns.(*nodeImpl)
			defer n.OnDrain()
			app := &startupBlockedClient{entered: make(chan struct{}), release: make(chan struct{})}
			defer close(app.release)
			n.rpcEnv.ProxyApp = app
			started := make(chan error, 1)
			go func() { started <- n.Start(ctx) }()
			<-app.entered
			if manual {
				n.Stop()
			} else {
				cancel()
			}
			select {
			case err := <-started:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("application startup did not observe cancellation")
			}
			n.Wait()
		})
	}
}

func TestCreatePrivvalRejectsRemovedSigner(t *testing.T) {
	for _, addr := range []string{"tcp://127.0.0.1:1234", "unix:///tmp/signer.sock", "grpc://127.0.0.1:1234", "127.0.0.1:1234"} {
		for _, core := range []string{"", "127.0.0.1:19998"} {
			t.Run(addr+"/"+core, func(t *testing.T) {
				v := viper.New()
				v.Set("priv-validator.laddr", addr)
				cfg := config.DefaultConfig().SetRoot(t.TempDir())
				cfg.Mode = config.ModeValidator
				cfg.PrivValidator.CoreRPCHost = core
				require.NoError(t, v.Unmarshal(cfg))

				pv, err := createPrivval(context.Background(), log.NewNopLogger(), cfg, nil)
				require.Nil(t, pv)
				require.ErrorContains(t, err, "remote signer has been removed")
				require.ErrorContains(t, err, "core-rpc-host")
				require.ErrorContains(t, err, "file PV")
				require.NoFileExists(t, cfg.PrivValidator.KeyFile())
			})
		}
	}
}

func TestNodeRejectsRemovedSignerBeforeInitialization(t *testing.T) {
	for _, mode := range []string{config.ModeValidator, config.ModeFull, config.ModeSeed} {
		for _, constructor := range []string{"default", "custom"} {
			t.Run(mode+"/"+constructor, func(t *testing.T) {
				cfg := config.DefaultConfig().SetRoot(t.TempDir())
				cfg.Mode = mode
				v := viper.New()
				v.Set("priv-validator.laddr", "tcp://127.0.0.1:1234")
				require.NoError(t, v.Unmarshal(cfg))
				var svc service.Service
				var err error
				if constructor == "default" {
					svc, err = NewDefault(context.Background(), cfg, log.NewNopLogger())
				} else {
					svc, err = New(context.Background(), cfg, log.NewNopLogger(), nil, nil)
				}
				require.Nil(t, svc)
				require.ErrorContains(t, err, "remote signer has been removed")
				require.NoFileExists(t, cfg.NodeKeyFile())
			})
		}
	}
}

func TestSeedNodeWithoutPrivateValidator(t *testing.T) {
	for _, constructor := range []string{"default", "custom"} {
		t.Run(constructor, func(t *testing.T) {
			cfg, err := config.ResetTestRoot(t.TempDir(), strings.ReplaceAll(t.Name(), "/", "-"))
			require.NoError(t, err)
			cfg.Mode = config.ModeSeed
			cfg.PrivValidator = nil
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var svc service.Service
			if constructor == "default" {
				svc, err = NewDefault(ctx, cfg, log.NewNopLogger())
			} else {
				svc, err = New(ctx, cfg, log.NewNopLogger(), nil, nil)
			}
			require.NoError(t, err)
			t.Cleanup(svc.Wait)
			require.NoError(t, svc.Start(ctx))
			require.True(t, svc.IsRunning())
			cancel()
		})
	}
}

func TestWitnessArchivePeersAreOnDemand(t *testing.T) {
	ctx := t.Context()
	cfg := config.TestConfig()
	archive := types.NodeID(strings.Repeat("a", 40))
	cfg.P2P.WitnessArchivePeers = fmt.Sprintf("tcp://%s@127.0.0.1:26656", archive)
	memDB := func(*config.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil }

	peerManager, closePeerManager, err := createPeerManager(ctx, cfg, memDB,
		types.NodeID(strings.Repeat("ff", 20)), p2p.NopMetrics(), log.NewNopLogger())
	require.NoError(t, err)
	defer func() { require.NoError(t, closePeerManager()) }()
	require.NotEqual(t, p2p.PeerScorePersistent, peerManager.Scores()[archive])
	require.Empty(t, peerManager.TryDialNext())

	ids, err := witnessArchivePeerIDs(cfg.P2P)
	require.NoError(t, err)
	require.Equal(t, []types.NodeID{archive}, ids)

	cfg.P2P.AllowlistOnly = true
	require.ErrorContains(t, cfg.P2P.ValidateBasic(), "persistent-peers or bootstrap-peers")
	cfg.P2P.BootstrapPeers = fmt.Sprintf("tcp://%s@127.0.0.2:26656", strings.Repeat("b", 40))
	require.NoError(t, cfg.P2P.ValidateBasic())
	opts, err := getRouterConfig(cfg, nil)
	require.NoError(t, err)
	require.NoError(t, opts.FilterPeerByID(ctx, archive))

	cfg.P2P.BootstrapPeers = cfg.P2P.WitnessArchivePeers
	bootstrap, closeBootstrap, err := createPeerManager(ctx, cfg, memDB,
		types.NodeID(strings.Repeat("ff", 20)), p2p.NopMetrics(), log.NewNopLogger())
	require.NoError(t, err)
	defer func() { require.NoError(t, closeBootstrap()) }()
	require.False(t, bootstrap.RequestOnDemandPeer())
	require.Equal(t, archive, bootstrap.TryDialNext().NodeID)
	cfg.P2P.BootstrapPeers = ""

	cfg.P2P.PersistentPeers = cfg.P2P.WitnessArchivePeers
	persistent, closePersistent, err := createPeerManager(ctx, cfg, memDB,
		types.NodeID(strings.Repeat("ff", 20)), p2p.NopMetrics(), log.NewNopLogger())
	require.NoError(t, err)
	defer func() { require.NoError(t, closePersistent()) }()
	require.Equal(t, p2p.PeerScorePersistent, persistent.Scores()[archive])
	address := persistent.TryDialNext()
	require.Equal(t, archive, address.NodeID)
	persistent.ReleaseOnDemandPeer()
	require.NoError(t, persistent.Dialed(address))

	cfg.P2P.WitnessArchivePeers = "not an address"
	_, closer, err := createPeerManager(ctx, cfg, memDB,
		types.NodeID(strings.Repeat("ff", 20)), p2p.NopMetrics(), log.NewNopLogger())
	require.Error(t, err)
	require.NoError(t, closer())
	_, err = witnessArchivePeerIDs(cfg.P2P)
	require.Error(t, err)
}

func testWitnessTrustAnchor() *config.WitnessTrustAnchorConfig {
	return &config.WitnessTrustAnchorConfig{
		Height: 10,
		Hash:   strings.Repeat("01", 32),
	}
}

func TestNodeRejectsWitnessTrustAnchorBelowInitialHeight(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	genDoc, err := types.GenesisDocFromFile(cfg.GenesisFile())
	require.NoError(t, err)
	genDoc.InitialHeight = 11
	require.NoError(t, genDoc.SaveAs(cfg.GenesisFile()))
	cfg.WitnessTrustAnchor = testWitnessTrustAnchor()

	svc, err := newDefaultNode(t.Context(), cfg, log.NewNopLogger())
	if svc != nil {
		defer svc.(*nodeImpl).OnDrain()
	}
	require.ErrorContains(t, err, "witness-trust-anchor height 10 is below the chain's initial height 11")
	require.Nil(t, svc)
}

// anchorLogWriter passes on the log lines that report the witness trust anchor
// block sync starts with.
type anchorLogWriter chan string

func (w anchorLogWriter) Write(line []byte) (int, error) {
	if strings.Contains(string(line), "block sync omits witnesses up to the witness trust anchor") {
		select {
		case w <- string(line):
		default:
		}
	}
	return len(line), nil
}

// The configured anchor is the one block sync of a started node uses.
func TestNodeStartsBlockSyncWithTheWitnessTrustAnchor(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), t.Name())
	require.NoError(t, err)
	cfg.RPC.ListenAddress = ""
	cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
	cfg.WitnessTrustAnchor = testWitnessTrustAnchor()
	// The only validator of a chain does not run block sync, so this node is none.
	genDoc, _ := factory.RandGenesisDoc(2, factory.ConsensusParams())
	require.NoError(t, genDoc.SaveAs(cfg.GenesisFile()))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lines := make(anchorLogWriter, 1)
	logger, err := log.NewLogger(log.LogLevelInfo, lines)
	require.NoError(t, err)
	ns, err := newDefaultNode(ctx, cfg, logger)
	require.NoError(t, err)

	require.NoError(t, ns.Start(ctx))
	defer func() {
		cancel()
		ns.Wait()
	}()

	select {
	case line := <-lines:
		require.Contains(t, line, `"anchor_height":10`)
		require.Contains(t, line, `"anchor_hash":"`+cfg.WitnessTrustAnchor.Hash+`"`)
	case <-ctx.Done():
		t.Fatal("block sync started without the witness trust anchor")
	}
}

// Without an anchor block sync gets no option; a malformed one stops the node
// from being built.
func TestWitnessTrustAnchorOptions(t *testing.T) {
	cfg := config.TestConfig()
	opts, err := witnessTrustAnchorOptions(cfg.WitnessTrustAnchor, 10)
	require.NoError(t, err)
	require.Empty(t, opts)

	cfg.WitnessTrustAnchor = testWitnessTrustAnchor()
	cfg.WitnessTrustAnchor.Hash = ""
	_, err = witnessTrustAnchorOptions(cfg.WitnessTrustAnchor, 10)
	require.ErrorContains(t, err, "witness-trust-anchor")
}
