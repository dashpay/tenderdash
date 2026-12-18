package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/dash/core"
	dashquorum "github.com/dashpay/tenderdash/dash/quorum"
	"github.com/dashpay/tenderdash/internal/blocksync"
	"github.com/dashpay/tenderdash/internal/consensus"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/eventlog"
	"github.com/dashpay/tenderdash/internal/evidence"
	tmstrings "github.com/dashpay/tenderdash/internal/libs/strings"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/internal/p2p"
	p2pclient "github.com/dashpay/tenderdash/internal/p2p/client"
	"github.com/dashpay/tenderdash/internal/p2p/pex"
	"github.com/dashpay/tenderdash/internal/proxy"
	rpccore "github.com/dashpay/tenderdash/internal/rpc/core"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	"github.com/dashpay/tenderdash/internal/state/indexer/sink"
	"github.com/dashpay/tenderdash/internal/statesync"
	"github.com/dashpay/tenderdash/internal/store"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/service"
	tmtime "github.com/dashpay/tenderdash/libs/time"
	"github.com/dashpay/tenderdash/privval"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"

	_ "net/http/pprof" //nolint: gosec // securely exposed on separate, optional port
)

// errResourcesReleased rejects a start after a failed start released the node's
// resources.
var errResourcesReleased = errors.New("failed startup released node resources; construct a new node")

// nodeImpl is the highest level interface to a full Tendermint node.
// It includes all configuration information and running services.
type nodeImpl struct {
	service.BaseService
	logger log.Logger

	// config
	config        *config.Config
	genesisDoc    *types.GenesisDoc   // initial validator set
	privValidator types.PrivValidator // local node's validator key

	// network
	peerManager *p2p.PeerManager
	router      *p2p.Router
	nodeInfo    types.NodeInfo
	nodeKey     types.NodeKey // our node privkey

	// services
	eventSinks       []indexer.EventSink
	initialState     sm.State
	stateStore       sm.Store
	blockStore       *store.BlockStore // store the blockchain to disk
	evPool           *evidence.Pool
	indexerService   *indexer.Service
	services         []service.Service
	shutdownOps      closer
	rpcEnv           *rpccore.Environment
	dependencyCancel context.CancelFunc
	released         atomic.Bool // shutdownOps ran; set by OnDrain
}

// newDefaultNode returns a Tendermint node with default settings for the
// PrivValidator, ClientCreator, GenesisDoc, and DBProvider.
// It implements NodeProvider.
func newDefaultNode(
	ctx context.Context,
	cfg *config.Config,
	logger log.Logger,
) (service.Service, error) {
	if err := cfg.PrivValidator.ValidateBasic(); err != nil {
		return nil, err
	}

	nodeKey, err := types.LoadOrGenNodeKey(cfg.NodeKeyFile())
	if err != nil {
		return nil, fmt.Errorf("failed to load or gen node key %s: %w", cfg.NodeKeyFile(), err)
	}
	if cfg.Mode == config.ModeSeed {
		return makeSeedNode(
			ctx,
			logger,
			cfg,
			config.DefaultDBProvider,
			nodeKey,
			defaultGenesisDocProviderFunc(cfg),
		)
	}

	logger.Debug("Loaded ABCI config", "config", cfg.Abci)
	appClient, _, err := proxy.ClientFactory(logger, *cfg.Abci, cfg.DBDir())
	if err != nil {
		return nil, err
	}

	return makeNode(
		ctx,
		cfg,
		nodeKey,
		appClient,
		defaultGenesisDocProviderFunc(cfg),
		config.DefaultDBProvider,
		logger,
	)
}

// makeNode returns a new, ready to go, Tendermint Node.
func makeNode(
	ctx context.Context,
	cfg *config.Config,
	nodeKey types.NodeKey,
	client abciclient.Client,
	genesisDocProvider genesisDocProvider,
	dbProvider config.DBProvider,
	logger log.Logger,
) (service.Service, error) {
	// Full nodes need a Dash Core RPC connection: the state sync light client
	// providers verify quorum threshold signatures via Dash Core. Without
	// core-rpc-host the only fallback would be a mock client backed by a local
	// private validator, which a full node does not have. Validate this up
	// front, before any resources (databases, event sinks) are opened.
	if cfg.Mode == config.ModeFull && cfg.PrivValidator.CoreRPCHost == "" {
		return nil, errors.New("a full node requires a Dash Core RPC connection for light client " +
			"verification: set core-rpc-host in the [priv-validator] section of config.toml " +
			"(and core-rpc-username/core-rpc-password as needed)")
	}

	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(ctx)

	closers := []closer{convertCancelCloser(cancel)}

	blockStore, stateDB, dbCloser, err := initDBs(cfg, dbProvider)
	if err != nil {
		return nil, combineCloseError(err, dbCloser)
	}
	closers = append(closers, dbCloser)

	stateStoreOpts := []sm.StoreOption{sm.StoreWithLogger(logger.With("module", "state_store"))}
	if cfg.UnsafeNoFsync {
		// Here and in initDBs are the only places the policy is applied:
		// tooling that opens the same databases (rollback, reindex, inspect)
		// keeps durable writes.
		stateStoreOpts = append(stateStoreOpts, sm.StoreWithUnsafeNoFsync())
		logger.Error("unsafe-no-fsync is set: block store and state store writes are not durable; " +
			"a power loss can leave this node unable to start. Never use this on a node whose data matters")
	}
	stateStore := sm.NewStore(stateDB, stateStoreOpts...)

	genDoc, err := genesisDocProvider()
	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}

	if err = genDoc.ValidateAndComplete(); err != nil {
		return nil, combineCloseError(fmt.Errorf("error in genesis doc: %w", err), makeCloser(closers))
	}

	state, err := loadStateFromDBOrGenesisDocProvider(stateStore, genDoc)
	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}

	// Block sync fetches the anchor's headers on the light block channel, which
	// the state sync reactor owns.
	var ssReactor *statesync.Reactor
	anchorOpts, err := witnessTrustAnchorOptions(cfg.WitnessTrustAnchor, state.InitialHeight,
		blocksync.LightBlockFunc(func(ctx context.Context, height int64, peer types.NodeID) (*types.LightBlock, error) {
			return ssReactor.LightBlock(ctx, height, peer)
		}))
	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}

	nodeMetrics := defaultMetricsProvider(cfg.Instrumentation)(genDoc.ChainID)

	proxyApp := proxy.New(client, logger.With("module", "proxy"), nodeMetrics.proxy)
	eventBus := eventbus.NewDefault(logger.With("module", "events"))

	var eventLog *eventlog.Log
	if w := cfg.RPC.EventLogWindowSize; w > 0 {
		var err error
		eventLog, err = eventlog.New(eventlog.LogSettings{
			WindowSize: w,
			MaxItems:   cfg.RPC.EventLogMaxItems,
			Metrics:    nodeMetrics.eventlog,
		})
		if err != nil {
			return nil, combineCloseError(fmt.Errorf("initializing event log: %w", err), makeCloser(closers))
		}
	}
	eventSinks, err := sink.EventSinksFromConfig(cfg, dbProvider, genDoc.ChainID)
	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}
	indexerService := indexer.NewService(indexer.ServiceArgs{
		Sinks:    eventSinks,
		EventBus: eventBus,
		Logger:   logger.With("module", "txindex"),
		Metrics:  nodeMetrics.indexer,
	})

	var (
		proTxHash         crypto.ProTxHash
		privValidator     types.PrivValidator
		dashCoreRPCClient core.Client
	)
	switch cfg.Mode {
	case config.ModeValidator:
		privValidator, err = createPrivval(ctx, logger, cfg, genDoc)
		if err != nil {
			return nil, combineCloseError(err, makeCloser(closers))
		}
		if resource, ok := privValidator.(interface{ Close() error }); ok {
			closers = append(closers, resource.Close)
		}
		if dashPrivval, ok := privValidator.(privval.DashPrivValidator); ok {
			dashCoreRPCClient = dashPrivval.DashRPCClient()
		}

		proTxHash, err = privValidator.GetProTxHash(ctx)
		if err != nil {
			return nil, err
		}

	case config.ModeFull:
		// Special handling on non-Validator nodes
		logger.Info("this node is NOT a validator")

		// core-rpc-host is validated at the top of makeNode; the client feeds
		// the state sync light client providers.
		dashCoreRPCClient, err = DefaultDashCoreRPCClient(cfg, logger.With("module", core.ModuleName))
		if err != nil {
			return nil, fmt.Errorf("failed to create Dash Core RPC client: %w", err)
		}
		// A validator's client belongs to its private validator instead. Close
		// bounds only its own join: this closer runs after reactors are joined, so
		// a reactor stuck in a Dash Core call blocks shutdown before reaching it.
		closers = append(closers, dashCoreRPCClient.Close)
	}

	weAreOnlyValidator := onlyValidatorIsUs(state, proTxHash)

	peerManager, peerCloser, err := createPeerManager(
		ctx,
		cfg,
		dbProvider,
		nodeKey.ID,
		nodeMetrics.p2p,
		logger.With("module", "peermanager"),
	)
	closers = append(closers, peerCloser)
	if err != nil {
		return nil, combineCloseError(
			fmt.Errorf("failed to create peer manager: %w", err),
			makeCloser(closers))
	}
	node := &nodeImpl{
		config:        cfg,
		logger:        logger,
		genesisDoc:    genDoc,
		privValidator: privValidator,

		peerManager: peerManager,
		nodeKey:     nodeKey,

		eventSinks:     eventSinks,
		indexerService: indexerService,
		services:       []service.Service{eventBus},

		initialState: state,
		stateStore:   stateStore,
		blockStore:   blockStore,

		shutdownOps: makeCloser(closers),

		rpcEnv: &rpccore.Environment{
			ProxyApp: proxyApp,

			StateStore: stateStore,
			BlockStore: blockStore,

			PeerManager: peerManager,

			GenDoc:     genDoc,
			EventSinks: eventSinks,
			EventBus:   eventBus,
			EventLog:   eventLog,
			Logger:     logger.With("module", "rpc"),
			Config:     *cfg.RPC,
		},
	}

	node.router, err = createRouter(logger, nodeMetrics.p2p, node.NodeInfo, nodeKey, peerManager, cfg, proxyApp)
	if err != nil {
		return nil, combineCloseError(
			fmt.Errorf("failed to create router: %w", err),
			makeCloser(closers))
	}

	mempoolRateLimit := p2pclient.NewRateLimit(ctx, cfg.Mempool.TxSendRateLimit, false, logger)
	closers = append(closers, func() error { mempoolRateLimit.Close(); return nil })
	p2pClient := p2pclient.New(
		p2p.ChannelDescriptors(cfg),
		node.router.OpenChannel,
		p2pclient.WithLogger(logger),
		p2pclient.WithSendRateLimits(mempoolRateLimit, p2p.MempoolChannel),
	)

	evReactor, evPool, edbCloser, err := createEvidenceReactor(logger, cfg, dbProvider,
		stateStore, blockStore, peerManager.Subscribe, node.router.OpenChannel, nodeMetrics.evidence, eventBus)
	closers = append(closers, edbCloser)
	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}
	node.services = append(node.services, evReactor)
	node.rpcEnv.EvidencePool = evPool
	node.evPool = evPool

	mpReactor, mp := createMempoolReactor(logger, cfg, proxyApp, stateStore, nodeMetrics.mempool,
		peerManager.Subscribe, p2pClient)
	node.rpcEnv.Mempool = mp
	node.services = append(node.services, mpReactor)

	// make block executor for consensus and blockchain reactors to execute blocks
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evPool,
		blockStore,
		eventBus,
		blockExecutorOptions(cfg, logger, nodeMetrics.state)...,
	)

	// Determine whether we should attempt state sync.
	stateSync := cfg.StateSync.Enable && !weAreOnlyValidator
	if stateSync && state.LastBlockHeight > 0 {
		logger.Info("Found local state with non-zero height, skipping state sync")
		stateSync = false
	}

	// Determine whether we should do block sync. This must happen after the handshake, since the
	// app may modify the validator set, specifying ourself as the only validator.
	blockSync := !onlyValidatorIsUs(state, proTxHash) // TODO compare with this: blockSync := cfg.BlockSync.Enable && !weAreOnlyValidator
	waitSync := stateSync || blockSync

	csState, err := consensus.NewState(logger.With("module", "consensus"),
		cfg.Consensus,
		stateStore,
		blockExec,
		blockStore,
		mp,
		evPool,
		eventBus,
		consensus.StateMetrics(nodeMetrics.consensus),
		consensus.SkipStateStoreBootstrap,
	)

	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}
	node.rpcEnv.ConsensusState = csState

	csReactor := consensus.NewReactor(
		logger,
		csState,
		node.router.OpenChannel,
		peerManager.Subscribe,
		eventBus,
		waitSync,
		nodeMetrics.consensus,
	)
	node.rpcEnv.ConsensusReactor = csReactor

	archivePeers, err := witnessArchivePeerIDs(cfg.P2P)
	if err != nil {
		return nil, combineCloseError(err, makeCloser(closers))
	}
	// Create the blockchain reactor. Note, we do not start block sync if we're
	// doing a state sync first.
	bcReactor := blocksync.NewReactor(
		logger.With("module", "blockchain"),
		stateStore,
		blockExec,
		blockStore,
		proTxHash,
		csReactor,
		p2pClient,
		peerManager.Subscribe,
		blockSync && !stateSync,
		nodeMetrics.consensus,
		eventBus,
		blocksync.WithSynchronizerOptions(
			blocksync.WithPeerRotator(peerManager),
			blocksync.WithArchivePeers(archivePeers, peerManager),
		),
		blocksync.WithSynchronizerOptions(anchorOpts...),
	)
	if waitSync {
		// Prepare consensus to receive the handover before starting sync.
		node.services = append(node.services, csReactor, bcReactor)
	} else {
		// Initialize blocksync's state before consensus can commit new blocks.
		node.services = append(node.services, bcReactor, csReactor)
	}
	node.rpcEnv.BlockSyncReactor = bcReactor

	// Make ConsensusReactor. Don't enable fully if doing a state sync and/or block sync first.
	// FIXME We need to update metrics here, since other reactors don't have access to them.
	if stateSync {
		nodeMetrics.consensus.StateSyncing.Set(1)
	} else if blockSync {
		nodeMetrics.consensus.BlockSyncing.Set(1)
	}

	node.services = append(node.services, pex.NewReactor(
		logger.With("module", "pex"),
		peerManager,
		node.router.OpenChannel,
		peerManager.Subscribe),
	)

	// Set up state sync reactor, and schedule a sync if requested.
	// FIXME The way we do phased startups (e.g. replay -> block sync -> consensus) is very messy,
	// we should clean this whole thing up. See:
	// https://github.com/dashpay/tenderdash/issues/4644
	ssReactor = statesync.NewReactor(
		genDoc.ChainID,
		genDoc.InitialHeight,
		*cfg.StateSync,
		logger.With("module", "statesync"),
		proxyApp,
		node.router.OpenChannel,
		peerManager.Subscribe,
		stateStore,
		blockStore,
		cfg.StateSync.TempDir,
		nodeMetrics.statesync,
		eventBus,
		newPostStateSyncHook(logger, evPool, csReactor, bcReactor),
		stateSync,
		dashCoreRPCClient,
		csState,
	)
	node.services = append(node.services, ssReactor)
	node.rpcEnv.StateSyncMetricer = ssReactor

	if cfg.Mode == config.ModeValidator {
		if privValidator != nil {
			csState.SetPrivValidator(ctx, privValidator)
		}
		node.rpcEnv.ProTxHash = proTxHash
	}

	// Start Dash connection executor
	// We do it at the end, as we require the state to be loaded and network routing to be set up
	if len(proTxHash) > 0 {
		var validatorConnExecutor *dashquorum.ValidatorConnExecutor

		vcLogger := logger.With("node_proTxHash", proTxHash.ShortString(), "module", "ValidatorConnExecutor")
		dcm := p2p.NewRouterDashDialer(peerManager, vcLogger)
		validatorConnExecutor, err = dashquorum.NewValidatorConnExecutor(
			proTxHash,
			eventBus,
			dcm,
			dashquorum.WithLogger(vcLogger),
			dashquorum.WithValidatorsSet(state.Validators),
			dashquorum.WithStateStore(stateStore))
		if err != nil {
			return nil, combineCloseError(err, makeCloser(closers))
		}

		node.services = append(node.services, validatorConnExecutor)
	} else {
		logger.Debug("ProTxHash not set, so we are not a validator; skipping ValidatorConnExecutor initialization")
	}

	node.BaseService = *service.NewBaseService(logger, "Node", node)
	node.shutdownOps = makeCloser(closers)

	return node, nil
}

// OnStart starts the Node. It implements service.Service.
func (n *nodeImpl) OnStart(ctx context.Context) (err error) {
	if n.released.Load() {
		return errResourcesReleased
	}
	// Reserve RPC addresses before starting services; serve only once the node is ready.
	rpcListeners, err := rpccore.ListenRPC(n.config.RPC)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			for _, listener := range rpcListeners {
				err = errors.Join(err, listener.Close())
			}
		}
	}()

	// Application transports and event sinks outlive reactor cancellation so an
	// in-flight finalization can finish. Node shutdown joins them explicitly.
	dependencyCtx, dependencyCancel := context.WithCancel(context.WithoutCancel(ctx))
	stopStartupCancellation := context.AfterFunc(ctx, dependencyCancel)
	defer stopStartupCancellation()
	n.dependencyCancel = dependencyCancel
	ctx, cancelAttempt := context.WithCancel(ctx)
	var startedReactors []service.Service
	indexerStarted := false
	// Past the retryable RPC reservation, failure is final and BaseService will
	// not call OnDrain. Workers it joins after this return serve only pprof and
	// metrics, so they do not use the released resources.
	defer func() {
		if err != nil {
			cancelAttempt()
			n.joinChildren(startedReactors)
			if !indexerStarted {
				n.stopEventSinks()
			}
			n.OnDrain()
		}
	}()
	if err := n.rpcEnv.ProxyApp.Start(dependencyCtx); err != nil {
		return fmt.Errorf("error starting proxy app connections: %w", err)
	}
	stopStartupCancellation()
	if err := ctx.Err(); err != nil {
		return err
	}

	var proTxHash tmbytes.HexBytes
	if n.privValidator != nil {
		var err error
		if proTxHash, err = n.privValidator.GetProTxHash(ctx); err != nil {
			return err
		}
	}
	ctx = dash.ContextWithProTxHash(ctx, proTxHash)
	dependencyCtx = dash.ContextWithProTxHash(dependencyCtx, proTxHash)

	// EventBus and IndexerService must be started before the handshake because
	// we might need to index the txs of the replayed block as this might not have happened
	// when the node stopped last time (i.e. the node stopped or crashed after it saved the block
	// but before it indexed the txs)
	if err := n.rpcEnv.EventBus.Start(dependencyCtx); err != nil {
		return err
	}

	if err := n.indexerService.Start(dependencyCtx); err != nil {
		return err
	}
	indexerStarted = true

	// Create the handshaker, which calls RequestInfo, returns the application's
	// protocol version and replays any blocks as necessary to sync tendermint with the app.
	handshaker := consensus.NewHandshaker(
		createBlockReplayer(n),
		n.logger.With("module", "handshaker"),
		n.initialState,
	)
	appVersion, err := handshaker.Handshake(ctx, n.rpcEnv.ProxyApp)
	if err != nil {
		return err
	}
	cs := n.rpcEnv.ConsensusReactor.GetConsensusState()
	cs.SetProposedAppVersion(appVersion)

	// Reload the state. It may have been modified during block replay.
	state, err := n.stateStore.Load()
	if err != nil {
		return fmt.Errorf("cannot load state: %w", err)
	}

	logNodeStartupInfo(state, proTxHash, n.logger, n.config.Mode)

	// TODO: Fetch and provide real options and do proper p2p bootstrapping.
	// TODO: Use a persistent peer database.
	n.nodeInfo, err = makeNodeInfo(n.config, n.nodeKey, proTxHash, n.eventSinks, n.genesisDoc,
		version.Consensus{Block: state.Version.Consensus.Block, App: appVersion})
	if err != nil {
		return err
	}
	// Start Internal Services
	if n.config.RPC.PprofListenAddress != "" {
		startPProfServer(ctx, &n.BaseService, n.logger, *n.config.RPC)
	}

	now := tmtime.Now()
	genTime := n.genesisDoc.GenesisTime
	if genTime.After(now) {
		n.logger.Info("Genesis time is in the future. Sleeping until then...", "genTime", genTime)

		timer := time.NewTimer(genTime.Sub(now))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}

	state, err = n.stateStore.Load()
	if err != nil {
		return err
	}
	if err := n.evPool.Start(state); err != nil {
		return err
	}

	if n.config.Instrumentation.Prometheus && n.config.Instrumentation.PrometheusListenAddr != "" {
		startPrometheusServer(ctx, &n.BaseService, n.logger, *n.config.Instrumentation)
	}

	// Start the transport.
	if err := n.router.Start(ctx); err != nil {
		return err
	}
	n.rpcEnv.IsListening = true

	for _, reactor := range n.services {
		if err := reactor.Start(ctx); err != nil {
			return fmt.Errorf("problem starting service '%T': %w ", reactor, err)
		}
		if reactor != n.rpcEnv.EventBus {
			startedReactors = append(startedReactors, reactor)
		}
	}

	n.rpcEnv.NodeInfo = n.nodeInfo
	if err := n.rpcEnv.StartAsyncBroadcasts(ctx); err != nil {
		return err
	}
	if len(rpcListeners) > 0 {
		err = n.rpcEnv.StartService(ctx, n.config, rpcListeners)
		if err != nil {
			return err
		}
	}

	return nil
}

// OnStop stops the Node. It implements service.Service.
func (n *nodeImpl) OnStop() {
	n.logger.Info("Stopping Node")
	reactors := make([]service.Service, 0, len(n.services))
	for _, reactor := range n.services {
		if reactor != n.rpcEnv.EventBus {
			reactors = append(reactors, reactor)
		}
	}
	n.joinChildren(reactors)

	// The private validator is created with the node, not started by OnStart,
	// so only completed shutdown waits for a service implementation of it.
	if n.privValidator != nil {
		if pvsc, ok := n.privValidator.(service.Service); ok {
			pvsc.Wait()
		}
	}
}

// joinChildren stops and joins the children started by OnStart after their
// contexts are canceled; both shutdown and failed startup use it. Waiting for a
// child that never started returns immediately. RPC admission closes first;
// application connections, the event bus and the indexer go last because
// reactors may use them until they exit.
func (n *nodeImpl) joinChildren(reactors []service.Service) {
	n.rpcEnv.StopService()
	if err := n.rpcEnv.StopAsyncBroadcasts(context.Background()); err != nil {
		n.logger.Error("Async broadcasts did not finish during shutdown", "err", err)
	}
	for _, reactor := range reactors {
		reactor.Wait()
	}
	n.router.Wait()
	n.rpcEnv.IsListening = false
	if mp, ok := n.rpcEnv.Mempool.(*mempool.TxMempool); ok {
		mp.StopRechecks()
	}
	n.rpcEnv.EventBus.Stop()
	n.rpcEnv.EventBus.Wait()
	n.dependencyCancel()
	n.indexerService.Wait()
	n.rpcEnv.ProxyApp.Wait()
}

// stopEventSinks closes sinks of an indexer that never started, whose own OnDrain
// therefore cannot run.
func (n *nodeImpl) stopEventSinks() {
	for _, es := range n.eventSinks {
		if err := es.Stop(); err != nil {
			n.logger.Error("failed to close eventsink", "eventsink", es.Type(), "err", err)
		}
	}
}

// OnDrain releases storage after child services and node workers have finished,
// at most once. shutdownOps also closes the block and state store databases.
func (n *nodeImpl) OnDrain() {
	if !n.released.CompareAndSwap(false, true) {
		return
	}
	if err := n.shutdownOps(); err != nil {
		if strings.TrimSpace(err.Error()) != "" {
			n.logger.Error("problem shutting down additional services", "err", err)
		}
	}
}

func (n *nodeImpl) NodeInfo() *types.NodeInfo {
	return &n.nodeInfo
}

// EventBus returns the Node's EventBus.
func (n *nodeImpl) EventBus() *eventbus.EventBus {
	return n.rpcEnv.EventBus
}

// GenesisDoc returns the Node's GenesisDoc.
func (n *nodeImpl) GenesisDoc() *types.GenesisDoc {
	return n.genesisDoc
}

// RPCEnvironment makes sure RPC has all the objects it needs to operate.
func (n *nodeImpl) RPCEnvironment() *rpccore.Environment {
	return n.rpcEnv
}

//------------------------------------------------------------------------------

// genesisDocProvider returns a GenesisDoc.
// It allows the GenesisDoc to be pulled from sources other than the
// filesystem, for instance from a distributed key-value store cluster.
type genesisDocProvider func() (*types.GenesisDoc, error)

// defaultGenesisDocProviderFunc returns a GenesisDocProvider that loads
// the GenesisDoc from the config.GenesisFile() on the filesystem.
func defaultGenesisDocProviderFunc(cfg *config.Config) genesisDocProvider {
	return func() (*types.GenesisDoc, error) {
		return types.GenesisDocFromFile(cfg.GenesisFile())
	}
}

type nodeMetrics struct {
	consensus *consensus.Metrics
	eventlog  *eventlog.Metrics
	indexer   *indexer.Metrics
	mempool   *mempool.Metrics
	p2p       *p2p.Metrics
	proxy     *proxy.Metrics
	state     *sm.Metrics
	statesync *statesync.Metrics
	evidence  *evidence.Metrics
}

// metricsProvider returns consensus, p2p, mempool, state, statesync Metrics.
type metricsProvider func(chainID string) *nodeMetrics

// defaultMetricsProvider returns Metrics build using Prometheus client library
// if Prometheus is enabled. Otherwise, it returns no-op Metrics.
func defaultMetricsProvider(cfg *config.InstrumentationConfig) metricsProvider {
	return func(chainID string) *nodeMetrics {
		if cfg.Prometheus {
			return &nodeMetrics{
				consensus: consensus.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				eventlog:  eventlog.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				indexer:   indexer.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				mempool:   mempool.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				p2p:       p2p.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				proxy:     proxy.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				state:     sm.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				statesync: statesync.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
				evidence:  evidence.PrometheusMetrics(cfg.Namespace, "chain_id", chainID),
			}
		}
		return &nodeMetrics{
			consensus: consensus.NopMetrics(),
			indexer:   indexer.NopMetrics(),
			mempool:   mempool.NopMetrics(),
			p2p:       p2p.NopMetrics(),
			proxy:     proxy.NopMetrics(),
			state:     sm.NopMetrics(),
			statesync: statesync.NopMetrics(),
			evidence:  evidence.NopMetrics(),
		}
	}
}

//------------------------------------------------------------------------------

// loadStateFromDBOrGenesisDocProvider attempts to load the state from the
// database, or creates one using the given genesisDocProvider. On success this also
// returns the genesis doc loaded through the given provider.
func loadStateFromDBOrGenesisDocProvider(stateStore sm.Store, genDoc *types.GenesisDoc) (sm.State, error) {

	// 1. Attempt to load state form the database
	state, err := stateStore.Load()
	if err != nil {
		return sm.State{}, err
	}

	// If genesis state wasn't mined yet (last block height is 0), we assume that loaded state should be wiped
	if state.IsEmpty() || state.LastBlockHeight == 0 {
		// 2. If it's not there, derive it from the genesis doc
		state, err = sm.MakeGenesisState(genDoc)
		if err != nil {
			return sm.State{}, err
		}

		// 3. save the gensis document to the state store so
		// its fetchable by other callers.
		if err := stateStore.Save(state); err != nil {
			return sm.State{}, err
		}
	}

	return state, nil
}

func getRouterConfig(conf *config.Config, appClient abciclient.Client) (p2p.RouterOptions, error) {
	opts := p2p.RouterOptions{
		QueueType:                     conf.P2P.QueueType,
		HandshakeTimeout:              conf.P2P.HandshakeTimeout,
		DialTimeout:                   conf.P2P.DialTimeout,
		IncomingConnectionWindow:      conf.P2P.IncomingConnectionWindow,
		MaxIncomingConnectionAttempts: conf.P2P.MaxIncomingConnectionAttempts,
	}

	var filterByID func(context.Context, types.NodeID) error

	if conf.P2P.AllowlistOnly {
		allowedIDs, err := buildAllowlist(conf)
		if err != nil {
			return p2p.RouterOptions{}, err
		}

		filterByID = func(_ context.Context, id types.NodeID) error {
			if _, ok := allowedIDs[id]; !ok {
				return fmt.Errorf("peer %s is not in allowlist", id)
			}
			return nil
		}
	}

	if conf.FilterPeers && appClient != nil {
		abciFilterByID := func(ctx context.Context, id types.NodeID) error {
			res, err := appClient.Query(ctx, &abci.RequestQuery{
				Path: fmt.Sprintf("/p2p/filter/id/%s", id),
			})
			if err != nil {
				return err
			}
			if res.IsErr() {
				return fmt.Errorf("error querying abci app: %v", res)
			}

			return nil
		}

		filterByID = chainFilterByID(filterByID, abciFilterByID)

		// Restore ABCI IP-based peer filtering (dropped in #1248).
		// When an app returns a non-OK response for /p2p/filter/addr/<ip:port>
		// the connecting peer is rejected, giving apps full IP-level access control.
		opts.FilterPeerByIP = func(ctx context.Context, ip net.IP, port uint16) error {
			res, err := appClient.Query(ctx, &abci.RequestQuery{
				Path: fmt.Sprintf("/p2p/filter/addr/%s", net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))),
			})
			if err != nil {
				return err
			}
			if res.IsErr() {
				return fmt.Errorf("error querying abci app: %v", res)
			}
			return nil
		}
	}

	opts.FilterPeerByID = filterByID

	return opts, nil
}

func chainFilterByID(filters ...func(context.Context, types.NodeID) error) func(context.Context, types.NodeID) error {
	var chained []func(context.Context, types.NodeID) error
	for _, f := range filters {
		if f != nil {
			chained = append(chained, f)
		}
	}
	if len(chained) == 0 {
		return nil
	}

	return func(ctx context.Context, id types.NodeID) error {
		for _, f := range chained {
			if err := f(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}
}

func buildAllowlist(conf *config.Config) (map[types.NodeID]struct{}, error) {
	allowedIDs := make(map[types.NodeID]struct{})

	addPeer := func(p string) error {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return fmt.Errorf("invalid allowlist peer address %q: %w", p, err)
		}

		if address.NodeID != "" {
			allowedIDs[address.NodeID] = struct{}{}
		}

		return nil
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(conf.P2P.PersistentPeers+","+conf.P2P.WitnessArchivePeers, ",", " ") {
		if err := addPeer(p); err != nil {
			return nil, err
		}
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(conf.P2P.BootstrapPeers, ",", " ") {
		if err := addPeer(p); err != nil {
			return nil, err
		}
	}

	if len(allowedIDs) == 0 {
		return nil, fmt.Errorf(
			"allowlist-only enabled but no NodeIDs found in persistent-peers, bootstrap-peers or witness-archive-peers. "+
				"Include a NodeID@host:port entry in persistent-peers or bootstrap-peers or disable allowlist-only "+
				"(persistent-peers=%q bootstrap-peers=%q witness-archive-peers=%q)",
			conf.P2P.PersistentPeers,
			conf.P2P.BootstrapPeers,
			conf.P2P.WitnessArchivePeers,
		)
	}

	return allowedIDs, nil
}

// DefaultDashCoreRPCClient returns RPC client for the Dash Core node.
// The client is configured with retry logic.
func DefaultDashCoreRPCClient(cfg *config.Config, logger log.Logger) (core.Client, error) {
	client, err := core.NewRPCClient(
		cfg.PrivValidator.CoreRPCHost,
		cfg.PrivValidator.CoreRPCUsername,
		cfg.PrivValidator.CoreRPCPassword,
		logger,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Dash Core RPC client: %w", err)
	}

	return core.NewRetryClient(
		client,
		500*time.Millisecond,
		4,
		logger), nil
}
