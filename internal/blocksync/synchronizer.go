package blocksync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/jonboulle/clockwork"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/service"
	"github.com/dashpay/tenderdash/libs/workerpool"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

/*
eg, L = latency = 0.1s
	P = num peers = 10
	FN = num full nodes
	BS = 1kB block size
	CB = 1 Mbit/s = 128 kB/s
	CB/P = 12.8 kB
	B/S = CB/P/BS = 12.8 blocks/s

	12.8 * 0.1 = 1.28 blocks on conn
*/

const (
	requestInterval                     = 2 * time.Millisecond
	poolWorkerSize                      = 600
	maxPendingRequestsPerPeer           = 20
	defaultSyncRateIntervalBlocks int64 = 100

	// maxPendingApplyBytes is how much block data block sync may hold waiting for
	// a lower height to arrive, summed from the serialized size recorded while
	// each response was decoded. It is the limit that decides what the backlog
	// costs once blocks are large, because a count of blocks says nothing about
	// that when one block may be tens of megabytes.
	//
	// A pending response holds its block only as those bytes, the form it is
	// applied from, and not decoded as well: the block is decoded again when it
	// is applied. The size still understates the heap retained, since it covers
	// the block alone, not the commit held alongside it or the per-response
	// overhead. Read this as a budget for block data, not as the memory the
	// backlog occupies.
	maxPendingApplyBytes = 256 << 20

	// maxOutstandingHeights is how many heights may be requested and not yet
	// applied. It is the second half of the bound, not a restatement of it: the
	// byte budget can only be spent by a response that has already arrived, so a
	// height still in flight costs it nothing. Without a limit on those, an
	// empty backlog would let the producer run as far ahead as the peers and the
	// worker pool allow, and every one of those requests would land in the
	// backlog the moment a height below them went missing.
	//
	// Which of the two binds depends on block size, and they cross at
	// maxPendingApplyBytes/maxOutstandingHeights, 4 MiB a block. Below that the
	// count binds and the budget is never approached - sixty-four 2 KiB blocks
	// are 128 KiB of block data - so the common case is bounded by this limit
	// and not by the budget at all. Above it the budget binds first and stops
	// the backlog at 256 MiB however few blocks that is. Neither limit can see
	// the case the other covers.
	//
	// What the two bound together is
	//
	//	held <= maxPendingApplyBytes + maxOutstandingHeights * largest block accepted
	//	        + maxSidecarBytes
	//
	// Sidecars count in the budget: held ones by their length, and one
	// requested above the block to apply by a reservation of the largest
	// sidecar in force, so they never take it past maxPendingApplyBytes. The
	// last term is the sidecar of the block to apply, which is always requested.
	//
	// The last term is not the chain's configured maximum. The router drops
	// responses over a peer's share of the block sync channel, which is sized
	// from the chain's parameters but fits larger blocks: up to about 11 MB when
	// the parameters allow 2 MiB. With recv-budget-bytes = 0 the channel accepts
	// a message up to types.MaxBlockSizeBytes, 100 MiB, whatever the parameters
	// say. A block is not rejected for exceeding them until it is applied - which
	// is precisely what does not happen while a lower height is missing. The
	// ceiling without the share is therefore about 6.98 GB.
	//
	// Lowering maxOutstandingHeights lowers it in proportion, and is the only
	// lever on it here. 64 is the balance struck: holding that term to the
	// budget itself would mean a window of two, and even a 1 GiB allowance for
	// it gives ten, either of which throttles every chain whose peers never
	// actually send a block near the ingress limit. At a tenth of a second per
	// round trip, 64 in flight fetch several hundred blocks a second, far more
	// than applying them can consume.
	//
	// The second term is the fetch pipeline's footprint rather than the
	// backlog's, and it is not the only one of its kind: the block sync
	// channel's receive queue is sized from a RecvBufferCapacity of 1024, which
	// the default priority queue uses to size its buffers and message limit.
	// The scheduler also limits queued message bytes. These limits do not
	// include the receive queue.
	maxOutstandingHeights = 64

	// maxConsecutiveFailures is how many block requests in a row a peer may fail
	// before we drop it. Requests time out under load, and a peer serves its
	// requests one at a time, so a single failure says very little about the
	// peer. Dropping one costs the rest of its in-flight requests too.
	maxConsecutiveFailures int32 = 5

	// maxCommitBytes is what a block response may hold besides the block: a commit
	// that also fits in one consensus message.
	maxCommitBytes = 1 << 20
)

// errDuplicateBlock reports a block response for a height that is already pending
// or already applied. Requesting a height twice causes it, so the peer that
// answered is not at fault and must not be reported to the p2p layer.
var errDuplicateBlock = errors.New("block response already exists")

/*
	Peers self report their heights when we join the block synchronizer.
	Starting from our latest synchronizer.height, we request blocks
	in sequence from peers that reported higher heights than ours.
	Every so often we ask peers what height they're on so we can keep going.

	Requests are continuously made for blocks of higher heights until
	the limit is reached. If most of the requests have no available peers, and we
	are not at peer limits, we can probably switch to consensus reactor
*/

type (
	PeerAdder interface {
		AddPeer(peer PeerData)
	}
	PeerRemover interface {
		RemovePeer(peerID types.NodeID)
	}

	// Synchronizer keeps track of the block sync peers, block requests and block responses.
	Synchronizer struct {
		service.BaseService
		logger log.Logger

		lastAdvance time.Time
		// lastBlockTime is the time of the last applied block and precision the
		// synchrony precision of the state it left. Guarded by mtx.
		lastBlockTime time.Time
		precision     time.Duration
		// asked holds, for the height to apply, the peers askEveryPeer has seen
		// advertise it, and whether it asked them for it yet. Guarded by mtx.
		asked map[types.NodeID]bool

		mtx sync.RWMutex

		height int64 // the lowest key in requesters.

		clock clockwork.Clock

		// atomic
		jobProgressCounter atomic.Int32 // number of requests pending assignment or block response

		startHeight       int64
		monitorInterval   int64
		lastMonitorUpdate time.Time
		lastSyncRate      float64

		peerStore      *InMemPeerStore
		client         client.BlockClient
		applier        *blockApplier
		workerPool     *workerpool.WorkerPool
		jobGen         *jobGenerator
		pendingToApply map[int64]BlockResponse

		// pendingWitness holds served sidecars of heights not applied yet, and
		// witnessInFlight the active witness request assignments, of which
		// witnessReserved holds the bytes reserved in the backlog. segwit says
		// CONSENSUS_VERSION_3 is in force at height, and therefore at every
		// height above it; maxWitnessBytes is Block.MaxWitnessBytes in force at
		// height. Guarded by mtx.
		pendingWitness   map[int64]WitnessResponse
		witnessInFlight  map[int64]witnessRequest
		witnessReserved  map[int64]int
		nextWitnessReqID uint64
		segwit           bool
		maxWitnessBytes  int64
		// setResponseSize receives the size of the largest regular response at
		// height; may be nil.
		setResponseSize func(bytes int)
		// witnessWake wakes the witness request loop.
		witnessWake chan struct{}
		// lastUnavailableReport marks the last missing-sidecar report or
		// accepted archive request. Only the witness request loop uses it.
		lastUnavailableReport time.Time
		// rotator replaces peers while no peer holds a needed sidecar; may be nil.
		rotator PeerRotator
		// archivePeers are the peers listed in witness-archive-peers, set before
		// the synchronizer starts, and initialHeight the chain's initial height,
		// which an archive peer's witness base is.
		archivePeers     map[types.NodeID]bool
		archiveDialer    *p2p.PeerManager
		archiveRequested bool      // owned by the witness request loop
		archiveUntil     time.Time // idle deadline guarded by mtx
		initialHeight    atomic.Int64
		// archiveWarned holds the witness base last reported for a listed peer
		// whose witness base is not initialHeight. Guarded by mtx.
		archiveWarned map[types.NodeID]int64
		// anchor is the witness trust anchor, nil without one.
		anchor *TrustAnchor

		ctx context.Context
	}
	OptionFunc func(v *Synchronizer)
)

func WithWorkerPool(wp *workerpool.WorkerPool) OptionFunc {
	return func(v *Synchronizer) {
		v.workerPool = wp
	}
}

func WithLogger(logger log.Logger) OptionFunc {
	return func(v *Synchronizer) {
		v.logger = logger
	}
}

func WithClock(clock clockwork.Clock) OptionFunc {
	return func(v *Synchronizer) {
		v.clock = clock
	}
}

func WithMonitorInterval(blocks int64) OptionFunc {
	return func(v *Synchronizer) {
		if blocks > 0 {
			v.monitorInterval = blocks
		}
	}
}

// WithResponseSizeSetter has set called with the size of the largest regular
// block or witness response, at start and after each applied block. The size
// follows the consensus parameters in force at the next height to apply: the
// parameters of later heights are not known before that.
func WithResponseSizeSetter(set func(bytes int)) OptionFunc {
	return func(v *Synchronizer) {
		v.setResponseSize = set
	}
}

// NewSynchronizer returns a new Synchronizer with the height equal to start
func NewSynchronizer(start int64, client client.BlockClient, blockExec *blockApplier, opts ...OptionFunc) *Synchronizer {
	peerStore := NewInMemPeerStore()
	logger := log.NewNopLogger()
	bp := &Synchronizer{
		logger:          logger,
		clock:           clockwork.NewRealClock(),
		client:          client,
		applier:         blockExec,
		peerStore:       peerStore,
		jobGen:          newJobGenerator(start, logger, client, peerStore),
		startHeight:     start,
		height:          start,
		monitorInterval: defaultSyncRateIntervalBlocks,
		workerPool:      workerpool.New(poolWorkerSize, workerpool.WithLogger(logger)),
		pendingToApply:  map[int64]BlockResponse{},
		pendingWitness:  map[int64]WitnessResponse{},
		witnessInFlight: map[int64]witnessRequest{},
		witnessReserved: map[int64]int{},
		witnessWake:     make(chan struct{}, 1),
		archiveWarned:   map[types.NodeID]int64{},
		precision:       types.DefaultSynchronyParams().Precision,
		asked:           map[types.NodeID]bool{},
	}
	for _, opt := range opts {
		opt(bp)
	}
	if bp.anchor != nil && blockExec != nil {
		blockExec.anchor = bp.anchor
	}
	bp.peerStore.clock = bp.clock
	bp.BaseService = *service.NewBaseService(logger, "Synchronizer", bp)
	return bp
}

// setStartHeight aligns application, fetching and metrics after state sync, before Start.
func (s *Synchronizer) setStartHeight(height int64) {
	s.mtx.Lock()
	s.height = height
	s.startHeight = height
	s.mtx.Unlock()

	// Keep the generator in place: peer updates can already call RemovePeer.
	s.jobGen.mtx.Lock()
	s.jobGen.height = height
	s.jobGen.pushedBack = nil
	s.jobGen.mtx.Unlock()
}

type applicationContextKey struct{}

// Start preserves the caller's application lifetime across a block-sync handover.
func (s *Synchronizer) Start(ctx context.Context) error {
	return s.BaseService.Start(context.WithValue(ctx, applicationContextKey{}, ctx))
}

// OnStart implements service.Service by spawning requesters routine and recording
// synchronizer's start time.
func (s *Synchronizer) OnStart(ctx context.Context) error {
	if s.monitorInterval <= 0 {
		s.monitorInterval = defaultSyncRateIntervalBlocks
	}
	s.lastAdvance = s.clock.Now()
	s.lastMonitorUpdate = s.lastAdvance
	if s.applier != nil {
		state := s.applier.State()
		s.lastBlockTime = state.LastBlockTime
		s.precision = state.ConsensusParams.Synchrony.SynchronyParamsOrDefaults().Precision
		s.initialHeight.Store(state.InitialHeight)
		s.setConsensusParams(state.ConsensusParams)
		s.startAnchor(state)
	}
	s.ctx = ctx
	applicationCtx, ok := ctx.Value(applicationContextKey{}).(context.Context)
	if !ok {
		applicationCtx = ctx
	}
	s.workerPool.Run(s.ctx)
	s.Go(ctx, func(ctx context.Context) { s.runHandler(ctx, s.produceJob) })
	s.Go(ctx, func(ctx context.Context) { s.runHandler(ctx, s.askEveryPeer) })
	s.Go(ctx, func(ctx context.Context) {
		defer s.releaseArchive()
		s.runHandler(ctx, s.produceWitnessJobs)
	})
	s.Go(ctx, func(ctx context.Context) {
		s.runHandler(ctx, func(handlerCtx context.Context) error {
			// Handover cancels consumer I/O; parent cancellation also stops application.
			return s.consumeJobResult(handlerCtx, applicationCtx)
		})
	})
	return nil
}

func (s *Synchronizer) OnStop() {
	s.workerPool.Stop(context.Background())
}

func (s *Synchronizer) produceJob(ctx context.Context) error {
	if !s.jobGen.shouldJobBeGenerated(s.backlog()) {
		// TODO need to come up with a smarter way how to produce jobs without sleeping
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.clock.After(50 * time.Millisecond):
		}
		return nil
	}
	// Count the job as in-progress before Send: a worker may run it and
	// consumeJobResult may decrement before Send even returns, so incrementing
	// afterwards could drive the counter transiently negative. Every path that
	// fails to hand the job to a worker must undo this increment, otherwise the
	// in-progress count reported by GetStatus leaks upward permanently.
	s.jobProgressCounter.Add(1)
	job, err := s.jobGen.nextJob(ctx)
	if err != nil {
		s.jobProgressCounter.Add(-1)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		s.logger.Error("cannot create a next job", "error", err)
		return nil
	}
	err = s.workerPool.Send(ctx, job)
	if err != nil {
		s.jobProgressCounter.Add(-1)
		if errors.Is(err, workerpool.ErrWorkerPoolStopped) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		s.logger.Error("cannot add a job to worker-pool", "error", err)
	}
	return nil
}

func (s *Synchronizer) consumeJobResult(ctx, applyCtx context.Context) error {
	res, err := s.workerPool.Receive(ctx)
	if err != nil {
		if errors.Is(err, workerpool.ErrWorkerPoolStopped) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		s.logger.Error("cannot receive a job result from worker pool", "error", err)
		return nil
	}
	s.jobProgressCounter.Add(-1)
	if handled, apply := s.consumeWitnessResult(ctx, res); handled {
		if !apply {
			return nil
		}
		return s.applyPending(ctx, applyCtx)
	}
	if res.Err != nil {
		var bfErr *errBlockFetch
		if !errors.As(res.Err, &bfErr) {
			return nil
		}
		// A block applied meanwhile, typically from another peer asked for it
		// as well, is not fetched again.
		applyHeight, _ := s.GetStatus()
		pending := bfErr.height >= applyHeight
		var missing *client.ErrBlockNotFound
		if errors.As(bfErr.err, &missing) && missing.Height == bfErr.height {
			s.peerStore.RecordMissingBlock(bfErr.peerID, bfErr.height)
			if pending {
				s.jobGen.pushBack(bfErr.height)
			}
			return nil
		}
		if pending {
			s.jobGen.pushBack(bfErr.height)
		}
		// One failed request is usually a timeout under load, not a bad peer.
		// Dropping the peer also fails its other in-flight requests, each of
		// which drops another peer in turn, so react only to a sustained run of
		// failures.
		if !s.peerStore.AddFailure(bfErr.peerID, maxConsecutiveFailures) {
			s.logger.Debug("block request failed, keeping peer",
				"peer", bfErr.peerID,
				"height", bfErr.height,
				"error", bfErr.err)
			return nil
		}
		s.logger.Error("removing peer after too many consecutive failed block requests",
			"peer", bfErr.peerID,
			"height", bfErr.height,
			"failures", maxConsecutiveFailures,
			"error", bfErr.err)
		s.RemovePeer(bfErr.peerID)
		_ = s.client.Send(ctx, p2p.PeerError{NodeID: bfErr.peerID, Err: bfErr, ConnID: bfErr.connID})
		return nil
	}
	resp := res.Value.(*BlockResponse)
	s.peerStore.Update(resp.PeerID, AddNumPending(-1), ResetFailures())
	err = s.addBlock(*resp)
	if err != nil {
		if !errors.Is(err, errDuplicateBlock) {
			s.logger.Error("cannot add a block to the pending list",
				"height", resp.Height,
				"error", err.Error())
			_ = s.client.Send(ctx, p2p.PeerError{NodeID: resp.PeerID, Err: err, ConnID: resp.ConnID})
			return nil
		}
		// A duplicate is not the sending peer's fault, we asked more than one peer for
		// this height. Info level: a healthy sync produces none, so this is the only
		// signal an operator gets that heights are being re-requested.
		s.logger.Info("dropping duplicate block response",
			"height", resp.Height,
			"peer", resp.PeerID,
			"reason", err.Error())
	}
	return s.applyPending(ctx, applyCtx)
}

// applyPending applies what can be applied, and charges a failure to the peer
// that supplied what failed.
func (s *Synchronizer) applyPending(ctx, applyCtx context.Context) error {
	failed, err := s.applyBlock(applyCtx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Cancellation is our own doing, so no peer is at fault. The response stays
			// pending and is retried when the next result arrives.
			return err
		}
		// Charge the failure to the peer that supplied the failing block: removing it
		// also drops its pending entry, so the height is fetched from someone else.
		s.logger.Error("cannot apply a block",
			"height", failed.Height,
			"peer", failed.PeerID,
			"error", err.Error())
		if failed.sidecarNeeded {
			s.clearSidecarNeeded(failed)
		}
		s.RemovePeer(failed.PeerID)
		_ = s.client.Send(ctx, p2p.PeerError{NodeID: failed.PeerID, Err: err, ConnID: failed.ConnID})
	}
	return nil
}

// backlog reports what block sync is holding: the height it is waiting to
// apply, which is the lowest height not applied yet, and the serialized size of
// the responses held above it, which hold their blocks as those bytes; see
// maxPendingApplyBytes. Both are read under one lock, so the pair describes a
// single state and a job cannot be admitted against a height from one moment
// and a backlog from another.
//
// The size is summed on read rather than carried as a counter. pendingToApply
// holds at most maxOutstandingHeights entries, so the sum costs less than the
// two full peer scans the producing loop already runs for every job, and a
// counter would have to be kept correct by addBlock, advance and dropPeer
// independently - which is how an aggregate comes to disagree with what it
// aggregates.
func (s *Synchronizer) backlog() (applyHeight int64, pendingBytes int) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.height, s.pendingBytesLocked()
}

// pendingBytesLocked returns the size of the blocks and sidecars held. The
// caller holds mtx.
func (s *Synchronizer) pendingBytesLocked() (pendingBytes int) {
	for _, resp := range s.pendingToApply {
		pendingBytes += resp.Size
	}
	for _, witness := range s.pendingWitness {
		pendingBytes += len(witness.Witness)
	}
	for _, reserved := range s.witnessReserved {
		pendingBytes += reserved
	}
	return pendingBytes
}

// askEveryPeer asks, once a second, every peer reserveNextBlockPeers returns for
// the height block sync waits to apply.
func (s *Synchronizer) askEveryPeer(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.clock.After(time.Second):
	}
	height, peers := s.reserveNextBlockPeers()
	for _, peer := range peers {
		s.jobProgressCounter.Add(1)
		if err := s.workerPool.Send(ctx, workerpool.NewJob(blockFetchJobHandler(s.client, peer, height))); err != nil {
			s.jobProgressCounter.Add(-1)
			return err
		}
	}
	return nil
}

// reserveNextBlockPeers returns the height block sync waits to apply and, once
// block sync has stalled on it for syncTimeout, every peer to ask for it: each
// peer that advertises it, once. Blocks are applied in order, so whichever peers
// hold the requests made for that height so far must not decide how long the
// others, which may serve it at once, go unasked. The wait is as long as a
// request may take, so a link that carries blocks slowly but within their
// request deadline does not have each of them fetched from every peer.
//
// A peer is asked on the second call that finds it advertising the height, so
// the request the job producer sends when a peer first reports a new block gets
// a second to bring it, and a block served promptly is fetched once.
func (s *Synchronizer) reserveNextBlockPeers() (int64, []PeerData) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if _, received := s.pendingToApply[s.height]; received || s.clock.Since(s.lastAdvance) <= syncTimeout {
		return s.height, nil
	}
	var peers []PeerData
	for _, peer := range s.peerStore.Query(heightBetweenPeerHeightRange(s.height), 0) {
		asked, seen := s.asked[peer.peerID]
		if !seen {
			s.asked[peer.peerID] = false
			continue
		}
		if asked {
			continue
		}
		if reserved, ok := s.peerStore.reserve(peer, s.height); ok {
			s.asked[peer.peerID] = true
			peers = append(peers, reserved)
		}
	}
	return s.height, peers
}

// GetStatus returns synchronizer's height, count of in progress requests
func (s *Synchronizer) GetStatus() (int64, int32) {
	cnt := s.jobProgressCounter.Load()
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.height, cnt
}

// IsCaughtUp returns true if this node is caught up, false - otherwise.
func (s *Synchronizer) IsCaughtUp() bool {
	// Need at least 1 peer to be considered caught up.
	if s.peerStore.IsZero() {
		return false
	}
	maxHeight := s.peerStore.MaxHeight()
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.height >= maxHeight
}

// WaitForSync blocks until block sync is finished, and reports whether the node
// actually caught up and the highest peer target observed while waiting; for a
// node at the tip, the highest within maxCatchupGap of it.
//
// A stall on its own is not a reason to stop. Handing over to consensus is a
// one-way door - only the state sync path ever switches back to block sync - and
// consensus catch-up is far slower than block sync, so a node that gives up
// while it is still thousands of blocks behind stays behind. As long as some
// peer holds the block we are waiting for there is something to retry, so keep
// going and say so loudly. Give up on the stall only once no peer can serve that
// block, or once the stall has outlasted maxSyncStall within maxCatchupGap of
// the tip, so that a wedged synchronizer can still hand over rather than
// blocking forever without handing over a node consensus cannot catch up.
//
// What peers report about themselves is not verified, so it cannot be what
// keeps the node in block sync once it has caught up. The time of the last
// applied block is: the validators commit to it, and a node far behind applies
// old blocks. Once that time has been within tipRecency of the local clock for
// tipGrace, the node hands over whatever peers report, even though blocks
// arriving meanwhile keep it from stalling. The wait starts over each time the
// last block has got tipGain younger: the node is still closing the gap. A
// stall of maxSyncStall that began on a block less than staleBlockAge old ends
// block sync the same way.
//
// A witness trust anchor at or above the next height overrides all of this: block
// sync does not end, unless ctx does, before the anchor's block is applied.
func (s *Synchronizer) WaitForSync(ctx context.Context) (caughtUp bool, targetHeight int64) {
	ticker := s.clock.NewTicker(switchToConsensusIntervalSeconds * time.Second)
	defer ticker.Stop()
	// tipAge is the age of the last block at atTipSince.
	atTipSince := s.clock.Now()
	tipAge := atTipSince.Sub(s.stallSnapshot().lastBlockTime)
	// nearTarget is the highest claim seen within maxCatchupGap of the node.
	var nearTarget int64
	var heldReported time.Time
	for {
		select {
		case <-ctx.Done():
			st := s.stallSnapshot()
			return st.hasPeers && st.height >= st.maxPeerHeight, max(targetHeight, st.maxPeerHeight)
		case <-ticker.Chan():
			st := s.stallSnapshot()
			targetHeight = max(targetHeight, st.maxPeerHeight)
			nearTarget = max(nearTarget, st.maxNearHeight)
			now := s.clock.Now()
			// At the tip, claims out of reach of it must not hold back our own
			// proposals, whichever way block sync ends.
			target := targetHeight
			recent := isRecent(st.lastBlockTime, tipRecency, st.precision, now)
			if recent {
				target = nearTarget
			}
			if age := now.Sub(st.lastBlockTime); !recent || tipAge-age > tipGain {
				atTipSince, tipAge = now, age
			}
			if s.anchor.covers(st.height) {
				if now.Sub(heldReported) >= anchorReportInterval {
					heldReported = now
					s.reportHeldHandover(st)
				}
				continue
			}
			// Rotation can leave only lagging peers. Hand a missing sidecar
			// over to consensus only when the last applied block is recent.
			if st.hasPeers && st.height >= st.maxPeerHeight && (!st.awaitingSidecar || recent) {
				return true, target
			}
			// Only far back in the chain's history does the distance to what peers
			// report keep a stalled node in block sync. The age is taken when the
			// stall began, so a stall does not age a stopped chain into it.
			behindBy := st.maxServableHeight - st.height
			if isRecent(st.lastBlockTime, staleBlockAge, st.precision, now.Add(-st.stalledFor)) {
				behindBy = 0
			}
			verdict := stallVerdictFor(st.servable, behindBy, st.stalledFor, now.Sub(atTipSince))
			if st.awaitingSidecar && verdict != stopAtTip {
				// A sidecar no peer serves does not end block sync; the witness
				// request loop reports it.
				continue
			}
			switch verdict {
			case stopAtTip:
				s.logger.Warn(
					"at the tip by block time, handing over to consensus below the highest peer claim",
					"height", st.height,
					"max_peer_height", st.maxPeerHeight,
					"last_block_time", st.lastBlockTime,
				)
				return false, target
			case stopNothingToFetch:
				if st.maxPeerHeight > st.height {
					// Peers claim to be ahead yet none of them holds the block we
					// need. Worth saying: the node stops while apparently behind,
					// which otherwise looks like it gave up for no reason.
					s.logger.Error(
						"no peer can serve the next block, handing over to consensus",
						"height", st.height,
						"max_peer_height", st.maxPeerHeight,
						"stalled_for", st.stalledFor,
					)
				}
				return false, target
			case stopStalledTooLong:
				s.logger.Error(
					"block sync stalled for too long, handing over to consensus while still behind",
					"height", st.height,
					"max_peer_height", st.maxPeerHeight,
					"max_servable_height", st.maxServableHeight,
					"last_block_time", st.lastBlockTime,
					"stalled_for", st.stalledFor,
				)
				return false, target
			}
			if st.stalledFor > syncTimeout {
				s.logger.Error(
					"block sync has stalled but a peer still holds the block we need, still trying",
					"height", st.height,
					"max_peer_height", st.maxPeerHeight,
					"stalled_for", st.stalledFor,
					"max_servable_height", st.maxServableHeight,
					"behind_by", st.maxServableHeight-st.height,
				)
				continue
			}
			s.logger.Info(
				"not caught up yet",
				"height", st.height,
				"max_peer_height", st.maxPeerHeight,
				"timeout_in", syncTimeout-st.stalledFor,
			)
		}
	}
}

// isRecent reports whether blockTime, the time of the last applied block, is
// at most window old at now, and no further ahead of it than precision, the
// bound validators hold block times to. Further ahead, the local clock is behind
// the validators' and cannot tell how old the block is.
func isRecent(blockTime time.Time, window, precision time.Duration, now time.Time) bool {
	age := now.Sub(blockTime)
	return age <= window && age >= -precision
}

// stallState is one observation of what the stall verdict is formed from.
type stallState struct {
	// height is the next height to apply, waiting for stalledFor.
	height     int64
	stalledFor time.Duration
	hasPeers   bool
	// servable says some peer advertises height; maxServableHeight is the
	// highest such claim and maxPeerHeight the highest claim of any peer.
	servable          bool
	maxServableHeight int64
	maxPeerHeight     int64
	// maxNearHeight is the highest claim within maxCatchupGap of the last
	// applied block.
	maxNearHeight int64
	// lastBlockTime is the time of the last applied block and precision the
	// synchrony precision of the state it left.
	lastBlockTime time.Time
	precision     time.Duration
	// awaitingSidecar says the verified block at height waits for its sidecar.
	awaitingSidecar bool
}

// stallSnapshot reads everything the stall verdict is formed from as one
// observation: the height block sync is waiting for, how long it has been
// waiting for it, and the highest advertised and servable peer heights.
//
// Blocks are applied in order, so the current height is the only one that can
// move us forward, and whether a peer can serve that one is what decides whether
// waiting is worth anything. The highest height anyone claims cannot decide that
// - a peer whose blocks start above us has nothing we can use however high it
// claims to be. Only servable peers determine the stall gap; the overall maximum
// remains the handover target so pruning cannot erase evidence of a higher tip.
//
// They are read under one lock because advance() stamps the height, the advance
// time and the block time together under that same lock. A block applied
// concurrently therefore lands either wholly inside the snapshot or wholly
// outside it, and the verdict can never pair a height with a staleness or a
// servability measured against a different one. Read separately, it could: a
// height read before an advance, checked for servability after one, reports
// nothing to fetch while the height we had by then moved on to is served. Ending
// block sync is a one-way door, so a stop assembled from two inconsistent
// readings leaves the node in consensus catch-up it cannot leave.
func (s *Synchronizer) stallSnapshot() stallState {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	peers := s.peerStore.All()
	st := stallState{
		height:        s.height,
		stalledFor:    s.clock.Since(s.lastAdvance),
		hasPeers:      len(peers) > 0,
		lastBlockTime: s.lastBlockTime,
		precision:     s.precision,
	}
	if resp, ok := s.pendingToApply[s.height]; ok && resp.sidecarNeeded {
		_, held := s.pendingWitness[s.height]
		st.awaitingSidecar = !held
	}
	hasHeight := heightBetweenPeerHeightRange(s.height)
	for _, peer := range peers {
		st.maxPeerHeight = max(st.maxPeerHeight, peer.height)
		if peer.height < s.height+maxCatchupGap {
			st.maxNearHeight = max(st.maxNearHeight, peer.height)
		}
		if hasHeight(peer.peerID, peer) {
			st.servable = true
			st.maxServableHeight = max(st.maxServableHeight, peer.height)
		}
	}
	return st
}

// stallVerdict says what a lack of progress in block sync means.
type stallVerdict int

const (
	// keepSyncing means the stall is not a reason to stop yet
	keepSyncing stallVerdict = iota
	// stopNothingToFetch means no peer holds the block we are waiting for
	stopNothingToFetch
	// stopStalledTooLong means a peer still holds it but we have to hand over anyway
	stopStalledTooLong
	// stopAtTip means the last applied block has stayed recent for tipGrace
	stopAtTip
)

// stallVerdictFor decides what to do when block sync has made no progress for
// stalledFor, given whether any peer holds the block we are waiting for and how
// many blocks behind the highest height a servable peer claims we are.
//
// Waiting on a block someone has is a reason to keep retrying, not to stop:
// handing over to consensus is effectively irreversible, so stopping while
// behind leaves the node grinding through consensus catch-up instead. Only a
// stall on a block nobody has, or one long enough to look like a wedge with the
// tip within consensus catch-up's reach, ends block sync.
//
// servable is judged from what peers advertise about themselves, so it cannot
// distinguish a peer that has the block from one that says it does and never
// answers. maxSyncStall stays as the wall-clock backstop for that case, and for
// a synchronizer wedged on our own side, where peers are willing and able and no
// block arrives anyway - but only within maxCatchupGap of the tip. Further back
// the backstop buys nothing and costs what dashpay/tenderdash#1413 describes, so
// block sync keeps retrying and says so every interval.
//
// The caller passes no distance for a stall that began on a recent block, so
// such a stall ends at maxSyncStall whatever peers report: askEveryPeer has by
// then asked every peer advertising the block for it.
//
// atTipFor is how long the last applied block has been recent. Unlike
// stalledFor it is not reset by applying blocks, so a node following the
// network is not kept in block sync by a height nobody serves.
func stallVerdictFor(servable bool, behindBy int64, stalledFor, atTipFor time.Duration) stallVerdict {
	switch {
	case atTipFor > tipGrace:
		return stopAtTip
	case stalledFor <= syncTimeout:
		return keepSyncing
	case !servable:
		return stopNothingToFetch
	case stalledFor > maxSyncStall && behindBy <= maxCatchupGap:
		return stopStalledTooLong
	default:
		return keepSyncing
	}
}

// MaxPeerHeight returns the highest reported height.
func (s *Synchronizer) MaxPeerHeight() int64 {
	return s.peerStore.MaxHeight()
}

// LastAdvance returns the time when the last block was processed (or start
// time if no blocks were processed).
func (s *Synchronizer) LastAdvance() time.Time {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.lastAdvance
}

// AddPeer records the peer's alleged blockchain base and height. Peers report
// their range repeatedly, so for a peer we already track this only moves that
// range and leaves everything we know about its outstanding requests intact.
func (s *Synchronizer) AddPeer(peer PeerData) {
	s.peerStore.Upsert(peer)
	s.checkArchivePeer(peer)
}

// RemovePeer removes the peer with peerID from the synchronizer. If there's no peer
// with peerID, function is a no-op.
func (s *Synchronizer) RemovePeer(peerID types.NodeID) {
	heights, cancels := s.dropPeer(peerID)
	for _, cancel := range cancels {
		cancel()
	}
	// Re-queue once dropPeer released s.mtx: pushBack takes the job generator lock,
	// and holding both serializes every status read behind a peer removal.
	s.jobGen.pushBack(heights...)
}

// dropPeer deletes the peer along with its unverified pending block responses,
// pending sidecars and in-flight witness requests, returning the heights that
// have to be fetched again and the cancel functions of the released witness
// requests. A verified block awaiting its sidecar is kept so peer rotation
// disconnecting its provider does not discard it. A dropped block response must
// not be kept: it would make addBlock reject the block re-fetched in its place
// as a duplicate. A dropped sidecar or released witness request wakes the
// witness request loop so another eligible peer can fetch it.
func (s *Synchronizer) dropPeer(peerID types.NodeID) ([]int64, []context.CancelFunc) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.dropPeerLocked(peerID)
}

func (s *Synchronizer) dropPeerLocked(peerID types.NodeID) ([]int64, []context.CancelFunc) {
	var heights []int64
	for height, resp := range s.pendingToApply {
		if resp.PeerID == peerID && !resp.sidecarNeeded {
			delete(s.pendingToApply, height)
			heights = append(heights, height)
		}
	}
	wakeWitness := false
	for height, witness := range s.pendingWitness {
		if witness.PeerID == peerID {
			delete(s.pendingWitness, height)
			wakeWitness = true
		}
	}
	var cancels []context.CancelFunc
	for height, req := range s.witnessInFlight {
		if req.peerID == peerID {
			delete(s.witnessInFlight, height)
			delete(s.witnessReserved, height)
			if req.cancel != nil {
				cancels = append(cancels, req.cancel)
			}
			wakeWitness = true
		}
	}
	s.peerStore.Delete(peerID)
	delete(s.asked, peerID)
	if wakeWitness {
		s.wakeWitnessRequests()
	}
	return heights, cancels
}

// applyBlock applies pending responses in height order until the next height is
// missing, or waits for its sidecar. On failure it returns the response that
// failed to apply, so the caller can charge the peer that supplied it rather
// than an arbitrary one; for a wrong sidecar, that is the sidecar's peer.
func (s *Synchronizer) applyBlock(ctx context.Context) (BlockResponse, error) {
	for {
		resp, witness, ok := s.getPendingResponse()
		if !ok {
			return BlockResponse{}, nil
		}
		err := s.applier.ApplyBytes(ctx, resp.BlockBytes, resp.Commit, witness.Witness)
		switch {
		case errors.Is(err, errSidecarNeeded):
			s.markSidecarNeeded(resp)
			return BlockResponse{}, nil
		case errors.Is(err, errWrongSidecar):
			s.markSidecarNeeded(resp)
			return BlockResponse{PeerID: witness.PeerID, ConnID: witness.ConnID, Height: resp.Height},
				fmt.Errorf("cannot apply block: %w", err)
		case err != nil:
			return resp, fmt.Errorf("cannot apply block: %w", err)
		}
		// A prefetched sidecar can be verified and applied without ever
		// setting sidecarNeeded. Count it only after successful application.
		if s.archiveDialer != nil && witness.PeerID != "" && resp.WitnessHeader != nil && !s.anchor.covers(resp.Height) {
			owned := s.archiveDialer.OnDemandPeerID()
			s.mtx.Lock()
			if s.segwit {
				if witness.PeerID == owned {
					s.archiveUntil = s.clock.Now().Add(sidecarReportInterval)
				} else {
					s.archiveUntil = time.Time{}
				}
			}
			s.mtx.Unlock()
		}
		state := s.applier.State()
		s.advance(state.LastBlockTime, state.ConsensusParams.Synchrony.SynchronyParamsOrDefaults().Precision)
		s.setConsensusParams(state.ConsensusParams)
		s.updateMonitor()
	}
}

// getPendingResponse returns the block to apply and its sidecar, if held. A
// block that waits for its sidecar is not returned: it was verified already.
func (s *Synchronizer) getPendingResponse() (BlockResponse, WitnessResponse, bool) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	resp, ok := s.pendingToApply[s.height]
	witness, held := s.pendingWitness[s.height]
	if resp.sidecarNeeded && !held {
		return BlockResponse{}, WitnessResponse{}, false
	}
	return resp, witness, ok
}

// advance moves past the block just applied, which carries blockTime and left
// the chain with synchrony precision.
func (s *Synchronizer) advance(blockTime time.Time, precision time.Duration) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.lastBlockTime = blockTime
	s.precision = precision
	clear(s.asked)
	delete(s.pendingToApply, s.height)
	delete(s.pendingWitness, s.height)
	s.height++
	s.lastAdvance = s.clock.Now()
}

func (s *Synchronizer) updateMonitor() {
	height, syncRate, ok := s.recordSyncRate()
	if !ok {
		return
	}
	// read after recordSyncRate has released the lock, and only once we know we
	// are going to report: this is called for every applied block
	maxPeerHeight := s.peerStore.MaxHeight()
	keyvals := []interface{}{
		"height", height,
		"max_peer_height", maxPeerHeight,
		"blocks/s", syncRate,
	}
	// blocks are applied one at a time, so the per-stage averages say whether the
	// rate above is limited by building the part set, signature verification,
	// disk or the ABCI application
	if timings, measured := s.applier.Timings(); measured {
		// logged as durations rather than whole milliseconds: part set building
		// and commit verification are often sub-millisecond, and truncating them
		// to 0 would hide exactly the stages this is here to measure
		keyvals = append(keyvals,
			"partset", timings.PartSet,
			"verify", timings.Verify,
			"save", timings.Save,
			// exec, not abci: the span also covers SaveABCIResponses, the state
			// store write and the mempool update, which are ours, not the app's
			"exec", timings.Exec,
		)
	}
	s.logger.Info("block sync rate", keyvals...)
}

// recordSyncRate updates the smoothed block sync rate, once every
// monitorInterval blocks. It reports false when the current height is not a
// reporting point, in which case nothing was updated.
func (s *Synchronizer) recordSyncRate() (height int64, rate float64, ok bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if s.monitorInterval <= 0 {
		return 0, 0, false
	}
	progress := s.height - s.startHeight
	if progress <= 0 || progress%s.monitorInterval != 0 {
		return 0, 0, false
	}
	elapsed := s.clock.Since(s.lastMonitorUpdate).Seconds()
	if elapsed <= 0 {
		return 0, 0, false
	}
	// lastSyncRate is updated every monitorInterval blocks using an adaptive filter
	// to smooth the block sync rate. The value represents blocks per second.
	newSyncRate := float64(s.monitorInterval) / elapsed
	if s.lastSyncRate == 0 {
		s.lastSyncRate = newSyncRate
	} else {
		s.lastSyncRate = 0.9*s.lastSyncRate + 0.1*newSyncRate
	}
	s.lastMonitorUpdate = s.clock.Now()
	return s.height, s.lastSyncRate, true
}

// addBlock stores a block response until every lower height has been applied.
// Only heights from the current one up are ever read again, so a response for an
// already applied or already pending height is rejected with errDuplicateBlock.
// TODO: ensure that blocks come in order for each peer.
func (s *Synchronizer) addBlock(resp BlockResponse) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if resp.Height < s.height {
		return fmt.Errorf("%w (peer: %s, block height: %d already applied)",
			errDuplicateBlock, resp.PeerID, resp.Height)
	}
	_, ok := s.pendingToApply[resp.Height]
	if ok {
		return fmt.Errorf("%w (peer: %s, block height: %d)", errDuplicateBlock, resp.PeerID, resp.Height)
	}
	s.pendingToApply[resp.Height] = resp
	if resp.WitnessHeader != nil {
		s.wakeWitnessRequests()
	}
	return nil
}

func (s *Synchronizer) targetSyncBlocks() int64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.peerStore.MaxHeight() - s.startHeight + 1
}

func (s *Synchronizer) getLastSyncRate() float64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()

	return s.lastSyncRate
}

func (s *Synchronizer) runHandler(ctx context.Context, handler func(ctx context.Context) error) {
	// Drive the loop off the context, not IsRunning(): OnStart spawns this
	// goroutine before BaseService marks the service running, so reading
	// IsRunning() here could observe false and exit at birth, wedging sync.
	for ctx.Err() == nil {
		if err := handler(ctx); errors.Is(err, workerpool.ErrWorkerPoolStopped) {
			// The pool is stopping; exit instead of busy-spinning and flooding logs.
			return
		}
	}
}

// BlockResponse ...
type BlockResponse struct {
	PeerID types.NodeID
	// ConnID is the generation of the connection that delivered this response, which
	// its failures are fenced to.
	ConnID uint64
	// Height is the height of the block in BlockBytes.
	Height int64
	// BlockBytes is the block as it was committed. It is applied with the part
	// set cut from these bytes, which is what the commit's block ID describes:
	// re-encoding the decoded block need not give the same bytes. A response
	// holds the block only in this form. It is decoded when it arrives, to be
	// checked, and again when it is applied, so a response waiting for a lower
	// height holds one copy of its block, the one it is charged for.
	BlockBytes []byte
	Commit     *types.Commit
	// Size is the length of BlockBytes, what the response is charged in the
	// backlog.
	Size int
	// WitnessHeader is the witness commitment BlockBytes carry, not verified yet;
	// nil when it does not decode.
	WitnessHeader *types.PartSetHeader
	// sidecarNeeded says the applier verified the block and needs its sidecar.
	sidecarNeeded bool
	// prefetchRefused says a request for the sidecar before the block was
	// verified brought none; it is requested again once sidecarNeeded is set.
	prefetchRefused bool
}

func (r *BlockResponse) Validate() error {
	if len(r.BlockBytes) == 0 {
		return errors.New("block response without a block")
	}
	if r.Commit == nil {
		// See https://github.com/tendermint/tendermint/pull/8433#discussion_r866790631
		return fmt.Errorf("a block without a commit at height %d - possible node store corruption", r.Height)
	}
	if r.Height != r.Commit.Height {
		return fmt.Errorf("heights don't match, not adding block (block height: %d, commit height: %d)",
			r.Height,
			r.Commit.Height)
	}
	return nil
}

func BlockResponseFromProto(resp *bcproto.BlockResponse, peerID types.NodeID) (*BlockResponse, error) {
	if resp == nil {
		return nil, errors.New("invalid")
	}
	if len(resp.Block) == 0 {
		return nil, errors.New("block response without a block")
	}
	blockBytes := resp.Block
	// A repeated block field leaves the allocation of its longest occurrence
	// behind the last one, and only the length is charged to the backlog.
	if cap(blockBytes) > 2*len(blockBytes) {
		blockBytes = slices.Clone(blockBytes)
	}
	// Decoded here so that a block that does not decode is refused before it is
	// queued, and then dropped: see BlockResponse.BlockBytes.
	block, err := decodeBlock(blockBytes)
	if err != nil {
		return nil, err
	}
	var commit *types.Commit
	if resp.Commit != nil {
		commit, err = types.CommitFromProto(resp.Commit)
		if err != nil {
			return nil, err
		}
	}
	return &BlockResponse{
		PeerID:        peerID,
		Height:        block.Height,
		BlockBytes:    blockBytes,
		Commit:        commit,
		Size:          len(blockBytes),
		WitnessHeader: block.WitnessPartSetHeader,
	}, nil
}

// decodeBlock decodes a serialized tendermint.types.Block received from a peer
// before the consensus version of its height is known, its witness commitment
// included. A commitment that does not decode is skipped instead: below
// CONSENSUS_VERSION_3 it is skipped unparsed, as earlier releases skip it, and
// the applier decides with decodeBlockAt once the version is known.
func decodeBlock(blockBytes []byte) (*types.Block, error) {
	var pbb tmproto.Block
	ok, strictErr := pbb.UnmarshalWithLegacyFallback(blockBytes)
	if ok {
		block, err := types.BlockFromProto(&pbb)
		if err == nil || strictErr == nil {
			return block, err
		}
	}
	return nil, fmt.Errorf("cannot decode block: %w", strictErr)
}

// decodeBlockAt decodes a serialized tendermint.types.Block as the rules of its
// height read it: under segwit, CONSENSUS_VERSION_3, its witness commitment
// must decode; below, it is skipped unparsed, as earlier releases skip it.
func decodeBlockAt(blockBytes []byte, segwit bool) (*types.Block, error) {
	pbb := new(tmproto.Block)
	var err error
	if segwit {
		err = proto.Unmarshal(blockBytes, pbb)
	} else {
		err = pbb.UnmarshalLegacy(blockBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot decode block: %w", err)
	}
	return types.BlockFromProto(pbb)
}
