package consensus

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/dash"
	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/proxy"
	tmpubsub "github.com/dashpay/tenderdash/internal/pubsub"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// seedParams are the parameters of a chain that has block seeds, with round
// timeouts long enough that no round of a healthy height ends in one.
func seedParams(opts ...func(*types.ConsensusParams)) *types.ConsensusParams {
	return factory.ConsensusParams(append([]func(*types.ConsensusParams){func(c *types.ConsensusParams) {
		var threshold uint64
		c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_4)
		c.Validator.VotingPowerThreshold = &threshold
		c.Block.MaxWitnessBytes, c.Block.WitnessRetention = 1<<20, 10
		c.Timeout.Propose = 3 * time.Second
		c.Timeout.Vote = time.Second
		c.Timeout.ProposerHeartbeat = time.Second
		c.Timeout.ProposerSilence = 5 * time.Second
	}}, opts...)...)
}

// requireSeed checks that block carries exactly the seed due after last, which
// is nil for the first block.
func requireSeed(t *testing.T, chainID string, valSet *types.ValidatorSet, last, block *types.Block, due bool) {
	t.Helper()
	if !due {
		require.Nil(t, block.LastBlockSeed, "height %d", block.Height)
		return
	}
	require.NotNil(t, block.LastBlockSeed, "height %d", block.Height)
	require.Equal(t, last.Height, block.LastBlockSeed.Height)
	require.NoError(t, block.LastBlockSeed.Verify(chainID, block.LastBlockID, valSet))
}

// Four validators with an application that needs the seed of every other block.
// The block after such a block carries its seed, the same on every node, in
// round 0 and without waiting for a transaction. The block after any other
// block does wait, as without seeds.
func TestReactorBlockSeeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes = 4
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_block_seed_test", newTickerFunc(), seedParams(),
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(2)})
	rts := setup(ctx, t, nodes, states, 100)
	rts.switchToConsensus(ctx)

	stateData := states[0].GetStateData()
	seeds := make(map[int64]string)
	for _, sub := range rts.subs {
		var last *types.Block
		for height := int64(1); height <= 7; height++ {
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			due := height > 1 && height%2 == 1
			requireSeed(t, stateData.state.ChainID, stateData.Validators, last, block, due)
			if due {
				seed := block.LastBlockSeed.Signature.String()
				require.Equal(t, seed, valueOr(seeds, height, seed), "the nodes hold different seeds")
				seeds[height] = seed
				require.EqualValues(t, 0, block.LastCommit.Round)
			}
			last = block
		}
	}
	require.Len(t, seeds, 3)
}

// commitCheckingSigner counts the seed shares it is asked for, and those asked
// for before the node stored the commit of the block they name.
type commitCheckingSigner struct {
	types.PrivValidator
	blocks        sm.BlockStore
	signed, early *atomic.Int32
}

func (s *commitCheckingSigner) SignSeedShare(
	ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	blockID types.BlockID,
	share *tmproto.SeedShare,
) error {
	s.signed.Add(1)
	commit := s.blocks.LoadSeenCommitAt(share.Height)
	if commit == nil || !commit.BlockID.Equals(blockID) || s.blocks.LoadBlock(share.Height) == nil {
		s.early.Add(1)
	}
	return s.PrivValidator.SignSeedShare(ctx, chainID, quorumType, quorumHash, blockID, share)
}

// No validator signs its share before it has stored the block and its commit:
// until then another block could still be chosen, knowing the value.
func TestReactorSignsNoSeedShareBeforeTheCommitIsStored(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes = 4
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_seed_order_test", newTickerFunc(), seedParams(),
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(1)})
	var signed, early atomic.Int32
	for _, cs := range states {
		cs.SetPrivValidator(ctx, &commitCheckingSigner{cs.privValidator.PrivValidator, cs.blockStore, &signed, &early})
	}
	rts := setup(ctx, t, nodes, states, 100)
	rts.switchToConsensus(ctx)
	for _, sub := range rts.subs {
		for height := int64(1); height <= 5; height++ {
			require.Equal(t, height, nextBlock(ctx, t, sub).Height)
		}
	}
	require.GreaterOrEqual(t, signed.Load(), int32(nodes*3))
	require.Zero(t, early.Load(), "of %d shares", signed.Load())
}

func valueOr(values map[int64]string, key int64, value string) string {
	if v, ok := values[key]; ok {
		return v
	}
	return value
}

// A chain that has no transactions stops at a block that leaves nothing to
// settle, and goes on by itself from one that needs a seed.
func TestReactorSeedNeedsNoTransactions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes = 4
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_block_seed_no_txs_test", newTickerFunc(), seedParams(),
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(1)}, func(c *config.Config) { c.Consensus.CreateEmptyBlocks = false })
	rts := setup(ctx, t, nodes, states, 100)
	rts.switchToConsensus(ctx)
	for _, sub := range rts.subs {
		for height := int64(1); height <= 4; height++ {
			require.Equal(t, height, nextBlock(ctx, t, sub).Height)
		}
	}
	for _, state := range states {
		require.Nil(t, state.GetStateData().RoundSkip, "nobody counts as silent")
	}
}

// seedFilterChannel drops what refuse matches of what a node sends.
type seedFilterChannel struct {
	p2p.Channel
	refuse func(p2p.Envelope) bool
}

func (ch *seedFilterChannel) Send(ctx context.Context, envelope p2p.Envelope) error {
	if ch.refuse(envelope) {
		return nil
	}
	return ch.Channel.Send(ctx, envelope)
}

// The seed needs no more than the shares of the quorum's threshold.
func TestReactorBlockSeedWithoutOneMember(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes = 4
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_block_seed_silent_test", newTickerFunc(), seedParams(),
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(1)})
	signer := &stoppableSeedSigner{PrivValidator: states[3].privValidator.PrivValidator}
	signer.stopped.Store(true)
	states[3].SetPrivValidator(ctx, signer)
	rts := setup(ctx, t, nodes, states, 100)
	rts.switchToConsensus(ctx)
	for _, sub := range rts.subs {
		for height := int64(1); height <= 5; height++ {
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			require.Equal(t, height > 1, block.LastBlockSeed != nil)
		}
	}
}

// A node that gets no share and no seed from its peers still takes part: the
// proposal carries the seed.
func TestReactorBlockSeedReachesNodeThroughProposal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes = 4
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_block_seed_deaf_test", newTickerFunc(),
		seedParams(func(c *types.ConsensusParams) { c.Timeout.Propose = time.Second }),
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(1)})
	var deaf atomic.Value
	deaf.Store(types.NodeID(""))
	rts := setupWithChannels(ctx, t, nodes, states, 100,
		func(_ types.NodeID, _ p2p.ChannelID, ch p2p.Channel) p2p.Channel {
			return &seedFilterChannel{Channel: ch, refuse: func(envelope p2p.Envelope) bool {
				switch envelope.Message.(type) {
				case *tmcons.BlockSeed:
					return true
				case *tmcons.SeedShare:
					return envelope.To == deaf.Load()
				}
				return false
			}}
		})
	for id, state := range rts.states {
		if state == states[3] {
			deaf.Store(id)
		}
	}
	rts.switchToConsensus(ctx)
	for _, sub := range rts.subs {
		for height := int64(1); height <= 5; height++ {
			require.Equal(t, height, nextBlock(ctx, t, sub).Height)
		}
	}
}

// A share can be lost on its way, and is sent again until the seed is known.
func TestReactorBlockSeedSurvivesLostShares(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const nodes = 4
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_block_seed_loss_test", newTickerFunc(), seedParams(),
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(1)})
	var mtx sync.Mutex
	lost := make(map[string]bool)
	rts := setupWithChannels(ctx, t, nodes, states, 100,
		func(from types.NodeID, _ p2p.ChannelID, ch p2p.Channel) p2p.Channel {
			return &seedFilterChannel{Channel: ch, refuse: func(envelope p2p.Envelope) bool {
				share, ok := envelope.Message.(*tmcons.SeedShare)
				if !ok {
					return false
				}
				mtx.Lock()
				defer mtx.Unlock()
				link := fmt.Sprintf("%s %s %d %X", from, envelope.To, share.Share.Height, share.Share.ValidatorProTxHash)
				first := !lost[link]
				lost[link] = true
				return first
			}}
		})
	rts.switchToConsensus(ctx)
	for _, sub := range rts.subs {
		for height := int64(1); height <= 4; height++ {
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			require.Equal(t, height > 1, block.LastBlockSeed != nil)
		}
	}
}

// Before the update that activates version 4 no message of the seed wave is
// sent and no block carries a seed, though the application's interval has begun.
func TestReactorBlockSeedActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const (
		nodes      = 4
		activation = int64(4) // the update returned at height 3 takes effect here
	)
	params := seedParams(func(c *types.ConsensusParams) {
		c.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	})
	update := *params
	update.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_4)
	states := makeConsensusStateWithApp(ctx, t, nodes, "consensus_block_seed_activation_test", newTickerFunc(), params,
		[]kvstore.OptFunc{kvstore.WithBlockSeeds(1), func(app *kvstore.Application) error {
			app.AddConsensusParamsUpdate(update.ToProto(), activation-1)
			return nil
		}})
	var lowest atomic.Int64
	lowest.Store(1 << 60)
	rts := setupWithChannels(ctx, t, nodes, states, 100,
		func(_ types.NodeID, _ p2p.ChannelID, ch p2p.Channel) p2p.Channel {
			return &seedFilterChannel{Channel: ch, refuse: func(envelope p2p.Envelope) bool {
				switch m := envelope.Message.(type) {
				case *tmcons.SeedShare:
					lowest.Store(min(lowest.Load(), m.Share.Height))
				case *tmcons.BlockSeed:
					lowest.Store(min(lowest.Load(), m.Seed.Height))
				}
				return false
			}}
		})
	rts.switchToConsensus(ctx)
	for _, sub := range rts.subs {
		for height := int64(1); height <= activation+2; height++ {
			block := nextBlock(ctx, t, sub)
			require.Equal(t, height, block.Height)
			require.Equal(t, height > activation, block.LastBlockSeed != nil, "height %d", height)
		}
	}
	require.Equal(t, activation, lowest.Load())
}

// stoppableSeedSigner refuses to sign seed shares while stopped.
type stoppableSeedSigner struct {
	types.PrivValidator
	stopped atomic.Bool
	// replaying is set while the node replays its WAL, and signedInReplay once
	// it asked for a share meanwhile.
	replaying, signedInReplay atomic.Bool
}

func (s *stoppableSeedSigner) SignSeedShare(
	ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	blockID types.BlockID,
	share *tmproto.SeedShare,
) error {
	if s.replaying.Load() {
		s.signedInReplay.Store(true)
	}
	if s.stopped.Load() {
		return errors.New("signer stopped")
	}
	return s.PrivValidator.SignSeedShare(ctx, chainID, quorumType, quorumHash, blockID, share)
}

// seedNode is the only validator of a chain, whose stores, WAL and application
// outlive its consensus state.
type seedNode struct {
	cfg    *config.Config
	genDoc *types.GenesisDoc
	app    *kvstore.Application
	states sm.Store
	blocks *store.BlockStore
	signer *stoppableSeedSigner
}

func newSeedNode(t *testing.T, name string) *seedNode {
	t.Helper()
	genDoc, privVals := factory.RandGenesisDoc(1, seedParams())
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	cfg, err := ResetConfig(t, name)
	require.NoError(t, err)
	ensureDir(t, filepath.Dir(cfg.Consensus.WalFile()), 0700)
	n := &seedNode{
		cfg:    cfg,
		genDoc: genDoc,
		states: sm.NewStore(dbm.NewMemDB()),
		blocks: store.NewBlockStore(dbm.NewMemDB()),
		signer: &stoppableSeedSigner{PrivValidator: privVals[0]},
	}
	require.NoError(t, n.states.Save(state))
	n.app = n.newApp(t)
	return n
}

func (n *seedNode) newApp(t *testing.T) *kvstore.Application {
	t.Helper()
	app, err := kvstore.NewMemoryApp(kvstore.WithBlockSeeds(1), kvstore.WithDuplicateRequestDetection(false))
	require.NoError(t, err)
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func (n *seedNode) state(t *testing.T) sm.State {
	t.Helper()
	state, err := n.states.Load()
	require.NoError(t, err)
	return state
}

// handshake syncs app with the node's stores, as at every start of a node.
func (n *seedNode) handshake(ctx context.Context, t *testing.T, app abci.Application, state sm.State) error {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	require.NoError(t, proxyApp.Start(ctx))
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
	proTxHash, err := n.signer.GetProTxHash(ctx)
	require.NoError(t, err)
	replayer := newBlockReplayer(n.states, n.blocks, n.genDoc, eventBus, proxyApp, proTxHash)
	_, err = NewHandshaker(replayer, logger, state).Handshake(ctx, proxyApp)
	cancel()
	proxyApp.Wait()
	eventBus.Wait()
	return err
}

// start starts the node, with wrap applied to its WAL if set. The returned
// function stops it.
func (n *seedNode) start(ctx context.Context, t *testing.T, wrap func(WAL) WAL, opts ...StateOption) (*State, func()) {
	t.Helper()
	require.NoError(t, n.handshake(ctx, t, n.app, n.state(t)))
	proTxHash, err := n.signer.GetProTxHash(ctx)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(dash.ContextWithProTxHash(ctx, proTxHash))
	cs := newStateWithStores(ctx, t, log.NewNopLogger(), n.cfg, n.states, n.signer, n.app, n.blocks, opts...)
	if wrap != nil {
		wal, err := cs.OpenWAL(ctx, n.cfg.Consensus.WalFile())
		require.NoError(t, err)
		cs.wal = wrap(wal)
	}
	cs.emitter.AddListener(setReplayModeEventName, func(data eventemitter.EventData) error {
		if replaying := data.(bool); !replaying {
			// Time for a goroutine that should not run yet to show itself
			time.Sleep(20 * time.Millisecond)
		}
		n.signer.replaying.Store(data.(bool))
		return nil
	})
	require.NoError(t, cs.Start(ctx))
	return cs, func() {
		cs.Stop()
		cancel()
		cs.Wait()
	}
}

// run runs the node until done reports so, and stops it again.
func (n *seedNode) run(ctx context.Context, t *testing.T, done func(*StateData) bool) {
	t.Helper()
	cs, stop := n.start(ctx, t, nil)
	defer stop()
	require.Eventually(t, func() bool {
		stateData := cs.GetStateData()
		return done(&stateData)
	}, 30*time.Second, time.Millisecond)
}

// requireSeeds checks that every block of the node's chain carries the seed of
// the one before it.
func (n *seedNode) requireSeeds(t *testing.T) {
	t.Helper()
	state := n.state(t)
	require.Nil(t, n.blocks.LoadBlock(1).LastBlockSeed)
	for height := int64(2); height <= n.blocks.Height(); height++ {
		requireSeed(t, state.ChainID, state.Validators, n.blocks.LoadBlock(height-1), n.blocks.LoadBlock(height), true)
	}
}

// The seed is due when the block before it is committed, and a node can stop at
// any point in between: before it signed, or with the seed known.
func TestStateBlockSeedAcrossRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	node := newSeedNode(t, "block_seed_restart_test")
	atGate := func(height int64) func(*StateData) bool {
		return func(s *StateData) bool { return s.Height == height && s.Step == cstypes.RoundStepNewRound }
	}

	node.signer.stopped.Store(true)
	node.run(ctx, t, atGate(2))
	require.True(t, node.state(t).LastBlockSeedRequired)
	require.Nil(t, node.blocks.LoadBlockSeed(1))

	// Still no seed after a restart that replays the WAL: the gate stays shut,
	// and no round is lost to a timeout.
	node.run(ctx, t, atGate(2))
	require.EqualValues(t, 1, node.blocks.Height())

	node.signer.stopped.Store(false)
	node.run(ctx, t, func(s *StateData) bool { return s.Height >= 4 })
	node.requireSeeds(t)
	for height := int64(2); height <= node.blocks.Height(); height++ {
		require.EqualValues(t, 0, node.blocks.LoadBlockCommit(height-1).Round)
	}

	// A stored seed is enough: nothing has to be signed again.
	last := node.blocks.Height()
	seed := sealSeed(ctx, t, node, last)
	require.NoError(t, node.blocks.SaveBlockSeed(seed))
	node.signer.stopped.Store(true)
	node.run(ctx, t, func(s *StateData) bool { return s.Height == last+2 })
	require.Equal(t, seed, node.blocks.LoadBlock(last+1).LastBlockSeed)
}

// sealSeed is the seed of the node's block at height, whether or not it signed.
func sealSeed(ctx context.Context, t *testing.T, node *seedNode, height int64) *types.BlockSeed {
	t.Helper()
	state := node.state(t)
	valSet, blockID := state.Validators, node.blocks.LoadSeenCommitAt(height).BlockID
	share := signSeedShare(t, node.signer.PrivValidator, valSet, state.ChainID, height, blockID)
	seed, err := types.RecoverBlockSeed(state.ChainID, blockID, valSet, []*types.SeedShare{share})
	require.NoError(t, err, "context %v", ctx.Err())
	return seed
}

// Wherever the node dies, it comes back and goes on. Each start ends at the
// first record its WAL has not written before: in the middle of a round, once
// the block is stored, once the seed is known, before and after the proposal.
func TestStateBlockSeedSurvivesACrashAtEveryWALRecord(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	node := newSeedNode(t, "block_seed_crash_test")
	died := make(chan error, 1)
	wal := &crashingWAL{panicCh: died, heightToStop: 6}
	starts := 0
	for {
		wal.msgIndex = 1
		cs, stop := node.start(ctx, t, func(next WAL) WAL { wal.next = next; return wal })
		starts++
		var err error
		select {
		case err = <-died:
		case <-time.After(20 * time.Second):
			stateData := cs.GetStateData()
			t.Fatalf("start %d is stuck at %d/%d/%v, seed %v", starts, stateData.Height, stateData.Round, stateData.Step, stateData.LastBlockSeed)
		}
		stop()
		if errors.As(err, &ReachedHeightToStopError{}) {
			break
		}
	}
	require.Greater(t, starts, 6)
	require.False(t, node.signer.signedInReplay.Load(), "a share was signed while the WAL was replayed")
	node.requireSeeds(t)
}

// The handshake executes stored blocks again, each with the seed it carries,
// and ends with the same need for the seed of the last one.
func TestHandshakeReplaysBlockSeeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	node := newSeedNode(t, "block_seed_handshake_test")
	node.signer.stopped.Store(false)
	stopAt := func(height int64) sm.State {
		cs, stop := node.start(ctx, t, nil, WithStopFunc(stopConsensusAtHeight(height+1, 0)))
		require.Eventually(t, func() bool { return cs.GetStateData().state.LastBlockHeight == height }, 30*time.Second, time.Millisecond)
		stop()
		return node.state(t)
	}
	before := stopAt(3)
	after := stopAt(4)
	require.EqualValues(t, 3, before.LastBlockHeight)
	require.EqualValues(t, 4, after.LastBlockHeight)
	require.True(t, after.LastBlockSeedRequired)

	t.Run("application from nothing", func(t *testing.T) {
		require.NoError(t, node.handshake(ctx, t, node.newApp(t), after))
	})
	t.Run("disagreement on the last block stops the node", func(t *testing.T) {
		wrong := after.Copy()
		wrong.LastBlockSeedRequired = false
		require.ErrorContains(t, node.handshake(ctx, t, node.app, wrong), "last_block_seed_required")
	})
	t.Run("block stored and finalized, state not saved", func(t *testing.T) {
		require.NoError(t, node.states.Save(before))
		require.NoError(t, node.handshake(ctx, t, node.app, before))
		require.True(t, node.state(t).LastBlockSeedRequired, "taken from the saved response")
	})
	t.Run("block stored, not finalized", func(t *testing.T) {
		require.NoError(t, node.states.Save(before))
		require.NoError(t, node.handshake(ctx, t, node.newApp(t), before))
		require.True(t, node.state(t).LastBlockSeedRequired)
	})
}

// seedGateTest is a node of four at height 2, whose last block needs a seed it
// does not have. The other validators are stubs.
type seedGateTest struct {
	cs      *State
	vss     []*validatorStub
	lastID  types.BlockID
	chainID string

	proposalCh <-chan tmpubsub.Message
}

func newSeedGateTest(ctx context.Context, t *testing.T, opts ...func(*types.ConsensusParams)) *seedGateTest {
	t.Helper()
	app, err := kvstore.NewMemoryApp(kvstore.WithBlockSeeds(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = app.Close() })
	cfg, err := ResetConfig(t, fmt.Sprintf("seed_gate_%d", time.Now().UnixNano()))
	require.NoError(t, err)
	state, privVals := makeGenesisState(ctx, t, cfg, genesisStateArgs{Validators: 4, Params: seedParams(opts...)})
	vals := types.TM2PB.ValidatorUpdates(state.Validators)
	_, err = app.InitChain(ctx, &abci.RequestInitChain{ValidatorSet: &vals})
	require.NoError(t, err)
	cs := newStateWithConfig(ctx, t, log.NewNopLogger(), cfg, state, privVals[0], app)
	test := &seedGateTest{cs: cs, chainID: state.ChainID}
	for i, pv := range privVals {
		test.vss = append(test.vss, newValidatorStub(pv, int32(i), state.InitialHeight))
	}
	newRoundCh := subscribe(ctx, t, cs.eventBus, types.EventQueryNewRound)
	test.proposalCh = subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal)
	startTestRound(ctx, cs, 1, 0)
	ensureNewRound(t, newRoundCh, 1, 0)
	ensureNewProposal(t, test.proposalCh, 1, 0)
	rs := cs.GetRoundState()
	test.lastID = rs.BlockID()
	signAddVotes(ctx, t, cs, tmproto.PrecommitType, test.chainID, test.lastID, test.vss[1:]...)
	ensureNewRound(t, newRoundCh, 2, 0)
	return test
}

func (test *seedGateTest) stateData() *StateData {
	stateData := test.cs.GetStateData()
	return &stateData
}

func (test *seedGateTest) share(t *testing.T, member int) *types.SeedShare {
	return signSeedShare(t, test.vss[member], test.stateData().Validators, test.chainID, 1, test.lastID)
}

func (test *seedGateTest) eventually(t *testing.T, step cstypes.RoundStepType, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return test.stateData().Step >= step }, 10*time.Second, time.Millisecond, msg)
}

// Until the seed is known the node stays before the propose step with no
// timeout running: a round costs nobody anything while the quorum signs.
func TestStateSeedGateHoldsTheRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newSeedGateTest(ctx, t, func(c *types.ConsensusParams) {
		c.Timeout.Propose, c.Timeout.Vote = 200*time.Millisecond, 100*time.Millisecond
		c.Timeout.ProposerHeartbeat, c.Timeout.ProposerSilence = 100*time.Millisecond, 300*time.Millisecond
	})
	var skipVotes atomic.Int32
	test.cs.emitter.AddListener(roundSkipVoteEventName, func(eventemitter.EventData) error {
		skipVotes.Add(1)
		return nil
	})
	require.Never(t, func() bool {
		s := test.stateData()
		return s.Round != 0 || s.Step != cstypes.RoundStepNewRound || s.LastBlockSeed != nil || s.RoundSkip != nil
	}, 1200*time.Millisecond, 10*time.Millisecond)
	require.True(t, seedGateClosed(test.stateData()))
	require.Zero(t, skipVotes.Load(), "the proposer is silent for want of the seed, which is nobody's fault")

	require.NoError(t, test.cs.seeds.offerShare(test.share(t, 1), "peer", 0, func() bool { return true }))
	require.NoError(t, test.cs.seeds.offerShare(test.share(t, 2), "peer", 0, func() bool { return true }))
	test.eventually(t, cstypes.RoundStepPropose, "its own share and two more are enough")
	seed := test.stateData().LastBlockSeed
	require.NoError(t, seed.Verify(test.chainID, test.lastID, test.stateData().Validators))
	require.Equal(t, seed, test.cs.blockStore.LoadBlockSeed(1))
}

// Transactions reported before the height starts schedule the propose step from
// the new height step, and that timeout can replace the one that starts the
// height. The node then waits in the new round step like any other.
func TestStateSeedGateReachedFromNewHeight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newSeedGateTest(ctx, t)
	stateData := test.stateData()
	stateData.updateRoundStep(0, cstypes.RoundStepNewHeight)
	require.NoError(t, stateData.Save())
	test.cs.roundScheduler.ScheduleTimeout(time.Millisecond, 2, 0, cstypes.RoundStepNewRound)
	test.eventually(t, cstypes.RoundStepNewRound, "the node starts the round")
	for _, member := range []int{1, 2} {
		require.NoError(t, test.cs.seeds.offerShare(test.share(t, member), "peer", 0, func() bool { return true }))
	}
	test.eventually(t, cstypes.RoundStepPropose, "and goes on with the seed")
}

// Others can be past the gate when this node is not: +2/3 of them prevoted in
// the round, or moved to a later one.
func TestStateSeedGateYieldsToVotes(t *testing.T) {
	for name, tc := range map[string]struct {
		round int32
	}{
		"a polka of the round":          {0},
		"the prevotes of a later round": {1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			test := newSeedGateTest(ctx, t)
			incrementHeight(test.vss[1:]...)
			for range tc.round {
				incrementRound(test.vss[1:]...)
			}
			signAddVotes(ctx, t, test.cs, tmproto.PrevoteType, test.chainID, types.BlockID{}, test.vss[1:]...)
			test.eventually(t, cstypes.RoundStepPropose, "the node follows them")
			require.Equal(t, tc.round, test.stateData().Round)
			require.Nil(t, test.stateData().LastBlockSeed)
		})
	}
}

// A proposer whose clock is behind the last block waits for it, also when
// transactions reported early have used up a timeout of the new round step.
func TestStateSeedGateThenProposerClock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newSeedGateTest(ctx, t)
	me := test.cs.privValidator.ProTxHash
	var blockTime time.Time
	// The node saves its state too, and a save over a newer one is refused.
	require.Eventually(t, func() bool {
		stateData := test.stateData()
		if err := stateData.Validators.SetProposer(me); err != nil {
			return false
		}
		if err := stateData.ProposerSelector.UpdateHeightRound(2, 0); err != nil || !stateData.isProposer(me) {
			return false
		}
		blockTime = time.Now().Add(time.Second)
		stateData.state.LastBlockTime = blockTime
		stateData.updateRoundStep(0, cstypes.RoundStepNewHeight)
		return stateData.Save() == nil
	}, 10*time.Second, time.Millisecond)
	require.True(t, test.stateData().isProposer(me))
	test.cs.roundScheduler.ScheduleTimeout(time.Millisecond, 2, 0, cstypes.RoundStepNewRound)
	test.eventually(t, cstypes.RoundStepNewRound, "the node starts the round")
	for _, member := range []int{1, 2} {
		require.NoError(t, test.cs.seeds.offerShare(test.share(t, member), "peer", 0, func() bool { return true }))
	}
	test.eventually(t, cstypes.RoundStepPropose, "the proposer goes on once its clock has caught up")
	require.False(t, time.Now().Before(blockTime))
}

// A proposer that reaches its round before the seed proposes once it has it.
func TestStateProposesLateOnceTheSeedIsKnown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	test := newSeedGateTest(ctx, t, func(c *types.ConsensusParams) { c.Timeout.Propose = 20 * time.Second })
	// Move to a round this node proposes in. Rounds after 0 have no gate.
	round := int32(-1)
	selector := test.stateData().ProposerSelector.Copy()
	for r := int32(1); r < 8 && round < 0; r++ {
		proposer, err := selector.GetProposer(2, r)
		require.NoError(t, err)
		if proposer.ProTxHash.Equal(test.cs.privValidator.ProTxHash) {
			round = r
		}
	}
	require.Positive(t, round)
	incrementHeight(test.vss[1:]...)
	for range round {
		incrementRound(test.vss[1:]...)
	}
	signAddVotes(ctx, t, test.cs, tmproto.PrevoteType, test.chainID, types.BlockID{}, test.vss[1:]...)
	require.Eventually(t, func() bool {
		return test.stateData().Round == round && test.stateData().Step >= cstypes.RoundStepPropose
	},
		10*time.Second, time.Millisecond)
	assert.Nil(t, test.stateData().Proposal, "it does not propose a block nobody could accept")

	for _, member := range []int{1, 2} {
		require.NoError(t, test.cs.seeds.offerShare(test.share(t, member), "peer", 0, func() bool { return true }))
	}
	ensureNewProposal(t, test.proposalCh, 2, round)
	require.NotNil(t, test.stateData().ProposalBlock.LastBlockSeed)
}

// nodeAtGate is a stopped node at height 2 that never signed the seed of block
// 1, and its consensus state, not started.
func nodeAtGate(ctx context.Context, t *testing.T, name string) (*seedNode, *State) {
	t.Helper()
	node := newSeedNode(t, name)
	node.signer.stopped.Store(true)
	node.run(ctx, t, func(s *StateData) bool { return s.Height == 2 && s.Step == cstypes.RoundStepNewRound })
	proTxHash, err := node.signer.GetProTxHash(ctx)
	require.NoError(t, err)
	cs := newStateWithStores(dash.ContextWithProTxHash(ctx, proTxHash), t, log.NewNopLogger(), node.cfg, node.states,
		node.signer, node.app, node.blocks)
	return node, cs
}

// A seed from the store or the WAL is checked like one from a peer.
func TestStateVerifiesASeedItDidNotCollect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	node, cs := nodeAtGate(ctx, t, "block_seed_unverified_test")
	seed := sealSeed(ctx, t, node, 1)
	forged := &types.BlockSeed{Height: 1, Signature: slices.Clone(seed.Signature)}
	forged.Signature[5] ^= 1

	for _, tc := range []struct {
		seed *types.BlockSeed
		want *types.BlockSeed
	}{{forged, nil}, {seed, seed}} {
		require.NoError(t, node.blocks.SaveBlockSeed(tc.seed))
		stateData := cs.GetStateData()
		cs.adoptStoredSeed(&stateData)
		require.Equal(t, tc.want, stateData.LastBlockSeed)

		stateData = cs.GetStateData()
		err := cs.ctrl.Dispatch(ctx, &AddBlockSeedEvent{Seed: tc.seed}, &stateData)
		require.Equal(t, tc.want == nil, err != nil, "%v", err)
		require.Equal(t, tc.want, stateData.LastBlockSeed)
	}
}

// What the wave signs is the block of the stored commit, which must be the one
// the state names.
func TestStateCollectsNoSeedForAnotherBlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, cs := nodeAtGate(ctx, t, "block_seed_other_block_test")
	stateData := cs.GetStateData()
	lastBlockID := stateData.state.LastBlockID
	stateData.state.LastBlockID.StateID = crypto.Checksum([]byte("another"))
	require.NoError(t, stateData.Save())
	cs.followSeed(ctx)
	require.False(t, cs.seeds.collecting(1))

	stateData.state.LastBlockID = lastBlockID
	require.NoError(t, stateData.Save())
	cs.followSeed(ctx)
	require.True(t, cs.seeds.collecting(1))
}

// The seed a proposal carries counts as checked only once the block passed
// validation. The node then announces it like one it recovered.
func TestStateTakesTheSeedOfAValidatedProposalOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	node, cs := nodeAtGate(ctx, t, "block_seed_proposal_test")
	var announced []*types.BlockSeed
	cs.emitter.AddListener(blockSeedEventName, func(data eventemitter.EventData) error {
		announced = append(announced, data.(*BlockSeedMessage).Seed)
		return nil
	})
	seed := sealSeed(ctx, t, node, 1)
	stateData := cs.GetStateData()
	block := stateData.state.MakeBlock(2, nil, node.blocks.LoadSeenCommitAt(1), nil, cs.privValidator.ProTxHash, 0)
	block.LastBlockSeed = seed
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	stateData.ProposalBlock, stateData.ProposalBlockParts = block, parts
	require.NoError(t, stateData.Save())
	cs.followSeed(ctx)
	require.Nil(t, cs.GetStateData().LastBlockSeed)
	require.Empty(t, announced)

	stateData.ProcessedBlockID = block.BlockID(parts)
	require.NoError(t, stateData.Save())
	cs.followSeed(ctx)
	require.Equal(t, seed, cs.GetStateData().LastBlockSeed)
	require.Equal(t, []*types.BlockSeed{seed}, announced)
}

// A seed can be stored while the node catches up, after its consensus state was
// made.
func TestReactorAdoptsStoredSeedWhenItSwitches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	node, cs := nodeAtGate(ctx, t, "block_seed_switch_test")
	require.Nil(t, cs.GetStateData().LastBlockSeed)
	require.NoError(t, node.blocks.SaveBlockSeed(sealSeed(ctx, t, node, 1)))
	setup(ctx, t, 1, []*State{cs}, 10).switchToConsensus(ctx)
	require.Eventually(t, func() bool { return cs.GetStateData().Height > 2 }, 20*time.Second, time.Millisecond,
		"nobody signs, so only the stored seed lets the node go on")
}

// recipientChannel keeps the peers it is asked to send to.
type recipientChannel struct {
	p2p.Channel
	to chan types.NodeID
}

func (ch *recipientChannel) Send(_ context.Context, envelope p2p.Envelope) error {
	ch.to <- envelope.To
	return nil
}

func TestSeedSharesGoToMembersOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, cs := nodeAtGate(ctx, t, "block_seed_members_test")
	member, stranger := NewPeerState(log.NewNopLogger(), "member"), NewPeerState(log.NewNopLogger(), "stranger")
	member.SetProTxHash(cs.GetStateData().Validators.Validators[0].ProTxHash)
	stranger.SetProTxHash(crypto.RandProTxHash())
	r := &Reactor{
		logger:         log.NewNopLogger(),
		state:          cs,
		livenessOutbox: make(chan livenessSend, 2),
		peers:          map[types.NodeID]*PeerState{"member": member, "stranger": stranger},
	}
	r.queueLiveness(livenessSend{msg: &tmcons.SeedShare{}, members: true})
	r.queueLiveness(livenessSend{msg: &tmcons.BlockSeed{}})
	ch := &recipientChannel{to: make(chan types.NodeID, 3)}
	go r.sendLiveness(ctx, ch)
	require.Equal(t, types.NodeID("member"), <-ch.to)
	require.Empty(t, <-ch.to, "the seed is broadcast, and nothing was sent to the stranger")
}

func TestReplayedBlocksLoseFieldsOfLaterVersions(t *testing.T) {
	for version, want := range map[int32][2]bool{2: {}, 3: {true, false}, 4: {true, true}} {
		block := &types.Block{WitnessPartSetHeader: &types.PartSetHeader{}, LastBlockSeed: &types.BlockSeed{}}
		params := *types.DefaultConsensusParams()
		params.Version.ConsensusVersion = version
		filterVersionedFields(block, params)
		require.Equal(t, want, [2]bool{block.WitnessPartSetHeader != nil, block.LastBlockSeed != nil}, "version %d", version)
	}
}
