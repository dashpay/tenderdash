package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	sync "github.com/sasha-s/go-deadlock"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/p2ptest"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/privval"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const interleavePatience = 90 * time.Second

var errCrashed = errors.New("the node crashed")

// crashableDB is a database of one run of a node. Once the run has crashed, no
// write of it reaches the data any more, whatever its goroutines still do.
type crashableDB struct {
	dbm.DB
	crashed *atomic.Bool
}

func (db crashableDB) guard(write func() error) error {
	if db.crashed.Load() {
		return errCrashed
	}
	return write()
}

func (db crashableDB) Set(k, v []byte) error {
	return db.guard(func() error { return db.DB.Set(k, v) })
}
func (db crashableDB) SetSync(k, v []byte) error {
	return db.guard(func() error { return db.DB.SetSync(k, v) })
}
func (db crashableDB) Delete(k []byte) error {
	return db.guard(func() error { return db.DB.Delete(k) })
}
func (db crashableDB) DeleteSync(k []byte) error {
	return db.guard(func() error { return db.DB.DeleteSync(k) })
}
func (db crashableDB) NewBatch() dbm.Batch { return crashableBatch{db.DB.NewBatch(), db} }

type crashableBatch struct {
	dbm.Batch
	db crashableDB
}

func (b crashableBatch) Write() error     { return b.db.guard(b.Batch.Write) }
func (b crashableBatch) WriteSync() error { return b.db.guard(b.Batch.WriteSync) }

// slowApp is a kvstore that takes its time to execute a block. CheckTx and
// queries do not wait for it.
type slowApp struct {
	*kvstore.Application
	work time.Duration
	// orders is set if the application does not finish a block before the order
	// of the next one is decided.
	orders sm.Store
}

func (app slowApp) PrepareProposal(ctx context.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	for app.orders != nil && ctx.Err() == nil {
		if state, err := app.orders.Load(); err != nil {
			return nil, err
		} else if state.LastBlockHeight > req.Height {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-time.After(app.work):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return app.Application.PrepareProposal(ctx, req)
}

// deafChannel loses what it receives while isDeaf is set.
type deafChannel struct {
	p2p.Channel
	isDeaf *atomic.Bool
}

func (ch deafChannel) Receive(ctx context.Context) p2p.ChannelIterator {
	return deafIterator{ch.Channel.Receive(ctx), ch.isDeaf}
}

type deafIterator struct {
	p2p.ChannelIterator
	isDeaf *atomic.Bool
}

func (it deafIterator) Next(ctx context.Context) bool {
	for it.ChannelIterator.Next(ctx) {
		if !it.isDeaf.Load() {
			return true
		}
	}
	return false
}

// dropTxs removes the transactions that nobody pays for.
func dropTxs(req abci.RequestPrepareProposal) ([]*abci.TxRecord, error) {
	records := make([]*abci.TxRecord, 0, len(req.Txs))
	for _, tx := range req.Txs {
		action := abci.TxRecord_UNMODIFIED
		if bytes.HasPrefix(tx, []byte("drop")) {
			action = abci.TxRecord_REMOVED
		}
		records = append(records, &abci.TxRecord{Action: action, Tx: tx})
	}
	return records, nil
}

// signingAudit checks what a validator signs on the completed chain, over all
// of its runs.
type signingAudit struct {
	types.PrivValidator
	t       *testing.T
	records dbm.DB
	mtx     sync.Mutex
	signed  map[int64]string
}

func (a *signingAudit) SignVote(
	ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	vote *tmproto.Vote,
	logger log.Logger,
) error {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	blockID, err := types.BlockIDFromProto(&vote.BlockID)
	if err != nil {
		return err
	}
	key := blockID.Key()
	if before, ok := a.signed[vote.Height]; ok && before != key {
		a.t.Errorf("signed two completed blocks at height %d", vote.Height)
	}
	a.signed[vote.Height] = key
	if record, _ := a.records.Get(signedBlockKey(vote.Height)); string(record) != key {
		a.t.Errorf("signed a completed block at height %d that is not on record", vote.Height)
	}
	return a.PrivValidator.SignVote(ctx, chainID, quorumType, quorumHash, vote, logger)
}

// interleavedNode is a validator. Its databases, its WAL, its application's
// file and its last-signed file outlive a run.
type interleavedNode struct {
	cfg    *config.Config
	genDoc *types.GenesisDoc
	pv     *types.MockPV
	audit  *signingAudit
	work   time.Duration
	// waitsForNext makes executing a block last until the next order is decided.
	waitsForNext bool
	// isDeaf makes the node lose every completion vote and commit of its peers.
	isDeaf atomic.Bool
	// tune changes the application of a run.
	tune func(app *kvstore.Application)

	orders, orderStates, completed, completedStates, records *dbm.MemDB

	// halted is set once a test has seen that the node completes no more blocks.
	halted bool

	run *interleavedRun
	// past sums up earlier runs.
	past InterleaveProgress
}

type interleavedRun struct {
	cancel      context.CancelFunc
	crashed     *atomic.Bool
	p2p         *p2ptest.Node
	bus         *eventbus.EventBus
	mempool     mempool.Mempool
	interleaved *Interleaved
	completions *CompletionReactor
	reactor     *Reactor
	state       *State
	// starting has the goroutine that waits to start State.
	starting sync.WaitGroup
}

type interleavedNetwork struct {
	t      *testing.T
	ctx    context.Context
	genDoc *types.GenesisDoc
	p2p    *p2ptest.Network
	nodes  []*interleavedNode
}

func newInterleavedNetwork(t *testing.T, validators int, work time.Duration) *interleavedNetwork {
	t.Helper()
	genDoc, privVals := interleavedGenesis(validators)
	return newInterleavedNetworkOf(t, genDoc, privVals, work)
}

func interleavedGenesis(validators int) (*types.GenesisDoc, []types.PrivValidator) {
	params := factory.ConsensusParams()
	params.Timeout.Propose = time.Second
	params.Timeout.Vote = 500 * time.Millisecond
	return factory.RandGenesisDoc(validators, params)
}

func newInterleavedNetworkOf(
	t *testing.T,
	genDoc *types.GenesisDoc,
	privVals []types.PrivValidator,
	work time.Duration,
) *interleavedNetwork {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	net := &interleavedNetwork{t: t, ctx: ctx, genDoc: genDoc}
	net.p2p = p2ptest.MakeNetwork(ctx, t, p2ptest.NetworkOptions{}, log.NewNopLogger())
	for i, pv := range privVals {
		cfg, err := ResetConfig(t, fmt.Sprintf("interleave_%d", i))
		require.NoError(t, err)
		ensureDir(t, filepath.Dir(cfg.Consensus.WalFile()), 0700)
		mock := pv.(*types.MockPV)
		filePV, err := privval.NewFilePVWithOptions(
			privval.WithKeyAndStateFilePaths(cfg.PrivValidator.KeyFile(), cfg.PrivValidator.StateFile()),
			privval.WithPrivateKeysMap(mock.PrivateKeys),
			privval.WithUpdateHeights(mock.UpdateHeights),
			privval.WithProTxHash(mock.ProTxHash),
		)
		require.NoError(t, err)
		require.NoError(t, filePV.Save())
		node := &interleavedNode{
			cfg: cfg, genDoc: genDoc, pv: mock, work: work,
			orders: dbm.NewMemDB(), orderStates: dbm.NewMemDB(),
			completed: dbm.NewMemDB(), completedStates: dbm.NewMemDB(), records: dbm.NewMemDB(),
		}
		node.audit = &signingAudit{PrivValidator: mock, t: t, records: node.records, signed: map[int64]string{}}
		net.nodes = append(net.nodes, node)
	}
	t.Cleanup(func() {
		net.stop(net.nodes...)
		cancel()
	})
	return net
}

// start runs a node on what its last run left behind.
func (net *interleavedNetwork) start(node *interleavedNode) {
	t := net.t
	t.Helper()
	require.Nil(t, node.run)
	ctx, cancel := context.WithCancel(net.ctx)
	ctx = dash.ContextWithProTxHash(ctx, node.pv.ProTxHash)
	run := &interleavedRun{cancel: cancel, crashed: new(atomic.Bool)}
	node.run = run
	level := log.LogLevelError
	if set := os.Getenv("INTERLEAVE_LOG"); set != "" {
		level = set
	}
	logger := log.NewTestingLoggerWithLevel(t, level).With("node", node.pv.ProTxHash.ShortString())
	db := func(db *dbm.MemDB) dbm.DB { return crashableDB{db, run.crashed} }

	run.p2p = net.p2p.MakeNode(ctx, t, node.pv.ProTxHash, p2ptest.NodeOptions{
		ChanDescr: p2p.ChannelDescriptors(node.cfg),
	})
	run.bus = eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, run.bus.Start(ctx))
	completedBus := eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, completedBus.Start(ctx))

	kv, err := kvstore.NewPersistentApp(
		kvstore.Config{Dir: filepath.Join(node.cfg.RootDir, "app"), PersistInterval: 1},
		kvstore.WithPrepareTxsFunc(dropTxs))
	require.NoError(t, err)
	if node.tune != nil {
		node.tune(kv)
	}
	orders, orderStates := store.NewBlockStore(db(node.orders)), sm.NewStore(db(node.orderStates))
	slow := slowApp{Application: kv, work: node.work}
	if node.waitsForNext {
		slow.orders = orderStates
	}
	app := abciclient.NewLocalClient(logger, slow)

	votes := NewCompletions(logger, node.genDoc.ChainID)
	run.completions = NewCompletionReactor(logger, votes, func(ctx context.Context, desc *p2p.ChannelDescriptor) (p2p.Channel, error) {
		ch, err := run.p2p.Router.OpenChannel(ctx, desc)
		return deafChannel{ch, &node.isDeaf}, err
	})
	require.NoError(t, run.completions.Start(ctx))
	run.interleaved, err = OpenInterleaved(ctx, logger.With("module", "interleave"), InterleavedParts{
		App:             app,
		GenDoc:          node.genDoc,
		Orders:          orders,
		OrderStates:     orderStates,
		Completed:       store.NewBlockStore(db(node.completed)),
		CompletedStates: sm.NewStore(db(node.completedStates)),
		Records:         db(node.records),
		EventBus:        completedBus,
		Completions:     votes,
		PrivValidator:   node.audit,
	})
	require.NoError(t, err)

	// From here on, this is an ordinary node of the chain of orders.
	orderGenesis := OrderGenesis(node.genDoc)
	state, err := orderStates.Load()
	require.NoError(t, err)
	if state.IsEmpty() {
		state, err = sm.MakeGenesisState(orderGenesis)
		require.NoError(t, err)
	}
	replayer := NewBlockReplayer(run.interleaved, orderStates, orders, orderGenesis, run.bus,
		NewReplayBlockExecutor(run.interleaved, orderStates, orders, run.bus))
	_, err = NewHandshaker(replayer, logger, state).Handshake(ctx, run.interleaved)
	require.NoError(t, err)

	pool := mempool.NewTxMempool(logger, node.cfg.Mempool, app)
	run.mempool = pool
	exec := sm.NewBlockExecutor(orderStates, run.interleaved, pool, sm.EmptyEvidencePool{}, orders, run.bus)
	run.state, err = NewState(logger, node.cfg.Consensus, orderStates, exec, orders, pool, sm.EmptyEvidencePool{}, run.bus)
	require.NoError(t, err)
	filePV, err := privval.LoadFilePV(node.cfg.PrivValidator.KeyFile(), node.cfg.PrivValidator.StateFile())
	require.NoError(t, err)
	run.state.SetPrivValidator(ctx, filePV)
	run.reactor = NewReactor(logger, run.state, run.p2p.Router.OpenChannel,
		func(ctx context.Context, name string) *p2p.PeerUpdates {
			return run.p2p.PeerManager.Subscribe(ctx, name)
		},
		run.bus, true, NopMetrics())
	require.NoError(t, run.reactor.Start(ctx))

	for _, peer := range net.p2p.Nodes {
		_, err := run.p2p.PeerManager.Add(peer.NodeAddress)
		require.NoError(t, err)
	}
	net.p2p.Nodes[run.p2p.NodeID] = run.p2p
	run.starting.Go(func() {
		if err := run.interleaved.WaitReady(ctx); err == nil {
			run.reactor.SwitchToConsensus(ctx, run.reactor.state.GetStateData().state, false, 0)
		}
	})
}

// stop crashes nodes at once: from one moment on nothing is written to their
// databases, wherever they are.
func (net *interleavedNetwork) stop(nodes ...*interleavedNode) {
	for _, node := range nodes {
		if node.run != nil {
			node.run.cancel()
			node.run.crashed.Store(true)
		}
	}
	for _, node := range nodes {
		run := node.run
		if run == nil {
			continue
		}
		node.run = nil
		run.starting.Wait()
		run.reactor.Wait()
		run.state.Wait()
		run.interleaved.Drain()
		run.completions.Wait()
		progress := run.interleaved.Progress()
		node.past.MaxLag = max(node.past.MaxLag, progress.MaxLag)
		node.past.Overlaps += progress.Overlaps
		if !node.halted {
			require.NoError(net.t, progress.Failure)
		}
		delete(net.p2p.Nodes, run.p2p.NodeID)
		run.p2p.Router.Stop()
		run.p2p.Router.Wait()
	}
}

func (net *interleavedNetwork) startAll() {
	for _, node := range net.nodes {
		net.start(node)
	}
}

// submit gives a transaction to the mempool of every node that runs, as gossip
// would.
func (net *interleavedNetwork) submit(tx string) {
	net.t.Helper()
	for _, node := range net.nodes {
		if node.run != nil {
			err := node.run.mempool.CheckTx(net.ctx, types.Tx(tx), nil, mempool.TxInfo{})
			require.NoError(net.t, err)
		}
	}
}

// height returns the last completed height of all nodes that run.
func (net *interleavedNetwork) height() int64 {
	var height int64
	for _, node := range net.nodes {
		if node.run != nil {
			height = max(height, node.run.interleaved.Progress().Completed)
		}
	}
	return height
}

// reach waits until every node that runs has completed height.
func (net *interleavedNetwork) reach(height int64) {
	net.t.Helper()
	deadline := time.Now().Add(interleavePatience)
	for _, node := range net.nodes {
		for node.run != nil {
			progress := node.run.interleaved.Progress()
			require.NoError(net.t, progress.Failure)
			if progress.Completed >= height {
				break
			}
			if time.Now().After(deadline) {
				for i, node := range net.nodes {
					if node.run != nil {
						rs := node.run.state.GetRoundState()
						net.t.Logf("node %d: %+v, voting at %d/%d/%s", i, node.run.interleaved.Progress(), rs.Height, rs.Round, rs.Step)
					}
				}
				require.FailNow(net.t, "the network is stuck", "no node to complete height %d", height)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// check compares the completed chains of all nodes, and the orders behind them.
// It returns the last height that every node has.
func (net *interleavedNetwork) check() int64 {
	t := net.t
	t.Helper()
	last := store.NewBlockStore(net.nodes[0].completed).Height()
	for _, node := range net.nodes {
		last = min(last, store.NewBlockStore(node.completed).Height())
	}
	first, firstOrders := store.NewBlockStore(net.nodes[0].completed), store.NewBlockStore(net.nodes[0].orders)
	for i, node := range net.nodes {
		own, orders := store.NewBlockStore(node.completed), store.NewBlockStore(node.orders)
		for height := int64(1); height <= last; height++ {
			require.Equal(t, first.LoadBlockMeta(height).BlockID, own.LoadBlockMeta(height).BlockID, "node %d, height %d", i, height)
			require.Equal(t, firstOrders.LoadBlockMeta(height).BlockID, orders.LoadBlockMeta(height).BlockID, "order, node %d, height %d", i, height)
			order := orders.LoadBlock(height)
			require.Equal(t, order.Time, own.LoadBlock(height).Time)
			require.Equal(t, order.ProposerProTxHash, own.LoadBlock(height).ProposerProTxHash)
			if height > InterleaveLag {
				named := own.LoadBlockMeta(height - InterleaveLag).BlockID
				require.EqualValues(t, completedMark(&named), order.AppHash)
				require.NotNil(t, carriedCommit(order.Txs))
			}
		}
	}
	return last
}

// followOrdinarily gives the completed blocks of a node to a new node that
// knows nothing of orders, by the code that block sync and the ABCI handshake
// use. It returns the transactions of the chain.
func (net *interleavedNetwork) followOrdinarily(node *interleavedNode) []string {
	t := net.t
	t.Helper()
	ctx := net.ctx
	blocks := store.NewBlockStore(node.completed)
	last := blocks.Height()
	require.Positive(t, last)
	bus := eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, bus.Start(ctx))

	newApp := func() (*kvstore.Application, abciclient.Client) {
		app, err := kvstore.NewMemoryApp()
		require.NoError(t, err)
		if node.tune != nil {
			node.tune(app)
		}
		return app, abciclient.NewLocalClient(log.NewNopLogger(), app)
	}

	// Block sync: validate each block, verify its commit, apply it, store it.
	app, client := newApp()
	states, copied := sm.NewStore(dbm.NewMemDB()), store.NewBlockStore(dbm.NewMemDB())
	genesis, err := sm.MakeGenesisState(net.genDoc)
	require.NoError(t, err)
	_, err = NewHandshaker(NewBlockReplayer(client, states, copied, net.genDoc, bus,
		NewReplayBlockExecutor(client, states, copied, bus)), log.NewNopLogger(), genesis).Handshake(ctx, client)
	require.NoError(t, err)
	state, err := states.Load()
	require.NoError(t, err)
	exec := NewReplayBlockExecutor(client, states, copied, bus)
	var txs []string
	for height := net.genDoc.InitialHeight; height <= last; height++ {
		block, commit := blocks.LoadBlock(height), blocks.LoadSeenCommitAt(height)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		blockID := block.BlockID(parts)
		require.Equal(t, net.genDoc.ChainID, block.ChainID)
		require.NoError(t, exec.ValidateBlock(ctx, state, block, types.VerifiedCommit{}), "height %d", height)
		verified, err := exec.VerifyCommit(state, blockID, height, commit)
		require.NoError(t, err, "height %d", height)
		copied.SaveBlock(block, parts, commit)
		state, err = exec.ApplyBlockWithWitnesses(ctx, state, blockID, block, sm.BlockWitnesses{}, verified.Commit(), types.VerifiedCommit{})
		require.NoError(t, err, "height %d", height)
		require.Equal(t, block.AppHash, state.LastAppHash)
		require.Equal(t, block.AppHash, app.LastCommittedState.GetAppHash())
		for _, tx := range block.Txs {
			txs = append(txs, string(tx))
		}
	}

	// The ABCI handshake: an application without a state replays the store.
	app, client = newApp()
	_, err = NewHandshaker(NewBlockReplayer(client, states, copied, net.genDoc, bus,
		NewReplayBlockExecutor(client, states, copied, bus)), log.NewNopLogger(), state).Handshake(ctx, client)
	require.NoError(t, err)
	require.Equal(t, last, app.LastCommittedState.GetHeight())
	require.Equal(t, state.LastAppHash, app.LastCommittedState.GetAppHash())
	return txs
}

func TestInterleaveOrdersBlocksWhileEarlierOnesExecute(t *testing.T) {
	net := newInterleavedNetwork(t, 5, 400*time.Millisecond)
	for _, node := range net.nodes {
		// Were an order to wait for the block below it, nothing would move.
		node.waitsForNext = true
	}
	net.startAll()
	net.reach(3)
	for i := range 10 {
		net.submit(fmt.Sprintf("key%d=value%d", i, i))
	}
	// Nobody pays for this one: it is ordered, and no client ever sees it.
	net.submit("drop=it")
	net.reach(15)
	for i, node := range net.nodes {
		progress := node.run.interleaved.Progress()
		t.Logf("node %d: %+v", i, progress)
		require.GreaterOrEqual(t, progress.Overlaps, 15)
		require.EqualValues(t, 2, progress.MaxLag)
		require.Equal(t, 1, progress.LeftOut)
	}
	net.stop(net.nodes...)
	require.GreaterOrEqual(t, net.check(), int64(15))
	txs := net.followOrdinarily(net.nodes[2])
	require.Len(t, txs, 10)
	require.NotContains(t, txs, "drop=it")
}

func TestInterleaveCompletesTheSameBlocksAfterANodeCrashes(t *testing.T) {
	const work = 300 * time.Millisecond
	net := newInterleavedNetwork(t, 5, work)
	net.startAll()
	net.reach(3)
	open := 0
	for turn := range 10 {
		node := net.nodes[turn%len(net.nodes)]
		// Somewhere in the time a block executes, or in the votes that complete it.
		time.Sleep(work * time.Duration(turn%9) / 9)
		require.Eventually(t, func() bool {
			progress := node.run.interleaved.Progress()
			return progress.Ordered > progress.Completed
		}, interleavePatience, time.Millisecond)
		net.stop(node)
		if store.NewBlockStore(node.orders).Height() > store.NewBlockStore(node.completed).Height() {
			open++
		}
		net.submit(fmt.Sprintf("key%d=value%d", turn, turn))
		height := net.height() + 2
		net.reach(height)
		net.start(node)
		net.reach(height)
	}
	net.reach(net.height() + 3)
	net.stop(net.nodes...)
	t.Logf("%d of 10 crashes had an open order", open)
	require.GreaterOrEqual(t, open, 5)
	last := net.check()
	for _, node := range net.nodes {
		require.LessOrEqual(t, node.past.MaxLag, int64(2))
	}
	require.Len(t, net.followOrdinarily(net.nodes[0]), 10)
	t.Logf("%d blocks", last)
}

func TestInterleaveGoesOnAfterAllNodesCrashAtOnce(t *testing.T) {
	const work = 300 * time.Millisecond
	net := newInterleavedNetwork(t, 5, work)
	net.startAll()
	open := 0
	for turn := range 8 {
		net.reach(net.height() + 2)
		net.submit(fmt.Sprintf("key%d=value%d", turn, turn))
		time.Sleep(work * time.Duration(turn) / 8)
		net.stop(net.nodes...)
		for i, node := range net.nodes {
			ordered, completed := store.NewBlockStore(node.orders).Height(), store.NewBlockStore(node.completed).Height()
			t.Logf("crash %d, node %d: ordered %d, completed %d", turn, i, ordered, completed)
			if ordered > completed {
				open++
			}
		}
		net.startAll()
	}
	net.reach(net.height() + 3)
	net.stop(net.nodes...)
	require.GreaterOrEqual(t, open, 20)
	net.check()
	for _, node := range net.nodes {
		require.LessOrEqual(t, node.past.MaxLag, int64(2))
	}
	net.followOrdinarily(net.nodes[1])
}

// Three nodes complete a block and the other two do not. The two cannot make a
// quorum for it, and the three are done with it when all of them come back.
func TestInterleaveGoesOnAfterACrashBetweenTheCompletions(t *testing.T) {
	net := newInterleavedNetwork(t, 5, 50*time.Millisecond)
	net.startAll()
	for turn := range 4 {
		net.reach(net.height() + 2)
		late := []*interleavedNode{net.nodes[turn], net.nodes[turn+1]}
		for _, node := range late {
			node.isDeaf.Store(true)
		}
		completed := func(node *interleavedNode) int64 { return node.run.interleaved.Progress().Completed }
		require.Eventually(t, func() bool {
			ahead := 0
			for _, node := range net.nodes {
				if completed(node) > max(completed(late[0]), completed(late[1])) {
					ahead++
				}
			}
			return ahead == 3
		}, interleavePatience, time.Millisecond)
		net.stop(net.nodes...)
		for i, node := range net.nodes {
			t.Logf("crash %d, node %d: ordered %d, completed %d", turn, i,
				store.NewBlockStore(node.orders).Height(), store.NewBlockStore(node.completed).Height())
			node.isDeaf.Store(false)
		}
		net.startAll()
		net.reach(net.height() + 3)
	}
	net.stop(net.nodes...)
	net.check()
	net.followOrdinarily(net.nodes[1])
}

// A node comes back when its peers do not keep the commits any more that it
// lacks, and has many orders to catch up on.
func TestInterleaveCatchesUpAfterALongStop(t *testing.T) {
	net := newInterleavedNetwork(t, 5, 50*time.Millisecond)
	net.startAll()
	net.reach(3)
	node := net.nodes[2]
	require.Eventually(t, func() bool {
		progress := node.run.interleaved.Progress()
		return progress.Ordered > progress.Completed
	}, interleavePatience, time.Millisecond)
	net.stop(node)
	height := net.height() + 2*completionsKept
	net.reach(height)
	net.submit("late=one")
	net.start(node)
	net.reach(height)
	net.reach(net.height() + 2)
	net.stop(net.nodes...)
	require.Greater(t, net.check(), height)
	net.followOrdinarily(node)
}

// The members of the quorum stay and only its keys change, at height 5 of the
// completed chain and at height 7 of the orders.
func TestInterleaveHandsOverToNewQuorumKeys(t *testing.T) {
	const height = 4
	genDoc, privVals := interleavedGenesis(5)
	proTxHashes := make([]crypto.ProTxHash, len(privVals))
	for i, pv := range privVals {
		proTxHashes[i] = pv.(*types.MockPV).ProTxHash
	}
	next, nextPrivVals := types.GenerateValidatorSet(types.NewValSetParam(proTxHashes))
	for _, pv := range privVals {
		for _, nextPV := range nextPrivVals {
			if mock, nextMock := pv.(*types.MockPV), nextPV.(*types.MockPV); mock.ProTxHash.Equal(nextMock.ProTxHash) {
				mock.PrivateKeys[next.QuorumHash.String()] = nextMock.PrivateKeys[next.QuorumHash.String()]
			}
		}
	}
	net := newInterleavedNetworkOf(t, genDoc, privVals, 100*time.Millisecond)
	for _, node := range net.nodes {
		node.tune = func(app *kvstore.Application) {
			app.AddValidatorSetUpdate(types.TM2PB.ValidatorUpdates(next), height)
		}
	}
	net.startAll()
	net.reach(height + 1)
	net.stop(net.nodes...)
	net.startAll()
	net.reach(12)
	net.stop(net.nodes...)
	net.check()
	completed, orders := store.NewBlockStore(net.nodes[0].completed), store.NewBlockStore(net.nodes[0].orders)
	for at := int64(1); at <= 12; at++ {
		require.Equal(t, at > height, completed.LoadSeenCommitAt(at).QuorumHash.Equal(next.QuorumHash), "height %d", at)
		require.Equal(t, at > height+2, orders.LoadSeenCommitAt(at).QuorumHash.Equal(next.QuorumHash), "order %d", at)
	}
	net.followOrdinarily(net.nodes[1])
}

// This is a limit of the design, not a wish. The orders of the two heights
// after a rotation are proposed by the old quorum, and the header of an
// ordinary block must name a proposer of the new one. Nobody completes the
// first of them.
func TestInterleaveStopsWhenOtherValidatorsTakeOver(t *testing.T) {
	const height = 4
	genDoc, privVals := interleavedGenesis(5)
	next, nextPrivVals := types.GenerateValidatorSet(types.NewValSetParam(crypto.RandProTxHashes(5)))
	net := newInterleavedNetworkOf(t, genDoc, append(privVals, nextPrivVals...), 50*time.Millisecond)
	for _, node := range net.nodes {
		node.tune = func(app *kvstore.Application) {
			app.AddValidatorSetUpdate(types.TM2PB.ValidatorUpdates(next), height)
		}
	}
	net.startAll()
	for i, node := range net.nodes {
		require.Eventually(t, func() bool { return node.run.interleaved.Progress().Failure != nil },
			interleavePatience, 10*time.Millisecond, "node %d", i)
		progress := node.run.interleaved.Progress()
		require.ErrorContains(t, progress.Failure, "is not a validator")
		require.EqualValues(t, height, progress.Completed)
		node.halted = true
	}
}

func TestInterleaveSignsOneCompletedBlockForEachHeight(t *testing.T) {
	records := dbm.NewMemDB()
	first, second := factory.MakeBlockID(), factory.MakeBlockID()
	for range 2 { // the second time stands for a restart
		il := &Interleaved{parts: InterleavedParts{Records: records}}
		ok, err := il.record(7, first)
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = il.record(7, second)
		require.NoError(t, err)
		require.False(t, ok)
	}
}

func TestInterleaveRefusesOtherRoundsOfCompletions(t *testing.T) {
	completions := NewCompletions(log.NewNopLogger(), "chain")
	for _, round := range []int32{1, math.MaxInt32} {
		vote := &types.Vote{
			Type: tmproto.PrecommitType, Height: 1, Round: round, BlockID: factory.MakeBlockID(),
			ValidatorProTxHash: crypto.RandProTxHash(), BlockSignature: crypto.CRandBytes(types.SignatureSize),
		}
		_, err := completions.receive(&tmcons.Vote{Vote: vote.ToProto()})
		require.ErrorContains(t, err, "a vote that completes nothing")
		commit := &types.Commit{
			Height: 1, Round: round, BlockID: vote.BlockID,
			QuorumHash: crypto.RandQuorumHash(), ThresholdBlockSignature: vote.BlockSignature,
		}
		_, err = completions.receive(&tmcons.Commit{Commit: commit.ToProto()})
		require.ErrorContains(t, err, "completes nothing")
	}
	require.Empty(t, completions.earlyVotes)
	require.Empty(t, completions.earlyCommits)
}

// A signature on an order must be worth nothing on the chain that clients see.
func TestInterleaveOrderVotesHaveTheirOwnDomain(t *testing.T) {
	genDoc, privVals := factory.RandGenesisDoc(3, factory.ConsensusParams())
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	order := OrderGenesis(genDoc)
	vote := &types.Vote{
		Type: tmproto.PrecommitType, Height: 7, BlockID: factory.MakeBlockID(),
		ValidatorProTxHash: state.Validators.Validators[0].ProTxHash,
	}
	pb := vote.ToProto()
	item := types.MakeBlockSignItem(genDoc.ChainID, pb, state.Validators.QuorumType, state.Validators.QuorumHash)
	orderItem := types.MakeBlockSignItem(order.ChainID, pb, state.Validators.QuorumType, state.Validators.QuorumHash)
	require.Equal(t, types.BlockRequestID(7, 0), item.ID)
	require.NotEqual(t, item.ID, orderItem.ID)

	for _, pv := range privVals {
		proTxHash, err := pv.GetProTxHash(context.Background())
		require.NoError(t, err)
		if !proTxHash.Equal(vote.ValidatorProTxHash) {
			continue
		}
		require.NoError(t, pv.SignVote(context.Background(), order.ChainID, state.Validators.QuorumType, state.Validators.QuorumHash, pb, log.NewNopLogger()))
		require.NoError(t, vote.PopulateSignsFromProto(pb))
		validator := state.Validators.Validators[0]
		require.NoError(t, vote.Verify(order.ChainID, state.Validators.QuorumType, state.Validators.QuorumHash, validator.PubKey, proTxHash))
		require.Error(t, vote.Verify(genDoc.ChainID, state.Validators.QuorumType, state.Validators.QuorumHash, validator.PubKey, proTxHash))
	}
}
