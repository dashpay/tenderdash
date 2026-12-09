package blocksync

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	"github.com/dashpay/tenderdash/libs/workerpool"
)

// sidecarReportInterval is how often a sidecar no peer holds is reported.
const sidecarReportInterval = statusUpdateIntervalSeconds * time.Second

// errSidecarUnavailable is reported while no connected peer holds the sidecar of
// the block to apply.
var errSidecarUnavailable = errors.New("sidecar unavailable: no archive peer")

func (s *Synchronizer) setSegwit(segwit bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.segwit = segwit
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
// now. Under CONSENSUS_VERSION_3 that is every such block while the backlog is
// within maxPendingApplyBytes; the block to apply is always allowed, so that the
// blocks held above it cannot hold back the one that lets them drain. Below it,
// only a block the applier verified at an activated height asks for its sidecar.
func (s *Synchronizer) witnessHeights() []int64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	withinBudget := s.pendingBytesLocked() < maxPendingApplyBytes
	var heights []int64
	for height, resp := range s.pendingToApply {
		if resp.WitnessHeader == nil || s.witnessInFlight[height] {
			continue
		}
		if _, held := s.pendingWitness[height]; held {
			continue
		}
		lowest := height == s.height && (s.segwit || resp.sidecarNeeded)
		if lowest || (s.segwit && withinBudget) {
			heights = append(heights, height)
		}
	}
	slices.Sort(heights)
	return heights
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
		peer, ok := s.peerStore.reserveWitnessPeer(height)
		if !ok {
			s.reportUnavailableSidecar(height)
			continue
		}
		s.setWitnessInFlight(height, true)
		s.jobProgressCounter.Add(1)
		if err := s.workerPool.Send(ctx, workerpool.NewJob(witnessFetchJobHandler(s.client, peer, height))); err != nil {
			s.jobProgressCounter.Add(-1)
			s.setWitnessInFlight(height, false)
			s.peerStore.Update(peer.peerID, AddNumPending(-1))
			return err
		}
	}
	return nil
}

// reportUnavailableSidecar reports, at most once per sidecarReportInterval, that
// no peer holds the sidecar of the block to apply, which block sync waits for.
func (s *Synchronizer) reportUnavailableSidecar(height int64) {
	applyHeight, _ := s.GetStatus()
	if height != applyHeight || s.peerStore.HasWitnessPeer(height) {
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
}

func (s *Synchronizer) setWitnessInFlight(height int64, inFlight bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if inFlight {
		s.witnessInFlight[height] = true
	} else {
		delete(s.witnessInFlight, height)
	}
}

// consumeWitnessResult handles the result of a witness request. handled is
// false for any other result; apply is true when a sidecar arrived.
//
// A peer that does not hold the sidecar is not at fault and is not asked for it
// again; a malformed response makes the peer faulty; other failures count
// toward maxConsecutiveFailures, as for blocks.
func (s *Synchronizer) consumeWitnessResult(ctx context.Context, res workerpool.Result) (handled, apply bool) {
	var wErr *errWitnessFetch
	if errors.As(res.Err, &wErr) {
		s.setWitnessInFlight(wErr.height, false)
		s.wakeWitnessRequests()
		var missing *client.ErrWitnessNotFound
		switch {
		case errors.As(wErr.err, &missing):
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
	if _, held := s.pendingWitness[witness.Height]; held || witness.Height < s.height {
		return
	}
	s.pendingWitness[witness.Height] = witness
}
