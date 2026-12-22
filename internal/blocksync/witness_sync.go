package blocksync

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	"github.com/dashpay/tenderdash/libs/workerpool"
	"github.com/dashpay/tenderdash/types"
)

// sidecarReportInterval is how often a sidecar no peer holds is reported.
const sidecarReportInterval = statusUpdateIntervalSeconds * time.Second

// errSidecarUnavailable is reported while no connected peer holds the sidecar of
// the block to apply.
var errSidecarUnavailable = errors.New("sidecar unavailable: no archive peer")

// witnessRequest identifies an in-flight sidecar fetch so peer disconnection
// can release and cancel it and stale completions are fenced by id.
type witnessRequest struct {
	id     uint64
	peerID types.NodeID
	cancel context.CancelFunc
}

type witnessAssignment struct {
	id    uint64
	peer  PeerData
	limit int
}

// PeerRotator replaces a connected peer with one not tried yet. A peer with a
// reserved slot is kept; RotatePeer reports whether the peer is rotated out.
type PeerRotator interface {
	RotatePeer(peerID types.NodeID) bool
}

// WithPeerRotator sets what block sync uses to replace peers while no connected
// peer holds the sidecar it needs.
func WithPeerRotator(rotator PeerRotator) OptionFunc {
	return func(s *Synchronizer) {
		s.rotator = rotator
	}
}

// WithArchivePeers sets the peers listed in witness-archive-peers.
func WithArchivePeers(peerIDs []types.NodeID, dialer *p2p.PeerManager) OptionFunc {
	return func(s *Synchronizer) {
		if len(peerIDs) > 0 {
			s.archiveDialer = dialer
		}
		s.archivePeers = make(map[types.NodeID]bool, len(peerIDs))
		for _, peerID := range peerIDs {
			s.archivePeers[peerID] = true
		}
	}
}

func (s *Synchronizer) ordinaryPeer(peer PeerData) bool {
	return !s.archivePeers[peer.peerID]
}

// checkArchivePeer reports, once per witness base, a listed archive peer whose
// witness base is not the initial height.
func (s *Synchronizer) checkArchivePeer(peer PeerData) {
	if !s.archivePeers[peer.peerID] {
		return
	}
	s.mtx.Lock()
	initialHeight := s.initialHeight.Load()
	if !s.segwit || peer.witnessBase == initialHeight {
		delete(s.archiveWarned, peer.peerID)
		s.mtx.Unlock()
		return
	}
	warned, ok := s.archiveWarned[peer.peerID]
	s.archiveWarned[peer.peerID] = peer.witnessBase
	s.mtx.Unlock()
	if ok && warned == peer.witnessBase {
		return
	}
	s.logger.Warn("listed archive peer does not hold every sidecar",
		"peer", peer.peerID,
		"witness_base", peer.witnessBase,
		"initial_height", initialHeight,
		"setting", "witness-archive-peers")
}

// setConsensusParams takes the parameters in force at height from params.
func (s *Synchronizer) setConsensusParams(params types.ConsensusParams) {
	s.setWitnessParams(params)
	s.reportResponseSize(params)
}

// reportResponseSize passes the size of the largest regular response on. A
// witness sidecar is a response of its own.
func (s *Synchronizer) reportResponseSize(params types.ConsensusParams) {
	if s.setResponseSize != nil {
		s.setResponseSize(int(max(params.Block.MaxBytes+maxCommitBytes, params.Block.MaxWitnessBytes)))
	}
}

// setWitnessParams takes the witness parameters in force at height from params.
func (s *Synchronizer) setWitnessParams(params types.ConsensusParams) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.segwit = params.Version.SegregatedWitnessEnabled()
	s.maxWitnessBytes = params.Block.MaxWitnessBytes
}

func (s *Synchronizer) wakeWitnessRequests() {
	select {
	case s.witnessWake <- struct{}{}:
	default:
	}
}

// markSidecarNeeded records that the applier verified resp and needs its
// sidecar, unless resp was dropped meanwhile.
func (s *Synchronizer) markSidecarNeeded(resp BlockResponse) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	current, ok := s.pendingToApply[resp.Height]
	if !ok || current.PeerID != resp.PeerID {
		return
	}
	current.sidecarNeeded = true
	s.pendingToApply[resp.Height] = current
	s.wakeWitnessRequests()
}

// clearSidecarNeeded allows a verified block that failed to apply after its
// sidecar arrived to be dropped and requeued with its peer.
func (s *Synchronizer) clearSidecarNeeded(resp BlockResponse) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	current, ok := s.pendingToApply[resp.Height]
	if !ok || current.PeerID != resp.PeerID {
		return
	}
	current.sidecarNeeded = false
	s.pendingToApply[resp.Height] = current
}

// witnessHeights returns, lowest first, the held blocks with a witness
// commitment whose sidecar is neither held nor requested and may be requested
// now. The block to apply is always allowed, so that the blocks held above it
// cannot hold back the one that lets them drain. Under CONSENSUS_VERSION_3 the
// others are allowed while a reservation of the largest sidecar in force fits in
// maxPendingApplyBytes beside the backlog, unless a request before their block
// was verified brought no sidecar. Below it, only a block the applier verified
// at an activated height asks for its sidecar. Heights up to the witness trust
// anchor are skipped: their witnesses are omitted.
func (s *Synchronizer) witnessHeights() []int64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	var candidates []int64
	for height, resp := range s.pendingToApply {
		if _, inFlight := s.witnessInFlight[height]; resp.WitnessHeader == nil || inFlight ||
			(resp.prefetchRefused && !resp.sidecarNeeded) || s.anchor.covers(height) {
			continue
		}
		if _, held := s.pendingWitness[height]; held {
			continue
		}
		candidates = append(candidates, height)
	}
	slices.Sort(candidates)
	budget := maxPendingApplyBytes - s.pendingBytesLocked()
	reservation := s.reservationLocked()
	var heights []int64
	for _, height := range candidates {
		switch {
		case height == s.height && (s.segwit || s.pendingToApply[height].sidecarNeeded):
			heights = append(heights, height)
		case s.segwit && reservation > 0 && budget >= reservation:
			heights = append(heights, height)
			budget -= reservation
		}
	}
	return heights
}

// reservationLocked returns the bytes a request for a sidecar above the block to
// apply reserves in the backlog: the largest sidecar in force. The caller holds
// mtx.
func (s *Synchronizer) reservationLocked() int {
	return int(min(s.maxWitnessBytes, int64(maxSidecarBytes)))
}

// canRequestWitnessLocked reports whether height may start a sidecar request
// right now. The caller holds mtx.
func (s *Synchronizer) canRequestWitnessLocked(height int64) bool {
	resp, ok := s.pendingToApply[height]
	if !ok || resp.WitnessHeader == nil || (resp.prefetchRefused && !resp.sidecarNeeded) {
		return false
	}
	if _, inFlight := s.witnessInFlight[height]; inFlight {
		return false
	}
	if _, held := s.pendingWitness[height]; held {
		return false
	}
	if height == s.height {
		return s.segwit || resp.sidecarNeeded
	}
	reservation := s.reservationLocked()
	return s.segwit && reservation > 0 && maxPendingApplyBytes-s.pendingBytesLocked() >= reservation
}

func (s *Synchronizer) reserveWitnessRequestLocked(
	height int64,
	peerID types.NodeID,
	cancel context.CancelFunc,
) (uint64, int) {
	s.nextWitnessReqID++
	reqID := s.nextWitnessReqID
	s.witnessInFlight[height] = witnessRequest{
		id:     reqID,
		peerID: peerID,
		cancel: cancel,
	}
	if height == s.height {
		return reqID, maxSidecarBytes
	}
	reservation := s.reservationLocked()
	s.witnessReserved[height] = reservation
	return reqID, reservation
}

// reserveWitnessJob checks eligibility, reserves a peer, and records the
// assignment under s.mtx so a concurrent dropPeer cannot miss it. unavailable
// is true only when height still needs a sidecar and no peer can serve it now.
func (s *Synchronizer) reserveWitnessJob(
	ctx context.Context,
	height int64,
) (witnessAssignment, context.Context, context.CancelFunc, bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if !s.canRequestWitnessLocked(height) {
		return witnessAssignment{}, nil, nil, false
	}
	peer, ok := s.peerStore.reserveWitnessPeer(height, s.ordinaryPeer)
	if !ok {
		return witnessAssignment{}, nil, nil, true
	}
	reqCtx, cancel := context.WithCancel(ctx)
	reqID, limit := s.reserveWitnessRequestLocked(height, peer.peerID, cancel)
	return witnessAssignment{
		id:    reqID,
		peer:  peer,
		limit: limit,
	}, reqCtx, cancel, false
}

// releaseUnsentWitnessRequest undoes a reservation whose job was not handed to
// the worker pool, preserving any newer assignment at height.
func (s *Synchronizer) releaseUnsentWitnessRequest(height int64, requestID uint64) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	req, ok := s.witnessInFlight[height]
	if !ok || req.id != requestID {
		return
	}
	delete(s.witnessInFlight, height)
	delete(s.witnessReserved, height)
	s.peerStore.Update(req.peerID, AddNumPending(-1))
}

// A height advance can precede verification of the next block. Keep prefetched
// sidecars through that gap for one status interval. Only verified demand
// extends the deadline, so speculative requests cannot pin an archive.
func (s *Synchronizer) needsArchive() bool {
	if s.archiveDialer == nil {
		return false
	}
	owned := s.archiveDialer.OnDemandPeerID()
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.archiveUntil.IsZero() || s.anchor.covers(s.height) {
		return false
	}
	now := s.clock.Now()
	if now.Before(s.archiveUntil) {
		return true
	}
	if !s.pendingToApply[s.height].sidecarNeeded {
		return false
	}
	// Wait for an outstanding request at the verified height to complete
	// or reach its existing deadline. A status claim alone gets no extension.
	if witness, ok := s.pendingWitness[s.height]; ok {
		return owned != "" && witness.PeerID == owned
	}
	if _, ok := s.witnessInFlight[s.height]; ok {
		return true
	}
	holds := witnessHeldBy(s.height)
	// Inbound, persistent and bootstrap archives can supply the sidecar
	// independently of the connection opened for this request.
	for _, peer := range s.peerStore.All() {
		if peer.peerID != owned && holds(peer.peerID, peer) {
			return false
		}
	}
	s.archiveUntil = now.Add(sidecarReportInterval)
	return true
}

func (s *Synchronizer) releaseArchive() {
	if s.archiveRequested {
		s.archiveDialer.ReleaseOnDemandPeer()
		s.archiveRequested = false
	}
}

// produceWitnessJobs requests, once woken or once a second, the sidecars
// witnessHeights allows from peers that report holding them.
func (s *Synchronizer) produceWitnessJobs(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.witnessWake:
	case <-s.clock.After(time.Second):
	}
	if s.archiveRequested && !s.needsArchive() {
		s.releaseArchive()
	}
	for _, height := range s.witnessHeights() {
		assignment, reqCtx, cancel, unavailable := s.reserveWitnessJob(ctx, height)
		if unavailable {
			s.reportUnavailableSidecar(height)
			continue
		}
		if assignment.id == 0 {
			continue
		}
		s.jobProgressCounter.Add(1)
		job := workerpool.NewJob(func(workerCtx context.Context) workerpool.Result {
			defer cancel()
			stop := context.AfterFunc(workerCtx, cancel)
			defer stop()
			return witnessFetchJobHandler(s.client, assignment.peer, height, assignment.limit, assignment.id)(reqCtx)
		})
		if err := s.workerPool.Send(ctx, job); err != nil {
			s.jobProgressCounter.Add(-1)
			s.releaseUnsentWitnessRequest(height, assignment.id)
			cancel()
			return err
		}
	}
	return nil
}

// reportUnavailableSidecar requests an archive when no peer holds the sidecar
// needed to apply the next block. The first request can run immediately.
// An accepted request or a report starts a new sidecarReportInterval before
// the next renewal, warning or ordinary peer rotation.
func (s *Synchronizer) reportUnavailableSidecar(height int64) {
	if !s.awaitsSidecar(height) {
		return
	}
	now := s.clock.Now()
	report := now.Sub(s.lastUnavailableReport) >= sidecarReportInterval
	if !report && (s.archiveDialer == nil || s.archiveRequested) {
		return
	}
	// Choose from the same snapshot so a holder joining during the report
	// cannot be rotated out before we ask it.
	peers := s.peerStore.All()
	holds := witnessHeldBy(height)
	var candidates []types.NodeID
	for _, peer := range peers {
		if holds(peer.peerID, peer) {
			return
		}
		if report && s.archiveDialer != nil {
			candidates = append(candidates, peer.peerID)
		}
	}
	if s.archiveDialer != nil {
		s.archiveRequested = true
		s.mtx.Lock()
		s.archiveUntil = now.Add(sidecarReportInterval)
		s.mtx.Unlock()
		if s.archiveDialer.RequestOnDemandPeer(candidates...) {
			s.lastUnavailableReport = now
			return
		}
	}
	if !report {
		return
	}
	s.lastUnavailableReport = now
	if len(s.archivePeers) > 0 {
		s.logger.Warn("no connected peer reports holding the required sidecar",
			"height", height, "configured_archives", len(s.archivePeers), "setting", "witness-archive-peers")
	} else {
		s.logger.Error(errSidecarUnavailable.Error(),
			"height", height,
			"setting", "witness-archive-peers",
			"hint", "list archive nodes, whose witness base is the initial height, in witness-archive-peers")
	}
	if s.rotator == nil {
		return
	}
	for _, peer := range peers {
		if s.rotator.RotatePeer(peer.peerID) {
			s.logger.Info("rotating out a peer that does not hold the sidecar needed",
				"peer", peer.peerID,
				"height", height,
				"witness_base", peer.witnessBase)
			return
		}
	}
}

// awaitsSidecar says height is the height to apply and the applier verified its
// block and needs its sidecar. An unverified witness commitment, which any peer
// can forge, never causes a report or a rotation.
func (s *Synchronizer) awaitsSidecar(height int64) bool {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return height == s.height && s.pendingToApply[height].sidecarNeeded
}

// completeWitnessRequestLocked clears the in-flight assignment for height if
// and only if it still matches (peerID, requestID). The caller holds mtx.
func (s *Synchronizer) completeWitnessRequestLocked(height int64, peerID types.NodeID, requestID uint64) bool {
	req, ok := s.witnessInFlight[height]
	if !ok || req.id == 0 || req.id != requestID || req.peerID != peerID {
		return false
	}
	delete(s.witnessInFlight, height)
	delete(s.witnessReserved, height)
	return true
}

// refusedBeforeVerificationLocked records that a request for the sidecar of
// height brought none, and reports whether the block was not verified then. A
// commitment not verified can be forged, so its refusal says nothing about the
// peer; the sidecar is requested again once the block is verified. The caller
// holds mtx.
func (s *Synchronizer) refusedBeforeVerificationLocked(height int64) bool {
	resp, ok := s.pendingToApply[height]
	if ok && resp.sidecarNeeded {
		return false
	}
	if ok {
		resp.prefetchRefused = true
		s.pendingToApply[height] = resp
	}
	return true
}

// consumeWitnessResult handles the result of a witness request. handled is
// false for any other result; apply is true when a sidecar arrived.
//
// Completions whose assignment is no longer active are ignored so stale worker
// results cannot clear a live replacement request or mutate peer state.
// A peer that does not hold the sidecar of a verified block is not at fault and
// is not asked for it, or a lower one, again; a refusal before the block is
// verified only defers the request until it is. A sidecar above its
// reservation was held by the peer: it is fetched again, after verification.
// A malformed response makes the peer faulty; other failures count toward
// maxConsecutiveFailures, as for blocks.
func (s *Synchronizer) consumeWitnessResult(ctx context.Context, res workerpool.Result) (handled, apply bool) {
	var wErr *errWitnessFetch
	if errors.As(res.Err, &wErr) {
		s.consumeWitnessError(ctx, wErr)
		return true, false
	}
	witness, ok := res.Value.(*WitnessResponse)
	if !ok {
		return false, false
	}
	if !s.addWitness(*witness) {
		return true, false
	}
	return true, true
}

func (s *Synchronizer) consumeWitnessError(ctx context.Context, wErr *errWitnessFetch) {
	var notFound *client.ErrWitnessNotFound
	missing := errors.As(wErr.err, &notFound)

	var (
		heights     []int64
		cancels     []context.CancelFunc
		dropFaulty  bool
		dropTooMany bool
	)

	s.mtx.Lock()
	if !s.completeWitnessRequestLocked(wErr.height, wErr.peerID, wErr.requestID) {
		s.mtx.Unlock()
		return
	}
	s.wakeWitnessRequests()
	switch {
	case errors.Is(wErr.err, errSidecarAboveReservation):
		s.refusedBeforeVerificationLocked(wErr.height)
		s.peerStore.Update(wErr.peerID, AddNumPending(-1))
	case missing && s.refusedBeforeVerificationLocked(wErr.height):
		s.peerStore.Update(wErr.peerID, AddNumPending(-1))
	case missing:
		s.peerStore.RecordMissingWitness(wErr.peerID, wErr.height)
	case wErr.faulty:
		dropFaulty = true
		heights, cancels = s.dropPeerLocked(wErr.peerID)
	case s.peerStore.AddFailure(wErr.peerID, maxConsecutiveFailures):
		dropTooMany = true
		heights, cancels = s.dropPeerLocked(wErr.peerID)
	}
	s.mtx.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	s.jobGen.pushBack(heights...)

	switch {
	case dropFaulty:
		s.logger.Error("removing peer that served a malformed sidecar",
			"peer", wErr.peerID,
			"height", wErr.height,
			"error", wErr.err)
		_ = s.client.Send(ctx, p2p.PeerError{NodeID: wErr.peerID, Err: wErr, ConnID: wErr.connID})
	case dropTooMany:
		s.logger.Error("removing peer after too many consecutive failed witness requests",
			"peer", wErr.peerID,
			"height", wErr.height,
			"failures", maxConsecutiveFailures,
			"error", wErr.err)
		_ = s.client.Send(ctx, p2p.PeerError{NodeID: wErr.peerID, Err: wErr, ConnID: wErr.connID})
	}
}

// addWitness holds a served sidecar until its block is applied, reporting false
// when the sidecar belongs to a stale assignment. A sidecar for an applied
// height, or one already held, is dropped.
func (s *Synchronizer) addWitness(witness WitnessResponse) bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if !s.completeWitnessRequestLocked(witness.Height, witness.PeerID, witness.requestID) {
		return false
	}
	s.peerStore.Update(witness.PeerID, AddNumPending(-1), ResetFailures())
	if _, held := s.pendingWitness[witness.Height]; held || witness.Height < s.height {
		return true
	}
	s.pendingWitness[witness.Height] = witness
	return true
}
