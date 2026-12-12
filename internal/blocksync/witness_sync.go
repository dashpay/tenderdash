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
func WithArchivePeers(peerIDs []types.NodeID) OptionFunc {
	return func(s *Synchronizer) {
		s.archivePeers = make(map[types.NodeID]bool, len(peerIDs))
		for _, peerID := range peerIDs {
			s.archivePeers[peerID] = true
		}
	}
}

// preferredForHistory says peer is a listed archive peer that holds every
// sidecar from the initial height.
func (s *Synchronizer) preferredForHistory(peer PeerData) bool {
	return s.archivePeers[peer.peerID] && peer.witnessBase == s.initialHeight.Load()
}

// checkArchivePeer reports, once per witness base, a listed archive peer whose
// witness base is not the initial height. It stays a persistent peer and is not
// preferred for history.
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
	s.logger.Warn("listed archive peer does not hold every sidecar, not preferring it for history",
		"peer", peer.peerID,
		"witness_base", peer.witnessBase,
		"initial_height", initialHeight,
		"setting", "witness-archive-peers")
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

// witnessHeights returns, lowest first, the held blocks with a witness
// commitment whose sidecar is neither held nor requested and may be requested
// now. The block to apply is always allowed, so that the blocks held above it
// cannot hold back the one that lets them drain. Under CONSENSUS_VERSION_3 the
// others are allowed while a reservation of the largest sidecar in force fits in
// maxPendingApplyBytes beside the backlog, unless a request before their block
// was verified brought no sidecar. Below it, only a block the applier verified
// at an activated height asks for its sidecar. Heights whose witnesses the
// trust anchor omits are skipped.
func (s *Synchronizer) witnessHeights() []int64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	var candidates []int64
	for height, resp := range s.pendingToApply {
		if resp.WitnessHeader == nil || s.witnessInFlight[height] || (resp.prefetchRefused && !resp.sidecarNeeded) ||
			s.anchor.covers(height) {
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

// reserveWitnessRequest marks the sidecar of height requested and returns the
// longest sidecar the request may bring: any sidecar for the block to apply,
// otherwise the reservation it holds in the backlog.
func (s *Synchronizer) reserveWitnessRequest(height int64) int {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.witnessInFlight[height] = true
	if height == s.height {
		return maxSidecarBytes
	}
	reservation := s.reservationLocked()
	s.witnessReserved[height] = reservation
	return reservation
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
	for _, height := range s.witnessHeights() {
		peer, ok := s.peerStore.reserveWitnessPeer(height, s.preferredForHistory)
		if !ok {
			s.reportUnavailableSidecar(height)
			continue
		}
		limit := s.reserveWitnessRequest(height)
		s.jobProgressCounter.Add(1)
		if err := s.workerPool.Send(ctx, workerpool.NewJob(witnessFetchJobHandler(s.client, peer, height, limit))); err != nil {
			s.jobProgressCounter.Add(-1)
			s.setWitnessInFlight(height, false)
			s.peerStore.Update(peer.peerID, AddNumPending(-1))
			return err
		}
	}
	return nil
}

// reportUnavailableSidecar reports, at most once per sidecarReportInterval, that
// no peer holds the sidecar of the block to apply, which block sync waits for,
// and each time rotates out one peer, none of which holds it.
func (s *Synchronizer) reportUnavailableSidecar(height int64) {
	if !s.awaitsSidecar(height) || s.peerStore.HasWitnessPeer(height) {
		return
	}
	now := s.clock.Now()
	if now.Sub(s.lastUnavailableReport) < sidecarReportInterval {
		return
	}
	s.lastUnavailableReport = now
	s.logger.Error(errSidecarUnavailable.Error(),
		"height", height,
		"setting", "witness-archive-peers",
		"hint", "list archive nodes, whose witness base is the initial height, in witness-archive-peers")
	if s.rotator == nil {
		return
	}
	for _, peer := range s.peerStore.All() {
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

func (s *Synchronizer) setWitnessInFlight(height int64, inFlight bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if inFlight {
		s.witnessInFlight[height] = true
	} else {
		delete(s.witnessInFlight, height)
		delete(s.witnessReserved, height)
	}
}

// refusedBeforeVerification records that a request for the sidecar of height
// brought none, and reports whether the block was not verified then. A
// commitment not verified can be forged, so its refusal says nothing about the
// peer; the sidecar is requested again once the block is verified.
func (s *Synchronizer) refusedBeforeVerification(height int64) bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()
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
// A peer that does not hold the sidecar of a verified block is not at fault and
// is not asked for it, or a lower one, again; a refusal before the block is
// verified only defers the request until it is. A sidecar above its
// reservation was held by the peer: it is fetched again, after verification.
// A malformed response makes the peer faulty; other failures count toward
// maxConsecutiveFailures, as for blocks.
func (s *Synchronizer) consumeWitnessResult(ctx context.Context, res workerpool.Result) (handled, apply bool) {
	var wErr *errWitnessFetch
	if errors.As(res.Err, &wErr) {
		s.setWitnessInFlight(wErr.height, false)
		s.wakeWitnessRequests()
		var notFound *client.ErrWitnessNotFound
		missing := errors.As(wErr.err, &notFound)
		switch {
		case errors.Is(wErr.err, errSidecarAboveReservation):
			s.refusedBeforeVerification(wErr.height)
			s.peerStore.Update(wErr.peerID, AddNumPending(-1))
		case missing && s.refusedBeforeVerification(wErr.height):
			s.peerStore.Update(wErr.peerID, AddNumPending(-1))
		case missing:
			s.peerStore.RecordMissingWitness(wErr.peerID, wErr.height)
		case wErr.faulty:
			s.logger.Error("removing peer that served a malformed sidecar",
				"peer", wErr.peerID,
				"height", wErr.height,
				"error", wErr.err)
			s.RemovePeer(wErr.peerID)
			_ = s.client.Send(ctx, p2p.PeerError{NodeID: wErr.peerID, Err: wErr, ConnID: wErr.connID})
		case s.peerStore.AddFailure(wErr.peerID, maxConsecutiveFailures):
			s.logger.Error("removing peer after too many consecutive failed witness requests",
				"peer", wErr.peerID,
				"height", wErr.height,
				"failures", maxConsecutiveFailures,
				"error", wErr.err)
			s.RemovePeer(wErr.peerID)
			_ = s.client.Send(ctx, p2p.PeerError{NodeID: wErr.peerID, Err: wErr, ConnID: wErr.connID})
		}
		return true, false
	}
	witness, ok := res.Value.(*WitnessResponse)
	if !ok {
		return false, false
	}
	s.peerStore.Update(witness.PeerID, AddNumPending(-1), ResetFailures())
	s.addWitness(*witness)
	return true, true
}

// addWitness holds a served sidecar until its block is applied. A sidecar for
// an applied height, or one already held, is dropped.
func (s *Synchronizer) addWitness(witness WitnessResponse) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	delete(s.witnessInFlight, witness.Height)
	delete(s.witnessReserved, witness.Height)
	if _, held := s.pendingWitness[witness.Height]; held || witness.Height < s.height {
		return
	}
	s.pendingWitness[witness.Height] = witness
}
