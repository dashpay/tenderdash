package statesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	stdsync "sync"
	"sync/atomic"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/proxy"
	sm "github.com/dashpay/tenderdash/internal/state"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	tmmath "github.com/dashpay/tenderdash/libs/math"
	"github.com/dashpay/tenderdash/light"
	ssproto "github.com/dashpay/tenderdash/proto/tendermint/statesync"
	"github.com/dashpay/tenderdash/types"
)

const (

	// chunkTimeout is the timeout while waiting for the next chunk from the chunk queue.
	chunkTimeout = 2 * time.Minute

	// minimumDiscoveryTime is the lowest allowable time for a
	// SyncAny discovery time.
	minimumDiscoveryTime = 5 * time.Second
	// chunkRequestSendTimeout is the timeout sending chunk requests to peers.
	chunkRequestSendTimeout = 5 * time.Second

	dequeueChunkIDTimeoutDefault = 2 * time.Second
)

var (
	// errAbort is returned by Sync() when snapshot restoration is aborted.
	errAbort = errors.New("state sync aborted")
	// errRetrySnapshot is returned by Sync() when the snapshot should be retried.
	errRetrySnapshot = errors.New("retry snapshot")
	// errRejectSnapshot is returned by Sync() when the snapshot is rejected.
	errRejectSnapshot = errors.New("snapshot was rejected")
	// errRejectFormat is returned by Sync() when the snapshot format is rejected.
	errRejectFormat = errors.New("snapshot version was rejected")
	// errRejectSender is returned by Sync() when the snapshot sender is rejected.
	errRejectSender = errors.New("snapshot sender was rejected")
	// errVerifyFailed is returned by Sync() when app hash or last height
	// verification fails.
	errVerifyFailed = errors.New("verification with app failed")
	// errTimeout is returned by Sync() when we've waited too long to receive a chunk.
	errTimeout = errors.New("timed out waiting for chunk")
	// errNoSnapshots is returned by SyncAny() if no snapshots are found and discovery is disabled.
	errNoSnapshots            = errors.New("no suitable snapshots found")
	errStatesyncNotInProgress = errors.New("no state sync in progress")
)

// syncer runs a state sync against an ABCI app. Use either SyncAny() to automatically attempt to
// sync all snapshots in the pool (pausing to discover new ones), or Sync() to sync a specific
// snapshot. Snapshots and chunks are fed via AddSnapshot() and AddChunk() as appropriate.
type syncer struct {
	logger        log.Logger
	stateProvider StateProvider
	conn          abciclient.Client
	snapshots     *snapshotPool
	snapshotCh    p2p.Channel
	chunkCh       p2p.Channel
	tempDir       string
	fetchers      int
	retryTimeout  time.Duration

	dequeueChunkIDTimeout time.Duration

	mtx        sync.RWMutex
	chunkQueue *chunkQueue
	// chunkCtx is set and cleared together with chunkQueue and canceled when the attempt ends.
	chunkCtx context.Context
	metrics  *Metrics

	// avgChunkTime, lastSyncedSnapshotHeight and totalSnapshots are written by
	// the sync goroutines and read by the RPC metrics getters. totalSnapshots
	// counts every snapshot ever discovered: unlike the pool size it never
	// decreases, so the metric survives snapshot rejections and peer
	// disconnects after the restore completes.
	avgChunkTime             atomic.Int64
	lastSyncedSnapshotHeight atomic.Int64
	totalSnapshots           atomic.Int64
	processingSnapshot       *snapshot

	// last observed processed-chunk count, retained after the chunk queue is
	// dropped at the end of Sync() so the metric survives the sync itself;
	// guarded by mtx.
	lastChunksCount int64
}

// AddChunk adds a chunk to the chunk queue, if any. It returns false if the chunk has already
// been added to the queue or, on a best-effort basis, if the sync attempt was canceled, and an error
// if there's no sync in progress. It blocks while the apply buffer is full, until the attempt is canceled.
func (s *syncer) AddChunk(chunk *chunk) (bool, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	if s.chunkQueue == nil {
		return false, errStatesyncNotInProgress
	}
	keyVals := []any{
		"height", chunk.Height,
		"version", chunk.Version,
		"chunkID", chunk.ID,
	}
	added, err := s.chunkQueue.add(s.chunkCtx, chunk)
	if err != nil {
		if errors.Is(err, errNilSnapshot) {
			s.logger.Error("Can't add a chunk because of a snapshot is nil", keyVals...)
			return false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.logger.Debug("Ignoring chunk delivered during sync teardown", keyVals...)
			return false, nil
		}
		return false, err
	}
	if added {
		s.logger.Debug("Added chunk to queue", keyVals...)
	} else {
		s.logger.Debug("Ignoring duplicate chunk in requestQueue", keyVals...)
	}
	return added, nil
}

// AddSnapshot adds a snapshot to the snapshot pool. It returns true if a new, previously unseen
// snapshot was accepted and added.
func (s *syncer) AddSnapshot(peerID types.NodeID, snapshot *snapshot) (bool, error) {
	added, err := s.snapshots.Add(peerID, snapshot)
	if err != nil {
		return false, err
	}
	if added {
		s.totalSnapshots.Add(1)
		s.metrics.TotalSnapshots.Add(1)
		s.logger.Info("Discovered new snapshot",
			"height", snapshot.Height,
			"version", snapshot.Version,
			"hash", snapshot.Hash.ShortString())
	} else {
		s.logger.Debug("snapshot not added, possibly duplicate or invalid",
			"height", snapshot.Height, "hash", snapshot.Hash.ShortString())
	}
	return added, nil
}

// AddPeer requests snapshots from a newly connected peer if the batch has capacity.
func (s *syncer) AddPeer(ctx context.Context, peerID types.NodeID) error {
	if !s.snapshots.RequestPeer(peerID) {
		s.logger.Debug("Not requesting snapshots from peer; batch is full, peer already asked, or peer rejected", "peer", peerID)
		return nil
	}
	s.logger.Debug("Requesting snapshots from peer", "peer", peerID)

	err := s.snapshotCh.Send(ctx, p2p.Envelope{
		To:      peerID,
		Message: &ssproto.SnapshotsRequest{},
	})
	if err != nil {
		s.snapshots.CancelRequest(peerID)
	}
	return err
}

// RequestSnapshots requests one bounded batch from a frozen sweep of connected peers.
func (s *syncer) RequestSnapshots(ctx context.Context, peers []types.NodeID) error {
	var result error
	for _, peer := range s.snapshots.DiscoveryBatch(peers) {
		err := s.snapshotCh.Send(ctx, p2p.Envelope{To: peer, Message: &ssproto.SnapshotsRequest{}})
		if err != nil {
			s.snapshots.CancelRequest(peer)
			result = errors.Join(result, err)
		}
	}
	return result
}

// RemovePeer removes a peer from the pool.
func (s *syncer) RemovePeer(peerID types.NodeID) {
	s.logger.Debug("Removing peer from sync", "peer", peerID)
	s.snapshots.RemovePeer(peerID)
}

// SyncAny tries to sync any of the snapshots in the snapshot pool, waiting to discover further
// snapshots if none were found and discoveryTime > 0. It returns the latest state and block commit
// which the caller must use to bootstrap the node.
func (s *syncer) SyncAny(
	ctx context.Context,
	discoveryTime time.Duration,
	retries int,
	requestSnapshots func() error,
) (sm.State, *types.Commit, error) {
	if discoveryTime != 0 && discoveryTime < minimumDiscoveryTime {
		discoveryTime = minimumDiscoveryTime
	}

	timer := time.NewTimer(discoveryTime)
	defer timer.Stop()

	// The app may ask us to retry a snapshot restoration, in which case we need to reuse
	// the snapshot and chunk queue from the previous loop iteration.
	var (
		snapshot *snapshot
		queue    *chunkQueue
		err      error
		iters    int
	)

	defer func() {
		if queue != nil {
			if closeErr := queue.Close(); closeErr != nil {
				s.logger.Error("Failed to clean up chunk queue", "err", closeErr)
			}
		}
		s.processingSnapshot = nil
		s.snapshots.Release()
	}()
	for {
		// If not nil, we're going to retry restoration of the same snapshot.
		if snapshot == nil {
			snapshot = s.snapshots.TakeBest()
			queue = nil
		}
		if snapshot == nil {
			if discoveryTime == 0 || (retries > 0 && iters >= retries && !s.snapshots.DiscoveryPending()) {
				return sm.State{}, nil, errNoSnapshots
			}
			// we re-request snapshots
			if err := requestSnapshots(); err != nil {
				return sm.State{}, nil, err
			}
			if !s.snapshots.DiscoveryPending() {
				iters++
			}
			s.logger.Info("discovering snapshots",
				"iterations", iters,
				"interval", discoveryTime)
			timer.Reset(discoveryTime)
			select {
			case <-ctx.Done():
				return sm.State{}, nil, ctx.Err()
			case <-timer.C:
				continue
			}
		}
		if queue == nil {
			queue, err = newChunkQueue(snapshot, s.tempDir, s.fetchers)
			if err != nil {
				return sm.State{}, nil, fmt.Errorf("failed to create chunk queue: %w", err)
			}
		}

		queue.Enqueue(snapshot.Hash)
		s.processingSnapshot = snapshot

		newState, commit, err := s.Sync(ctx, snapshot, queue)
		switch {
		case err == nil:
			s.metrics.SnapshotHeight.Set(float64(snapshot.Height))
			s.lastSyncedSnapshotHeight.Store(tmmath.MustConvertInt64(snapshot.Height))
			return newState, commit, nil

		case errors.Is(err, errAbort):
			return sm.State{}, nil, err

		case errors.Is(err, errRetrySnapshot):
			queue.RetryAll()
			s.logger.Info("Retrying snapshot",
				"height", snapshot.Height,
				"version", snapshot.Version,
				"hash", snapshot.Hash)
			continue

		case errors.Is(err, errTimeout):
			s.snapshots.Reject(snapshot)
			s.logger.Error("Timed out waiting for snapshot chunks, rejected snapshot",
				"height", snapshot.Height,
				"version", snapshot.Version,
				"hash", snapshot.Hash)

		case errors.Is(err, errRejectSnapshot):
			s.snapshots.Reject(snapshot)
			s.logger.Info("Snapshot rejected",
				"height", snapshot.Height,
				"version", snapshot.Version,
				"hash", snapshot.Hash)

		case errors.Is(err, errRejectFormat):
			s.snapshots.RejectVersion(snapshot.Version)
			s.logger.Info("Snapshot version rejected", "version", snapshot.Version)

		case errors.Is(err, errRejectSender):
			s.logger.Info("Snapshot senders rejected",
				"height", snapshot.Height,
				"version", snapshot.Version,
				"hash", snapshot.Hash)
			for _, peer := range s.snapshots.GetPeers(snapshot) {
				s.snapshots.RejectPeer(peer)
				s.logger.Info("Snapshot sender rejected", "peer", peer)
			}

		default:
			return sm.State{}, nil, fmt.Errorf("snapshot restoration failed: %w", err)
		}

		// Discard snapshot and chunks for next iteration
		err = queue.Close()
		if err != nil {
			s.logger.Error("Failed to clean up chunk queue", "err", err)
		}
		snapshot = nil
		queue = nil
		s.processingSnapshot = nil
		s.snapshots.Release()
	}
}

// Sync executes a sync for a specific snapshot, returning the latest state and block commit which
// the caller must use to bootstrap the node.
func (s *syncer) Sync(ctx context.Context, snapshot *snapshot, queue *chunkQueue) (sm.State, *types.Commit, error) {
	s.mtx.Lock()
	if s.chunkQueue != nil {
		s.mtx.Unlock()
		return sm.State{}, nil, errors.New("a state sync is already in progress")
	}
	chunkCtx, cancelChunks := context.WithCancel(ctx)
	s.chunkQueue = queue
	s.chunkCtx = chunkCtx
	s.mtx.Unlock()
	defer s.releaseChunkQueue()
	// Unblock deliveries holding the read lock before releaseChunkQueue takes the write lock.
	defer cancelChunks()

	hctx, hcancel := context.WithTimeout(ctx, 30*time.Second)
	defer hcancel()

	// Fetch the app hash corresponding to the snapshot
	appHash, err := s.getStateProvider().AppHash(hctx, snapshot.Height)
	if err != nil {
		// check if the main context was triggered
		if ctx.Err() != nil {
			return sm.State{}, nil, ctx.Err()
		}
		// catch the case where all the light client providers have been exhausted
		if err == light.ErrNoWitnesses {
			return sm.State{}, nil,
				fmt.Errorf("failed to get app hash at height %d. No witnesses remaining", snapshot.Height)
		}
		s.logger.Info("failed to get and verify tendermint state. Dropping snapshot and trying again",
			"error", err,
			"height", snapshot.Height)
		return sm.State{}, nil, errRejectSnapshot
	}
	snapshot.trustedAppHash = appHash

	// Offer snapshot to ABCI app.
	err = s.offerSnapshot(ctx, snapshot)
	if err != nil {
		s.logger.Error("Snapshot wasn't accepted",
			"height", snapshot.Height,
			"version", snapshot.Version,
			"hash", snapshot.Hash,
			"error", err)
		return sm.State{}, nil, err
	}

	// Spawn chunk fetchers. They will terminate when the chunk queue is closed or context canceled.
	fetchCtx, cancel := context.WithCancel(ctx)
	var fetchers stdsync.WaitGroup
	defer func() {
		cancel()
		fetchers.Wait()
	}()
	fetchStartTime := time.Now()

	// TODO: this approach of creating will be deprecated in favor of new design
	// This epic https://dashpay.atlassian.net/browse/TD-161 contains all the tasks for refactoring
	for i := 0; i < s.fetchers; i++ {
		fetchers.Add(1)
		go func() {
			defer fetchers.Done()
			s.fetchChunks(fetchCtx, snapshot, queue)
		}()
	}

	pctx, pcancel := context.WithTimeout(ctx, 1*time.Minute)
	defer pcancel()

	// Optimistically build new state, so we don't discover any light client failures at the end.
	state, err := s.getStateProvider().State(pctx, snapshot.Height)
	if err != nil {
		// check if the main context was triggered
		if ctx.Err() != nil {
			return sm.State{}, nil, ctx.Err()
		}
		if errors.Is(err, light.ErrNoWitnesses) {
			return sm.State{}, nil,
				fmt.Errorf("failed to get tendermint state at height %d. No witnesses remaining", snapshot.Height)
		}
		s.logger.Info("failed to get and verify tendermint state. Dropping snapshot and trying again",
			"err", err, "height", snapshot.Height)
		return sm.State{}, nil, errRejectSnapshot
	}
	commit, err := s.getStateProvider().Commit(pctx, snapshot.Height)
	if err != nil {
		// check if the provider context exceeded the 10 second deadline
		if ctx.Err() != nil {
			return sm.State{}, nil, ctx.Err()
		}
		if err == light.ErrNoWitnesses {
			return sm.State{}, nil,
				fmt.Errorf("failed to get commit at height %d. No witnesses remaining", snapshot.Height)
		}
		s.logger.Error("failed to get and verify light block. Dropping snapshot and trying again",
			"err", err, "height", snapshot.Height)
		return sm.State{}, nil, errRejectSnapshot
	}

	appVersion, err := s.getStateProvider().AppVersion(pctx, snapshot.Height)
	if err != nil {
		if ctx.Err() != nil {
			return sm.State{}, nil, ctx.Err()
		}
		if errors.Is(err, light.ErrNoWitnesses) {
			return sm.State{}, nil,
				fmt.Errorf("failed to get app version at height %d. No witnesses remaining", snapshot.Height+1)
		}
		s.logger.Error("failed to get and verify the app version. Dropping snapshot and trying again",
			"err", err, "height", snapshot.Height+1)
		return sm.State{}, nil, errRejectSnapshot
	}

	// Restore snapshot
	err = s.applyChunks(ctx, queue, fetchStartTime)
	if err != nil {
		return sm.State{}, nil, err
	}

	// Verify app and app version
	info, err := s.verifyApp(ctx, snapshot, appVersion)
	if err != nil {
		return sm.State{}, nil, err
	}
	// Only the application knows whether it needs the seed of the snapshot's
	// block, and it knows it from the state whose hash was just verified.
	state.LastBlockSeedRequired = info.LastBlockSeedRequired && state.ConsensusParams.Version.BlockSeedEnabled()

	// Done! 🎉
	s.logger.Info("Snapshot restored",
		"height", snapshot.Height,
		"version", snapshot.Version,
		"hash", snapshot.Hash)

	return state, commit, nil
}

// offerSnapshot offers a snapshot to the app. It returns various errors depending on the app's
// response, or nil if the snapshot was accepted.
func (s *syncer) offerSnapshot(ctx context.Context, snapshot *snapshot) error { //nolint:dupl
	s.logger.Info("Offering snapshot to ABCI app",
		"height", snapshot.Height,
		"version", snapshot.Version,
		"hash", snapshot.Hash)
	resp, err := s.conn.OfferSnapshot(ctx, &abci.RequestOfferSnapshot{
		Snapshot: &abci.Snapshot{
			Height:   snapshot.Height,
			Version:  snapshot.Version,
			Hash:     snapshot.Hash,
			Metadata: snapshot.Metadata,
		},
		AppHash: snapshot.trustedAppHash,
	})
	if err != nil {
		return fmt.Errorf("failed to offer snapshot: %w", err)
	}
	switch resp.Result {
	case abci.ResponseOfferSnapshot_ACCEPT:
		s.logger.Info("Snapshot accepted, restoring",
			"height", snapshot.Height,
			"version", snapshot.Version,
			"hash", snapshot.Hash)
		return nil
	case abci.ResponseOfferSnapshot_ABORT:
		return errAbort
	case abci.ResponseOfferSnapshot_REJECT:
		return errRejectSnapshot
	case abci.ResponseOfferSnapshot_REJECT_FORMAT:
		return errRejectFormat
	case abci.ResponseOfferSnapshot_REJECT_SENDER:
		return errRejectSender
	default:
		return fmt.Errorf("unknown ResponseOfferSnapshot result %v", resp.Result)
	}
}

// applyChunks applies chunks to the app. It returns various errors depending on the app's
// response, or nil once the snapshot is fully restored.
func (s *syncer) applyChunks(ctx context.Context, queue *chunkQueue, start time.Time) error {
	for {
		chunk, err := queue.Next()
		if err != nil {
			return fmt.Errorf("failed to fetch chunk: %w", err)
		}

		resp, err := s.conn.ApplySnapshotChunk(ctx, &abci.RequestApplySnapshotChunk{
			ChunkId: chunk.ID,
			Chunk:   chunk.Chunk,
			Sender:  string(chunk.Sender),
		})
		if err != nil {
			return fmt.Errorf("failed to apply chunkID %x: %w", chunk.ID, err)
		}
		s.logger.Info("applied snapshot chunk to ABCI app",
			"height", chunk.Height,
			"version", chunk.Version,
			"chunkID", chunk.ID.String())

		// Discard and refetch any chunks as requested by the app
		for _, chunkID := range resp.RefetchChunks {
			err := queue.Discard(chunkID)
			if err != nil {
				return fmt.Errorf("failed to discard chunkID %x: %w", chunkID, err)
			}
			queue.Enqueue(chunkID)
		}

		// Reject any senders as requested by the app
		for _, sender := range resp.RejectSenders {
			if sender != "" {
				peerID := types.NodeID(sender)
				s.snapshots.RejectPeer(peerID)

				if err := queue.DiscardSender(peerID); err != nil {
					return fmt.Errorf("failed to reject sender: %w", err)
				}
			}
		}

		s.logger.Debug("snapshot chunk applied",
			"result", resp.Result.String(),
			"chunkID", chunk.ID.String())

		switch resp.Result {
		case abci.ResponseApplySnapshotChunk_ACCEPT:
			queue.Enqueue(resp.NextChunks...)
			s.acceptChunk(queue, start)
		case abci.ResponseApplySnapshotChunk_COMPLETE_SNAPSHOT:
			s.acceptChunk(queue, start)
			return nil
		case abci.ResponseApplySnapshotChunk_ABORT:
			return errAbort
		case abci.ResponseApplySnapshotChunk_RETRY:
			queue.Retry(chunk.ID)
		case abci.ResponseApplySnapshotChunk_RETRY_SNAPSHOT:
			return errRetrySnapshot
		case abci.ResponseApplySnapshotChunk_REJECT_SNAPSHOT:
			return errRejectSnapshot
		default:
			return fmt.Errorf("unknown ResponseApplySnapshotChunk result %v", resp.Result)
		}
	}
}

func (s *syncer) acceptChunk(queue *chunkQueue, start time.Time) {
	s.metrics.SnapshotChunk.Add(1)
	avgChunkTime := time.Since(start).Nanoseconds() / int64(queue.DoneChunksCount())
	s.avgChunkTime.Store(avgChunkTime)
	s.metrics.ChunkProcessAvgTime.Set(float64(avgChunkTime))
}

// releaseChunkQueue records the queue's final processed-chunk count and then
// drops the queue, so the metrics getter keeps reporting it after the sync ends.
func (s *syncer) releaseChunkQueue() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.chunkQueue != nil {
		s.lastChunksCount = int64(s.chunkQueue.DoneChunksCount())
	}
	s.chunkQueue = nil
}

// TotalSnapshots returns the cumulative number of snapshots discovered so far.
// It deliberately does not report the pool size: the pool shrinks as snapshots
// are rejected or peers disconnect, which would zero the /status metrics if a
// peer left between the restore finishing and the sync completing.
func (s *syncer) TotalSnapshots() int64 {
	return s.totalSnapshots.Load()
}

// AvgChunkTime returns the average chunk processing time, in nanoseconds.
func (s *syncer) AvgChunkTime() int64 {
	return s.avgChunkTime.Load()
}

// LastSyncedSnapshotHeight returns the height of the last successfully synced
// snapshot, or 0 if none completed yet.
func (s *syncer) LastSyncedSnapshotHeight() int64 {
	return s.lastSyncedSnapshotHeight.Load()
}

// SnapshotChunksCount returns the number of chunks processed for the snapshot
// being restored, falling back to the last finished sync when idle.
func (s *syncer) SnapshotChunksCount() int64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	if s.chunkQueue != nil {
		return int64(s.chunkQueue.DoneChunksCount())
	}
	return s.lastChunksCount
}

// fetchChunks requests chunks from peers, receiving allocations from the chunk queue. Chunks
// will be received from the reactor via syncer.AddChunk().
func (s *syncer) fetchChunks(ctx context.Context, snapshot *snapshot, queue *chunkQueue) {
	ticker := time.NewTicker(s.retryTimeout)
	defer ticker.Stop()
	dequeueChunkIDTimeout := s.dequeueChunkIDTimeout
	if dequeueChunkIDTimeout == 0 {
		dequeueChunkIDTimeout = dequeueChunkIDTimeoutDefault
	}
	for {
		if queue.IsRequestQueueEmpty() {
			s.logger.Debug("fetchChunks queue empty, waiting for chunk", "timeout", dequeueChunkIDTimeout)
			select {
			case <-ctx.Done():
				s.logger.Debug("fetchChunks context done on empty queue")
				return
			case <-time.After(dequeueChunkIDTimeout):
				s.logger.Debug("fetchChunks queue empty, timed out", "timeout", dequeueChunkIDTimeout)
				continue
			}
		}
		ID, err := queue.Dequeue()
		if errors.Is(err, errQueueEmpty) {
			s.logger.Debug("fetchChunks queue empty, waiting for chunk", "timeout", dequeueChunkIDTimeout, "err", err)
			continue
		}
		s.logger.Info("Fetching snapshot chunk",
			"height", snapshot.Height,
			"version", snapshot.Version,
			"chunkID", ID)
		ticker.Reset(s.retryTimeout)
		if err := s.requestChunk(ctx, snapshot, ID); err != nil {
			s.logger.Error("failed to request snapshot chunk", "err", err, "chunkID", ID)
			// retry the chunk
			queue.Enqueue(ID)
			return
		}
		select {
		case <-queue.WaitFor(ID):
			// do nothing
		case <-ticker.C:
			s.logger.Debug("chunk not received on time, retrying",
				"chunkID", ID, "timeout", s.retryTimeout)
			queue.Enqueue(ID)
		case <-ctx.Done():
			s.logger.Debug("fetchChunks context done while waiting for chunk")
			return
		}
	}
}

// requestChunk requests a chunk from a peer.
//
// returns nil if there are no peers for the given snapshot or the
// request is successfully made and an error if the request cannot be
// completed
func (s *syncer) requestChunk(ctx context.Context, snapshot *snapshot, chunkID tmbytes.HexBytes) error {
	peer := s.snapshots.GetPeer(snapshot)
	if peer == "" {
		s.logger.Error("No valid peers found for snapshot",
			"height", snapshot.Height,
			"version", snapshot.Version,
			"hash", snapshot.Hash)
		return nil
	}

	s.logger.Debug("Requesting snapshot chunk",
		"height", snapshot.Height,
		"version", snapshot.Version,
		"chunkID", chunkID.String(),
		"peer", peer)

	msg := p2p.Envelope{
		To: peer,
		Message: &ssproto.ChunkRequest{
			Height:  snapshot.Height,
			Version: snapshot.Version,
			ChunkId: chunkID,
		},
	}
	sCtx, cancel := context.WithTimeout(ctx, chunkRequestSendTimeout)
	defer cancel()

	return s.chunkCh.Send(sCtx, msg)
}

// verifyApp verifies the sync, checking the app hash, last block height and app version,
// and returns what the app reported
func (s *syncer) verifyApp(ctx context.Context, snapshot *snapshot, appVersion uint64) (*abci.ResponseInfo, error) {
	resp, err := s.conn.Info(ctx, &proxy.RequestInfo)
	if err != nil {
		return nil, fmt.Errorf("failed to query ABCI app for appHash: %w", err)
	}

	// sanity check that the app version in the block matches the application's own record
	// of its version
	if resp.AppVersion != appVersion {
		// An error here most likely means that the app hasn't implemented state sync
		// or the Info call correctly
		return nil, fmt.Errorf("app version mismatch. Expected: %d, got: %d",
			appVersion, resp.AppVersion)
	}

	if !bytes.Equal(snapshot.trustedAppHash, resp.LastBlockAppHash) {
		s.logger.Error("appHash verification failed",
			"expected", snapshot.trustedAppHash,
			"actual", tmbytes.HexBytes(resp.LastBlockAppHash))
		return nil, errVerifyFailed
	}

	if tmmath.MustConvertUint64(resp.LastBlockHeight) != snapshot.Height {
		s.logger.Error(
			"ABCI app reported unexpected last block height",
			"expected", snapshot.Height,
			"actual", resp.LastBlockHeight,
		)
		return nil, errVerifyFailed
	}

	s.logger.Info("Verified ABCI app", "height", snapshot.Height, "appHash", snapshot.trustedAppHash)
	return resp, nil
}

func (s *syncer) getStateProvider() StateProvider {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.stateProvider
}

func (s *syncer) SetStateProvider(sp StateProvider) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.stateProvider = sp
}
