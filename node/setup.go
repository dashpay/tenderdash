package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	dbm "github.com/dashpay/tenderdash/libs/db"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	dashcore "github.com/dashpay/tenderdash/dash/core"
	"github.com/dashpay/tenderdash/internal/blocksync"
	"github.com/dashpay/tenderdash/internal/consensus"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/evidence"
	tmstrings "github.com/dashpay/tenderdash/internal/libs/strings"
	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"

	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	"github.com/dashpay/tenderdash/internal/p2p/pex"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/service"
	"github.com/dashpay/tenderdash/privval"
	"github.com/dashpay/tenderdash/types"
	"github.com/dashpay/tenderdash/version"

	"net/http"
	_ "net/http/pprof" //nolint: gosec // securely exposed on separate, optional port
)

const (
	// httpReadHeaderTimeout is set to address linter issue:
	//   G112: Potential Slowloris Attack because ReadHeaderTimeout
	//   is not configured in the http.Server (gosec).
	httpReadHeaderTimeout = 10 * time.Second
)

type closer func() error

func makeCloser(cs []closer) closer {
	return func() error {
		errs := make([]string, 0, len(cs))
		for _, cl := range cs {
			if err := cl(); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if len(errs) >= 0 {
			return errors.New(strings.Join(errs, "; "))
		}
		return nil
	}
}

func convertCancelCloser(cancel context.CancelFunc) closer {
	return func() error { cancel(); return nil }
}

func combineCloseError(err error, cl closer) error {
	if err == nil {
		return cl()
	}

	clerr := cl()
	if clerr == nil {
		return err
	}

	return fmt.Errorf("error=%q closerError=%q", err.Error(), clerr.Error())
}

func initDBs(
	cfg *config.Config,
	dbProvider config.DBProvider,
) (*store.BlockStore, dbm.DB, closer, error) {

	blockStoreDB, err := dbProvider(&config.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return nil, nil, func() error { return nil }, fmt.Errorf("unable to initialize blockstore: %w", err)
	}
	closers := []closer{}
	var blockStoreOpts []store.Option
	if cfg.UnsafeNoFsync {
		blockStoreOpts = append(blockStoreOpts, store.WithUnsafeNoFsync())
	}
	blockStore := store.NewBlockStore(blockStoreDB, blockStoreOpts...)
	closers = append(closers, blockStoreDB.Close)

	stateDB, err := dbProvider(&config.DBContext{ID: "state", Config: cfg})
	if err != nil {
		return nil, nil, makeCloser(closers), fmt.Errorf("unable to initialize statestore: %w", err)
	}

	closers = append(closers, stateDB.Close)

	return blockStore, stateDB, makeCloser(closers), nil
}

func logNodeStartupInfo(state sm.State, proTxHash crypto.ProTxHash, logger log.Logger, mode string) {
	// Log the version info.
	logger.Info("Version info",
		"tmVersion", version.TMCoreSemVer,
		"block", version.BlockProtocol,
		"p2p", version.P2PProtocol,
		"mode", mode,
	)

	// If the state and software differ in block version, at least log it.
	if state.Version.Consensus.Block != version.BlockProtocol {
		logger.Info("Software and state have different block protocols",
			"software", version.BlockProtocol,
			"state", state.Version.Consensus.Block,
		)
	}

	switch mode {
	case config.ModeFull:
		logger.Info("This node is a fullnode")
	case config.ModeValidator:
		// Log whether this node is a validator or an observer
		if state.Validators.HasProTxHash(proTxHash) {
			logger.Info("This node is a validator",
				"proTxHash", proTxHash.ShortString(),
			)
		} else {
			logger.Info("This node is a validator (NOT in the active validator set)",
				"proTxHash", proTxHash.ShortString(),
			)
		}
	}
}

func onlyValidatorIsUs(state sm.State, proTxHash types.ProTxHash) bool {
	return state.Validators.Size() == 1 && state.Validators.HasProTxHash(proTxHash)
}

// blockExecutorOptions returns the options of the node's block executor.
func blockExecutorOptions(cfg *config.Config, logger log.Logger, metrics *sm.Metrics) []func(*sm.BlockExecutor) {
	opts := []func(*sm.BlockExecutor){
		sm.BlockExecWithLogger(logger.With("module", "state")),
		sm.BockExecWithMetrics(metrics),
	}
	if cfg.SidecarPruning {
		opts = append(opts, sm.BlockExecWithSidecarPruning(cfg.SidecarRetention))
	}
	return opts
}

func createMempoolReactor(
	logger log.Logger,
	cfg *config.Config,
	appClient abciclient.Client,
	store sm.Store,
	memplMetrics *mempool.Metrics,
	peerEvents p2p.PeerEventSubscriber,
	p2pClient *client.Client,
) (service.Service, mempool.Mempool) {
	logger = logger.With("module", "mempool")

	mp := mempool.NewTxMempool(
		logger,
		cfg.Mempool,
		appClient,
		mempool.WithMetrics(memplMetrics),
		mempool.WithPreCheck(sm.TxPreCheckFromStore(store)),
		mempool.WithPostCheck(sm.TxPostCheckFromStore(store)),
		mempool.WithConsensusParamsSource(sm.ConsensusParamsFromStore(store)),
	)

	reactor := mempool.NewReactor(
		logger,
		cfg.Mempool,
		mp,
		p2pClient,
		peerEvents,
	)

	if cfg.Consensus.WaitForTxs() {
		mp.EnableTxsAvailable()
	}

	return reactor, mp
}

func createEvidenceReactor(
	logger log.Logger,
	cfg *config.Config,
	dbProvider config.DBProvider,
	store sm.Store,
	blockStore *store.BlockStore,
	peerEvents p2p.PeerEventSubscriber,
	chCreator p2p.ChannelCreator,
	metrics *evidence.Metrics,
	eventBus *eventbus.EventBus,
) (*evidence.Reactor, *evidence.Pool, closer, error) {
	evidenceDB, err := dbProvider(&config.DBContext{ID: "evidence", Config: cfg})
	if err != nil {
		return nil, nil, func() error { return nil }, fmt.Errorf("unable to initialize evidence db: %w", err)
	}

	logger = logger.With("module", "evidence")

	evidencePool := evidence.NewPool(logger, evidenceDB, store, blockStore, metrics, eventBus)
	evidenceReactor := evidence.NewReactor(logger, chCreator, peerEvents, evidencePool)

	return evidenceReactor, evidencePool, evidencePool.Close, nil
}

func createPeerManager(
	ctx context.Context,
	cfg *config.Config,
	dbProvider config.DBProvider,
	nodeID types.NodeID,
	metrics *p2p.Metrics,
	logger log.Logger,
) (*p2p.PeerManager, closer, error) {

	selfAddr, err := p2p.ParseNodeAddress(nodeID.AddressString(cfg.P2P.ExternalAddress))
	if err != nil {
		return nil, func() error { return nil }, fmt.Errorf("couldn't parse ExternalAddress %q: %w", cfg.P2P.ExternalAddress, err)
	}

	privatePeerIDs := make(map[types.NodeID]struct{})
	for _, id := range tmstrings.SplitAndTrimEmpty(cfg.P2P.PrivatePeerIDs, ",", " ") {
		privatePeerIDs[types.NodeID(id)] = struct{}{}
	}

	maxConns := cfg.P2P.EffectiveMaxConnections()

	var maxOutgoingConns uint16
	switch {
	case cfg.P2P.MaxOutgoingConnections > 0:
		maxOutgoingConns = cfg.P2P.MaxOutgoingConnections
	default:
		maxOutgoingConns = maxConns / 2
	}

	maxUpgradeConns := uint16(4)

	options := p2p.PeerManagerOptions{
		SelfAddress:               selfAddr,
		MaxConnected:              maxConns,
		MaxOutgoingConnections:    maxOutgoingConns,
		MaxIncomingConnectionTime: cfg.P2P.MaxIncomingConnectionTime,
		MaxConnectedUpgrade:       maxUpgradeConns,
		DisconnectCooldownPeriod:  2 * time.Second,
		MaxPeers:                  maxUpgradeConns + 4*maxConns,
		MinRetryTime:              250 * time.Millisecond,
		MaxRetryTime:              30 * time.Minute,
		MaxRetryTimePersistent:    5 * time.Minute,
		RetryTimeJitter:           5 * time.Second,
		PrivatePeers:              privatePeerIDs,
		Metrics:                   metrics,
	}

	peers := []p2p.NodeAddress{}
	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.PersistentPeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, func() error { return nil }, fmt.Errorf("invalid peer address %q: %w", p, err)
		}

		peers = append(peers, address)
		if !slices.Contains(options.PersistentPeers, address.NodeID) {
			options.PersistentPeers = append(options.PersistentPeers, address.NodeID)
		}
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.BootstrapPeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, func() error { return nil }, fmt.Errorf("invalid peer address %q: %w", p, err)
		}
		peers = append(peers, address)
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.WitnessArchivePeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, func() error { return nil }, fmt.Errorf("invalid witness archive peer address %q: %w", p, err)
		}
		if !slices.ContainsFunc(peers, func(a p2p.NodeAddress) bool { return a.NodeID == address.NodeID }) {
			options.OnDemandPeers = append(options.OnDemandPeers, address)
		}
	}

	peerDB, err := dbProvider(&config.DBContext{ID: "peerstore", Config: cfg})
	if err != nil {
		return nil, func() error { return nil }, fmt.Errorf("unable to initialize peer store: %w", err)
	}

	peerManager, err := p2p.NewPeerManager(ctx, nodeID, peerDB, options)
	if err != nil {
		return nil, peerDB.Close, fmt.Errorf("failed to create peer manager: %w", err)
	}
	peerManager.SetLogger(logger.With("module", "peermanager"))
	closer := func() error {
		peerManager.Close()
		return peerDB.Close()
	}
	for _, peer := range peers {
		if _, err := peerManager.Add(peer); err != nil {
			return nil, closer, fmt.Errorf("failed to add peer %q: %w", peer, err)
		}
	}

	return peerManager, closer, nil
}

// witnessArchivePeerIDs returns the node IDs listed in witness-archive-peers.
func witnessArchivePeerIDs(cfg *config.P2PConfig) ([]types.NodeID, error) {
	var ids []types.NodeID
	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.WitnessArchivePeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, fmt.Errorf("invalid witness archive peer address %q: %w", p, err)
		}
		ids = append(ids, address.NodeID)
	}
	return ids, nil
}

// witnessTrustAnchorOptions returns the block sync options of the configured
// witness trust anchor; none without one.
func witnessTrustAnchorOptions(
	cfg *config.WitnessTrustAnchorConfig,
	initialHeight int64,
) ([]blocksync.OptionFunc, error) {
	height, hash, ok, err := cfg.Parse()
	switch {
	case err != nil:
		return nil, fmt.Errorf("invalid witness-trust-anchor: %w", err)
	case !ok:
		return nil, nil
	case height < initialHeight:
		return nil, fmt.Errorf("witness-trust-anchor height %d is below the chain's initial height %d, "+
			"correct or remove the anchor", height, initialHeight)
	}
	return []blocksync.OptionFunc{
		blocksync.WithTrustAnchor(blocksync.TrustAnchor{Height: height, Hash: hash}),
	}, nil
}

// channelDescriptors lists every channel the node's reactors open, so the
// transport can create each connection with all of them. Reactors open their
// channels only after the router has started accepting and dialing peers; a
// connection created before a channel was registered would treat a peer that
// speaks on it early (e.g. a seed answering on the PEX channel) as a protocol
// violation and drop the peer with "unknown channel". Registered up front, the
// router merely drops messages for a channel no reactor has opened yet.
func channelDescriptors(cfg *config.Config) []*p2p.ChannelDescriptor {
	descs := []*p2p.ChannelDescriptor{pex.ChannelDescriptor()}
	if cfg.Mode != config.ModeSeed {
		descs = append(descs, evidence.GetChannelDescriptor())
		// p2p.ChannelDescriptors already merges the consensus and state sync
		// sets, so it is the only p2p set to pull in: adding either of them
		// again would hand the transport two descriptors per channel ID.
		for _, desc := range p2p.ChannelDescriptors(cfg) {
			descs = append(descs, desc)
		}
	}
	slices.SortFunc(descs, func(a, b *p2p.ChannelDescriptor) int { return cmp.Compare(a.ID, b.ID) })
	return descs
}

// advertisedChannels lists the channels a node reports to its peers in
// NodeInfo, derived from channelDescriptors so the two cannot drift apart.
//
// p2p.ErrorChannel is deliberately left out: nothing is ever sent to a peer on
// it. It exists so that Channel.SendError can hand a p2p.PeerError to the
// router, which consumes it locally and evicts the peer, so a peer has no use
// for knowing about it.
func advertisedChannels(cfg *config.Config) []uint16 {
	descs := channelDescriptors(cfg)
	ids := make([]uint16, 0, len(descs))
	for _, desc := range descs {
		if desc.ID == p2p.ErrorChannel {
			continue
		}
		ids = append(ids, uint16(desc.ID))
	}
	return ids
}

func createRouter(
	logger log.Logger,
	p2pMetrics *p2p.Metrics,
	nodeInfoProducer func() *types.NodeInfo,
	nodeKey types.NodeKey,
	peerManager *p2p.PeerManager,
	cfg *config.Config,
	appClient abciclient.Client,
) (*p2p.Router, error) {

	p2pLogger := logger.With("module", "p2p")

	transportConf := conn.DefaultMConnConfig()
	transportConf.FlushThrottle = cfg.P2P.FlushThrottleTimeout
	transportConf.SendRate = cfg.P2P.SendRate
	transportConf.RecvRate = cfg.P2P.RecvRate
	transportConf.MaxPacketMsgPayloadSize = cfg.P2P.MaxPacketMsgPayloadSize
	// One budget shared by every connection bounds total receive-path assembly memory.
	transportConf.RecvBudget = conn.NewRecvBudget(cfg.P2P.RecvBudgetBytes)
	transport := p2p.NewMConnTransport(
		p2pLogger, transportConf, channelDescriptors(cfg),
		mconnTransportOptions(cfg),
	)

	ep, err := p2p.NewEndpoint(nodeKey.ID.AddressString(cfg.P2P.ListenAddress))
	if err != nil {
		return nil, fmt.Errorf("p2p.listen-address %q is not a usable endpoint: %w", cfg.P2P.ListenAddress, err)
	}

	opts, err := getRouterConfig(cfg, appClient)
	if err != nil {
		return nil, err
	}

	return p2p.NewRouter(
		p2pLogger,
		p2pMetrics,
		nodeKey.PrivKey,
		peerManager,
		nodeInfoProducer,
		transport,
		ep,
		opts,
	)
}

func mconnTransportOptions(cfg *config.Config) p2p.MConnTransportOptions {
	return p2p.MConnTransportOptions{
		MaxAcceptedConnections: uint32(cfg.P2P.EffectiveMaxConnections()),
	}
}

func makeNodeInfo(
	cfg *config.Config,
	nodeKey types.NodeKey,
	proTxHash crypto.ProTxHash,
	eventSinks []indexer.EventSink,
	genDoc *types.GenesisDoc,
	versionInfo version.Consensus,
) (types.NodeInfo, error) {

	txIndexerStatus := "off"

	if indexer.IndexingEnabled(eventSinks) {
		txIndexerStatus = "on"
	}

	nodeInfo := types.NodeInfo{
		ProtocolVersion: types.ProtocolVersion{
			P2P:   version.P2PProtocol, // global
			Block: versionInfo.Block,
			App:   versionInfo.App,
		},
		NodeID:   nodeKey.ID,
		Network:  genDoc.ChainID,
		Version:  version.TMCoreSemVer,
		Channels: tmsync.NewConcurrentSlice(advertisedChannels(cfg)...),
		Moniker:  cfg.Moniker,
		Other: types.NodeInfoOther{
			TxIndex:    txIndexerStatus,
			RPCAddress: cfg.RPC.ListenAddress,
		},
		ProTxHash: proTxHash.Copy(),
	}

	nodeInfo.ListenAddr = cfg.P2P.ExternalAddress
	if nodeInfo.ListenAddr == "" {
		nodeInfo.ListenAddr = cfg.P2P.ListenAddress
	}

	return nodeInfo, nodeInfo.Validate()
}

// makeSeedNodeInfo builds the NodeInfo of a seed node. It must be called with
// the seed's own config, as makeSeedNode does: the advertised channels are
// derived from it, and a seed runs the PEX reactor only.
func makeSeedNodeInfo(
	cfg *config.Config,
	nodeKey types.NodeKey,
	genDoc *types.GenesisDoc,
	state sm.State,
) (types.NodeInfo, error) {
	nodeInfo := types.NodeInfo{
		ProtocolVersion: types.ProtocolVersion{
			P2P:   version.P2PProtocol, // global
			Block: state.Version.Consensus.Block,
			// A seed runs no application.
			App: 0,
		},
		NodeID:   nodeKey.ID,
		Network:  genDoc.ChainID,
		Version:  version.TMCoreSemVer,
		Channels: tmsync.NewConcurrentSlice(advertisedChannels(cfg)...),
		Moniker:  cfg.Moniker,
		Other: types.NodeInfoOther{
			TxIndex:    "off",
			RPCAddress: cfg.RPC.ListenAddress,
		},
	}

	nodeInfo.ListenAddr = cfg.P2P.ExternalAddress
	if nodeInfo.ListenAddr == "" {
		nodeInfo.ListenAddr = cfg.P2P.ListenAddress
	}

	return nodeInfo, nodeInfo.Validate()
}

func makeDefaultPrivval(conf *config.Config) (*privval.FilePV, error) {
	if conf.Mode == config.ModeValidator {
		pval, err := privval.LoadOrGenFilePV(conf.PrivValidator.KeyFile(), conf.PrivValidator.StateFile())
		if err != nil {
			return nil, err
		}
		return pval, nil
	}

	return nil, nil
}

// createPrivval creates and returns new PrivVal based on provided config.
func createPrivval(ctx context.Context, logger log.Logger, conf *config.Config, genDoc *types.GenesisDoc) (types.PrivValidator, error) {
	if err := conf.PrivValidator.ValidateBasic(); err != nil {
		return nil, err
	}
	switch {
	case conf.PrivValidator.CoreRPCHost != "": // DASH Core Privval
		if conf.Mode != config.ModeValidator {
			return nil, fmt.Errorf("cannot initialize PrivValidator: this node is NOT a validator")
		}

		logger.Info("Initializing Dash Core PrivValidator")

		dashCoreRPCClient, err := DefaultDashCoreRPCClient(conf, logger.With("module", dashcore.ModuleName))
		if err != nil {
			return nil, fmt.Errorf("failed to create Dash Core RPC client: %w", err)
		}

		logger.Info("Waiting for Dash Core RPC Client to be ready")
		err = dashcore.WaitForMNReady(dashCoreRPCClient, time.Second)
		if err != nil {
			return nil, fmt.Errorf("failed to wait for masternode status 'ready': %w", err)
		}
		logger.Info("Dash Core RPC Client is ready")

		// If a local port is provided for Dash Core rpc into the service to sign.
		privValidator, err := createAndStartPrivValidatorDashCoreClient(ctx,
			genDoc.QuorumType,
			dashCoreRPCClient,
			logger,
		)
		if err != nil {
			return nil, fmt.Errorf("error with private validator RPC client: %w", err)
		}
		proTxHash, err := privValidator.GetProTxHash(ctx)
		if err != nil {
			return nil, fmt.Errorf("can't get proTxHash using dash core signing: %w", err)
		}
		logger.Info("Connected to Core RPC Masternode", "proTxHash", proTxHash.String())

		return privValidator, nil
	default:
		return makeDefaultPrivval(conf)
	}
}

func createAndStartPrivValidatorDashCoreClient(
	ctx context.Context,
	defaultQuorumType btcjson.LLMQType,
	dashCoreRPCClient dashcore.Client,
	logger log.Logger,
) (types.PrivValidator, error) {
	pvsc, err := privval.NewDashCoreSignerClient(dashCoreRPCClient, defaultQuorumType, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to start private validator: %w", err)
	}

	// try to ping Core from private validator first time to make sure connection works
	err = pvsc.Ping(ctx)
	if err != nil {
		return nil, fmt.Errorf(
			"can't ping core server when starting private validator rpc client: %w",
			err,
		)
	}

	return pvsc, nil
}

func createBlockReplayer(n *nodeImpl) *consensus.BlockReplayer {
	logger := n.logger.With("module", "replayer")
	blockExec := consensus.NewReplayBlockExecutor(
		n.rpcEnv.ProxyApp,
		n.stateStore,
		n.blockStore,
		n.rpcEnv.EventBus,
		sm.BlockExecWithLogger(logger),
	)
	return consensus.NewBlockReplayer(
		n.rpcEnv.ProxyApp,
		n.stateStore,
		n.blockStore,
		n.genesisDoc,
		n.rpcEnv.EventBus,
		blockExec,
		consensus.ReplayerWithLogger(logger),
		consensus.ReplayerWithProTxHash(n.rpcEnv.ProTxHash),
	)
}

// startPrometheusServer serves Prometheus metrics on the configured address as
// work owned by owner.
func startPrometheusServer(ctx context.Context, owner *service.BaseService, logger log.Logger, cfg config.InstrumentationConfig) {
	srv := &http.Server{
		Addr:              cfg.PrometheusListenAddr,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		Handler: promhttp.InstrumentMetricHandler(
			prometheus.DefaultRegisterer, promhttp.HandlerFor(
				prometheus.DefaultGatherer,
				promhttp.HandlerOpts{MaxRequestsInFlight: cfg.MaxOpenConnections},
			),
		),
	}
	startHTTPServer(ctx, owner, logger, srv)
}

// startPProfServer serves pprof on the configured address as work owned by owner.
func startPProfServer(ctx context.Context, owner *service.BaseService, logger log.Logger, cfg config.RPCConfig) {
	srv := &http.Server{
		Addr:              cfg.PprofListenAddress,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		Handler:           http.DefaultServeMux,
	}
	startHTTPServer(ctx, owner, logger, srv)
}

// startHTTPServer binds srv.Addr and serves it until ctx is canceled. A bind
// failure is logged; the auxiliary server is skipped as before.
func startHTTPServer(ctx context.Context, owner *service.BaseService, logger log.Logger, srv *http.Server) {
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		logger.Error("failed to start HTTP server", "addr", srv.Addr, "err", err)
		return
	}
	serveOwnedHTTP(ctx, owner, srv, ln)
}

// serveOwnedHTTP serves srv on ln as work of owner. On cancellation it rejects
// new requests, cancels request contexts and closes connections, so a stalled
// client cannot block shutdown, then joins the active handlers.
func serveOwnedHTTP(ctx context.Context, owner *service.BaseService, srv *http.Server, ln net.Listener) {
	var mu sync.Mutex
	var handlers sync.WaitGroup
	stopping := false
	next := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Serialize admission with the WaitGroup join below.
		mu.Lock()
		if stopping {
			mu.Unlock()
			http.Error(w, "server is stopping", http.StatusServiceUnavailable)
			return
		}
		handlers.Add(1)
		mu.Unlock()
		defer handlers.Done()
		next.ServeHTTP(w, r)
	})
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	if !owner.Go(ctx, func(ctx context.Context) {
		<-ctx.Done()
		mu.Lock()
		stopping = true
		mu.Unlock()
		_ = srv.Close()
		handlers.Wait()
	}) {
		_ = ln.Close()
		return
	}
	// Serve closes ln, including when Close has already run.
	if !owner.Go(ctx, func(context.Context) { _ = srv.Serve(ln) }) {
		_ = ln.Close()
	}
}

// stateSyncMetricsSetter is the consensus-side surface of the state sync handoff.
type stateSyncMetricsSetter interface {
	SetStateSyncingMetrics(float64)
	SetBlockSyncingMetrics(float64)
}

// blockSyncSwitcher is the block-sync-side surface of the state sync handoff.
type blockSyncSwitcher interface {
	SwitchToBlockSync(context.Context, sm.State) error
}

// newPostStateSyncHook returns the operation state sync runs to hand over to block sync.
func newPostStateSyncHook(
	logger log.Logger,
	evPool *evidence.Pool,
	csReactor stateSyncMetricsSetter,
	bcReactor blockSyncSwitcher,
) func(context.Context, sm.State) error {
	return func(ctx context.Context, state sm.State) error {
		// The no-snapshot fallback hands over the unchanged local state that
		// OnStart already gave the pool; Update panics unless the height advances.
		// Nothing else updates the pool before block sync starts, so this
		// check-then-update cannot race.
		if state.LastBlockHeight > evPool.State().LastBlockHeight {
			evPool.Update(ctx, state, nil)
		}
		csReactor.SetStateSyncingMetrics(0)

		// TODO: Some form of orchestrator is needed here between the state
		// advancing reactors to be able to control which one of the three
		// is running
		// FIXME Very ugly to have these metrics bleed through here.
		csReactor.SetBlockSyncingMetrics(1)
		if err := bcReactor.SwitchToBlockSync(ctx, state); err != nil {
			logger.Error("failed to switch to block sync", "err", err)
			return err
		}

		return nil
	}
}
