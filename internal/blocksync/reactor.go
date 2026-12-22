package blocksync

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/consensus"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/service"
	"github.com/dashpay/tenderdash/types"
)

var _ service.Service = (*Reactor)(nil)

const (
	// ask for best height every 10s
	statusUpdateIntervalSeconds = 10

	// check if we should switch to consensus reactor
	switchToConsensusIntervalSeconds = 1

	// consider block sync stalled after this duration of inactivity
	syncTimeout = 60 * time.Second

	// hand over to consensus after this duration of inactivity, even when peers
	// still report higher blocks, so that a wedged synchronizer cannot keep the
	// node out of consensus forever - but only within maxCatchupGap of the tip,
	// or when the inactivity began on a block less than staleBlockAge old
	maxSyncStall = 10 * time.Minute

	// maxCatchupGap is how far behind the highest height any peer claims the node
	// may be and still hand over to consensus on the stall backstop above when
	// its last block is older than staleBlockAge. It also bounds the claims a
	// node with a recent last block passes on as the consensus catch-up target.
	//
	// What is left after the handover is covered by consensus catch-up, which
	// moves about one block per gossip cycle: it closes a gap of a few blocks in
	// seconds and a gap of thousands never. Beyond this, block sync retrying an
	// unproductive peer set is the only route to the tip that exists, and giving
	// up on it puts a validator at heights the network committed long ago
	// (dashpay/tenderdash#1413).
	maxCatchupGap int64 = 10

	// tipRecency is the oldest the last applied block may be for the node to
	// count as at the tip. It covers the three-minute empty-block interval Dash
	// Platform runs with and a margin for extra rounds and clock skew.
	tipRecency = 5 * time.Minute

	// tipGrace is how long the node must stay at the tip before higher height
	// claims stop keeping it in block sync.
	tipGrace = 2 * syncTimeout

	// tipGain is how much younger the last applied block must get while the
	// node counts as at the tip for tipGrace to start over: the node is still
	// closing the gap, as it does when it applies blocks a quarter faster than
	// the chain commits them. One block of a slow chain does that too, once.
	tipGain = 30 * time.Second

	// staleBlockAge is how old the last applied block must be, when a stall
	// begins, for peer height claims to count in the stall backstop. It is
	// longer than any halt a restarted node is expected to help end.
	staleBlockAge = 24 * time.Hour
)

type ReactorOption func(*Reactor)

type consensusReactor interface {
	// For when we switch from block sync reactor to the consensus
	// machine.
	SwitchToConsensus(ctx context.Context, state sm.State, skipWAL bool, targetHeight int64)
}

// Reactor handles long-term catchup syncing.
type Reactor struct {
	service.BaseService
	serviceCtx context.Context
	logger     log.Logger

	// immutable
	initialState sm.State
	// store
	stateStore sm.Store

	blockExec      *sm.BlockExecutor
	store          sm.BlockStore
	synchronizer   *Synchronizer
	messageHandler *blockP2PMessageHandler
	consReactor    consensusReactor
	blockSyncFlag  *atomic.Bool

	p2pClient  *client.Client
	peerEvents p2p.PeerEventSubscriber

	metrics  *consensus.Metrics
	eventBus *eventbus.EventBus

	syncStartTime time.Time

	nodeProTxHash types.ProTxHash

	executor *blockApplier

	statusUpdateInterval time.Duration

	// synchronizerOpts are applied when the synchronizer is constructed in OnStart.
	synchronizerOpts []OptionFunc
}

// NewReactor returns new reactor instance.
func NewReactor(
	logger log.Logger,
	stateStore sm.Store,
	blockExec *sm.BlockExecutor,
	store *store.BlockStore,
	nodeProTxHash crypto.ProTxHash,
	consReactor consensusReactor,
	p2pClient *client.Client,
	peerEvents p2p.PeerEventSubscriber,
	blockSync bool,
	metrics *consensus.Metrics,
	eventBus *eventbus.EventBus,
	opts ...ReactorOption,
) *Reactor {
	r := &Reactor{
		logger:               logger,
		stateStore:           stateStore,
		blockExec:            blockExec,
		store:                store,
		consReactor:          consReactor,
		blockSyncFlag:        &atomic.Bool{},
		p2pClient:            p2pClient,
		peerEvents:           peerEvents,
		metrics:              metrics,
		eventBus:             eventBus,
		nodeProTxHash:        nodeProTxHash,
		statusUpdateInterval: statusUpdateIntervalSeconds * time.Second,
		executor: newBlockApplier(
			blockExec,
			store,
			applierWithMetrics(metrics),
			applierWithLogger(logger),
		),
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.statusUpdateInterval <= 0 {
		r.statusUpdateInterval = statusUpdateIntervalSeconds * time.Second
	}
	r.blockSyncFlag.Store(blockSync)
	r.BaseService = *service.NewBaseService(logger, "BlockSync", r)
	return r
}

// WithStatusUpdateInterval overrides the interval used to poll peers for their status updates.
func WithStatusUpdateInterval(interval time.Duration) ReactorOption {
	return func(r *Reactor) {
		if interval > 0 {
			r.statusUpdateInterval = interval
		}
	}
}

// WithSynchronizerOptions forwards options to the synchronizer built in OnStart.
func WithSynchronizerOptions(opts ...OptionFunc) ReactorOption {
	return func(r *Reactor) {
		r.synchronizerOpts = append(r.synchronizerOpts, opts...)
	}
}

// OnStart starts separate go routines for each p2p Channel and listens for
// envelopes on each. In addition, it also listens for peer updates and handles
// messages on that p2p channel accordingly. The caller must be sure to execute
// OnStop to ensure the outbound p2p Channels are closed.
//
// If blockSyncFlag is enabled, we also start the synchronizer
// If the synchronizer fails to start, an error is returned.
func (r *Reactor) OnStart(ctx context.Context) error {
	r.serviceCtx = ctx
	state, err := r.stateStore.Load()
	if err != nil {
		return err
	}
	r.initialState = state
	r.executor.state = state

	if state.LastBlockHeight != r.store.Height() {
		return fmt.Errorf("state (%v) and store (%v) height mismatch", state.LastBlockHeight, r.store.Height())
	}

	startHeight := r.store.Height() + 1
	if startHeight == 1 {
		startHeight = state.InitialHeight
	}

	syncOpts := append([]OptionFunc{WithLogger(r.logger)}, r.synchronizerOpts...)
	r.synchronizer = NewSynchronizer(startHeight, r.p2pClient, r.executor, syncOpts...)
	r.synchronizer.reportResponseSize(state.ConsensusParams) // also when block sync does not run
	if r.blockSyncFlag.Load() {
		if err := r.synchronizer.Start(ctx); err != nil {
			return err
		}
		r.Go(ctx, func(ctx context.Context) { r.requestRoutine(ctx, r.p2pClient) })
		r.Go(ctx, func(ctx context.Context) { r.poolRoutine(ctx, false) })
	}
	witnessBase := &witnessBaseReport{store: r.store, params: r.stateStore.LoadConsensusParams}
	consumer, messageHandler := consumerHandler(ctx, r.logger, r.store, r.synchronizer, witnessBase.base,
		witnessBase.witnessesActive)
	r.messageHandler = messageHandler
	r.Go(ctx, func(ctx context.Context) {
		err := r.p2pClient.Consume(ctx, consumer)
		if err != nil {
			r.logger.Error("failed to consume p2p blocksync messages", "error", err)
		}
	})
	updates := r.peerEvents(ctx, "blocksync")
	if !r.Go(ctx, func(ctx context.Context) {
		defer updates.Close()
		r.processPeerUpdates(ctx, updates, r.p2pClient, messageHandler)
	}) {
		updates.Close()
	}

	return nil
}

// OnStop shuts down the request handler and synchronizer.
func (r *Reactor) OnStop() {
	if r.messageHandler != nil {
		r.messageHandler.stop()
	}
	// Join regardless of blockSyncFlag: poolRoutine clears the flag after a Stop
	// that returns early while the synchronizer is still draining (e.g. on parent
	// cancellation). Stop and Wait are no-ops for a synchronizer never started.
	if r.synchronizer != nil {
		r.synchronizer.Stop()
		r.synchronizer.Wait()
	}
}

// OnDrain joins a synchronizer started by a handoff worker admitted before
// shutdown: OnStop may run before that worker reaches Synchronizer.Start.
func (r *Reactor) OnDrain() {
	if r.synchronizer != nil {
		r.synchronizer.Stop()
		r.synchronizer.Wait()
	}
}

// processPeerUpdate processes a PeerUpdate.
func (r *Reactor) processPeerUpdate(
	ctx context.Context,
	peerUpdate p2p.PeerUpdate,
	client *client.Client,
	messageHandler *blockP2PMessageHandler,
) {
	r.logger.Trace("received peer update", "peer", peerUpdate.NodeID, "status", peerUpdate.Status)

	// XXX: Pool#RedoRequest can sometimes give us an empty peer.
	if len(peerUpdate.NodeID) == 0 {
		return
	}
	messageHandler.handlePeerUpdate(peerUpdate)

	switch peerUpdate.Status {
	case p2p.PeerStatusUp:
		// send a status update the newly added peer
		err := client.Send(ctx, p2p.Envelope{
			To:      peerUpdate.NodeID,
			Message: messageHandler.statusResponse(),
		})
		if err != nil {
			r.synchronizer.RemovePeer(peerUpdate.NodeID)
			if err := client.Send(ctx, p2p.PeerError{
				NodeID: peerUpdate.NodeID,
				Err:    err,
			}); err != nil {
				return
			}
		}

	case p2p.PeerStatusDown:
		r.synchronizer.RemovePeer(peerUpdate.NodeID)
	}
}

// processPeerUpdates initiates a blocking process where we listen for and handle
// PeerUpdate messages. When the reactor is stopped, we will catch the signal and
// close the p2p PeerUpdatesCh gracefully.
func (r *Reactor) processPeerUpdates(
	ctx context.Context,
	peerUpdates *p2p.PeerUpdates,
	client *client.Client,
	messageHandler *blockP2PMessageHandler,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case peerUpdate := <-peerUpdates.Updates():
			r.processPeerUpdate(ctx, peerUpdate, client, messageHandler)
		}
	}
}

// SwitchToBlockSync is called by the state sync reactor when switching to fast
// sync.
func (r *Reactor) SwitchToBlockSync(ctx context.Context, state sm.State) error {
	result := make(chan error, 1)
	if !r.Go(r.serviceCtx, func(serviceCtx context.Context) {
		result <- r.switchToBlockSync(serviceCtx, state)
	}) {
		return errors.New("block sync reactor is stopping")
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Reactor) switchToBlockSync(ctx context.Context, state sm.State) error {
	r.blockSyncFlag.Store(true)
	r.initialState = state
	r.executor.UpdateState(state)
	// Without a snapshot the state is the genesis one, of a chain that may not start at 1.
	r.synchronizer.setStartHeight(max(state.LastBlockHeight+1, state.InitialHeight))

	if err := r.synchronizer.Start(ctx); err != nil {
		return err
	}

	r.syncStartTime = time.Now()

	r.Go(ctx, func(ctx context.Context) { r.requestRoutine(ctx, r.p2pClient) })
	r.Go(ctx, func(ctx context.Context) { r.poolRoutine(ctx, true) })

	if err := r.PublishStatus(types.EventDataBlockSyncStatus{
		Complete: false,
		Height:   state.LastBlockHeight,
	}); err != nil {
		return err
	}

	return nil
}

func (r *Reactor) requestRoutine(ctx context.Context, p2pClient *client.Client) {
	statusUpdateTicker := time.NewTicker(r.statusUpdateInterval)
	defer statusUpdateTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-statusUpdateTicker.C:
			err := p2pClient.GetSyncStatus(ctx)
			if err != nil {
				return
			}
		}
	}
}

// poolRoutine handles messages from the poolReactor telling the reactor what to
// do.
//
// NOTE: Don't sleep in the FOR_LOOP or otherwise slow it down!
func (r *Reactor) poolRoutine(ctx context.Context, stateSynced bool) {
	caughtUp, targetHeight := r.synchronizer.WaitForSync(ctx)
	r.synchronizer.Stop()
	r.synchronizer.Wait()
	// Wait for an application holding the applier lock and use its final state.
	state := r.executor.State()
	r.blockSyncFlag.Store(false)
	if r.consReactor != nil {
		// caughtUp is what WaitForSync actually decided on, rather than a second
		// IsCaughtUp call that races the synchronizer we just stopped
		r.consReactor.SwitchToConsensus(ctx, state, caughtUp || stateSynced, targetHeight)
	}
}

func (r *Reactor) GetMaxPeerBlockHeight() int64 {
	return r.synchronizer.MaxPeerHeight()
}

func (r *Reactor) GetTotalSyncedTime() time.Duration {
	if !r.blockSyncFlag.Load() || r.syncStartTime.IsZero() {
		return time.Duration(0)
	}
	return time.Since(r.syncStartTime)
}

func (r *Reactor) GetRemainingSyncTime() time.Duration {
	if !r.blockSyncFlag.Load() {
		return time.Duration(0)
	}
	targetSyncs := r.synchronizer.targetSyncBlocks()
	r.synchronizer.mtx.RLock()
	currentSyncs := r.store.Height() - r.synchronizer.startHeight + 1
	r.synchronizer.mtx.RUnlock()
	lastSyncRate := r.synchronizer.getLastSyncRate()
	if currentSyncs < 0 || lastSyncRate < 0.001 {
		return time.Duration(0)
	}
	remainSyncs := targetSyncs - currentSyncs
	remain := float64(remainSyncs) / lastSyncRate
	return time.Duration(int64(remain * float64(time.Second)))
}

func (r *Reactor) PublishStatus(event types.EventDataBlockSyncStatus) error {
	if r.eventBus == nil {
		return errors.New("event bus is not configured")
	}
	return r.eventBus.PublishEventBlockSyncStatus(event)
}
