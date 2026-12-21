package blocksync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jonboulle/clockwork"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/crypto"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/workerpool"
	"github.com/dashpay/tenderdash/types"
)

const (
	// anchorHeaderTimeout bounds one light block request of the anchor walk.
	anchorHeaderTimeout = 10 * time.Second
	// anchorRetryInterval is how long the anchor walk waits, once no peer served
	// a header it needs, before it asks again.
	anchorRetryInterval = sidecarReportInterval
	// maxAnchorFetches is how many heights the anchor walk requests at once,
	// each from another peer.
	maxAnchorFetches = 16
)

var (
	// errAnchorNotConnected is a trust anchor whose headers do not lead to this
	// node's chain. It is never a reason to omit witnesses.
	errAnchorNotConnected = errors.New("witness trust anchor cannot be connected to this node's chain")
	// errNotAnchoredBlock is a served block other than the one the trust anchor
	// establishes for its height: whoever served it is faulty.
	errNotAnchoredBlock = errors.New("served block differs from the one the witness trust anchor establishes")
	// errAnchorPassed ends an anchor walk once block sync applied the anchor's
	// height without it.
	errAnchorPassed = errors.New("block sync passed the witness trust anchor height")
)

// TrustAnchor is the witness trust anchor an operator configured: a height and
// the header hash at that height. Block sync may process that
// block and its ancestors with their witnesses omitted.
type TrustAnchor struct {
	Height int64
	Hash   []byte
}

// LightBlockFetcher requests the light block at height from peer on the light
// block channel. A nil light block with a nil error means the peer does not
// hold it.
type LightBlockFetcher interface {
	LightBlock(ctx context.Context, height int64, peer types.NodeID) (*types.LightBlock, error)
}

// LightBlockFunc adapts a function to LightBlockFetcher.
type LightBlockFunc func(ctx context.Context, height int64, peer types.NodeID) (*types.LightBlock, error)

// LightBlock implements LightBlockFetcher.
func (f LightBlockFunc) LightBlock(ctx context.Context, height int64, peer types.NodeID) (*types.LightBlock, error) {
	return f(ctx, height, peer)
}

// WithTrustAnchor sets the witness trust anchor and where block sync fetches the
// headers below it.
func WithTrustAnchor(anchor TrustAnchor, lightBlocks LightBlockFetcher) OptionFunc {
	return func(s *Synchronizer) {
		s.anchor = &anchorChain{anchor: anchor}
		s.lightBlocks = lightBlocks
	}
}

// anchoredID is a complete block ID held in arrays: one per ancestor.
type anchoredID struct {
	hash, partsHash, stateID [crypto.HashSize]byte
	total                    uint32
}

// packBlockID packs id, which must be complete.
func packBlockID(id types.BlockID) anchoredID {
	var a anchoredID
	copy(a.hash[:], id.Hash)
	copy(a.partsHash[:], id.PartSetHeader.Hash)
	copy(a.stateID[:], id.StateID)
	a.total = id.PartSetHeader.Total
	return a
}

func (a *anchoredID) blockID() types.BlockID {
	return types.BlockID{
		Hash:          bytes.Clone(a.hash[:]),
		PartSetHeader: types.PartSetHeader{Total: a.total, Hash: bytes.Clone(a.partsHash[:])},
		StateID:       bytes.Clone(a.stateID[:]),
	}
}

// anchorChain holds the ancestor IDs established by the walk once the anchor
// connects to this node's chain. A nil anchorChain is no anchor. No other
// lock is taken while mtx is held.
type anchorChain struct {
	anchor TrustAnchor

	mtx sync.RWMutex
	// low is the first covered height, zero until connected or once released.
	// ids holds complete IDs for [low, anchor.Height), empty at the anchor alone.
	low int64
	ids []anchoredID
	// rejected says the anchor turned out not to name this node's chain.
	rejected bool
	// heldChecked says the anchor has been compared with the block this node holds.
	heldChecked bool
}

// omits checks a verified block against the connected anchor. The anchor
// supplies only the header hash. Each ancestor must match the complete ID
// committed by the header above it.
func (c *anchorChain) omits(block *types.Block, id types.BlockID) (bool, error) {
	if c == nil {
		return false, nil
	}
	c.mtx.RLock()
	defer c.mtx.RUnlock()
	if !c.coversLocked(block.Height) {
		return false, nil
	}
	if block.Height == c.anchor.Height {
		if !bytes.Equal(id.Hash, c.anchor.Hash) {
			return false, fmt.Errorf("%w at height %d: served hash %X, anchor hash %X",
				errNotAnchoredBlock, block.Height, []byte(id.Hash), c.anchor.Hash)
		}
	} else if want := c.ids[block.Height-c.low].blockID(); !want.Equals(id) {
		return false, fmt.Errorf("%w at height %d: served %v, established %v", errNotAnchoredBlock, block.Height, id, want)
	}
	return block.WitnessPartSetHeader != nil, nil
}

// covers says the walk connected and established the block at height.
func (c *anchorChain) covers(height int64) bool {
	if c == nil {
		return false
	}
	c.mtx.RLock()
	defer c.mtx.RUnlock()
	return c.coversLocked(height)
}

func (c *anchorChain) coversLocked(height int64) bool {
	return !c.rejected && c.low > 0 && height >= c.low && height <= c.anchor.Height
}

// holdsHandover says block sync, waiting to apply nextHeight, stays below the
// height of an anchor not rejected.
func (c *anchorChain) holdsHandover(nextHeight int64) bool {
	if c == nil {
		return false
	}
	c.mtx.RLock()
	defer c.mtx.RUnlock()
	return !c.rejected && nextHeight <= c.anchor.Height
}

func (c *anchorChain) establish(low int64, ids []anchoredID) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.low, c.ids = low, ids
}

// reject marks the anchor unusable and drops any established block IDs. It
// reports whether the anchor was neither rejected nor checked against a held
// block already.
func (c *anchorChain) reject() bool {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	fresh := !c.rejected && !c.heldChecked
	c.rejected = true
	c.low = 0
	c.ids = nil
	return fresh
}

// release drops any established block IDs without changing the anchor's
// rejection or held-check state.
func (c *anchorChain) release() {
	if c == nil {
		return
	}
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.low = 0
	c.ids = nil
}

// releaseThrough drops the established block IDs once height has reached the
// last covered height.
func (c *anchorChain) releaseThrough(height int64) {
	if c == nil {
		return
	}
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if height >= c.anchor.Height {
		c.low = 0
		c.ids = nil
	}
}

// claimHeldCheck claims the one-time comparison against the locally held block,
// returning false if the anchor is unset, already rejected, or already checked.
func (c *anchorChain) claimHeldCheck() bool {
	if c == nil {
		return false
	}
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if c.rejected || c.heldChecked {
		return false
	}
	c.heldChecked = true
	return true
}

// heldAnchorMismatch compares the anchor of a node whose last applied height is
// at or above it with the header hash the node holds for its height:
// state's LastBlockID at that height, otherwise the stored block. It returns
// nil when they are equal or the node holds neither.
func heldAnchorMismatch(state sm.State, blockStore sm.BlockStore, anchor TrustAnchor) error {
	var held types.BlockID
	if anchor.Height == state.LastBlockHeight {
		held = state.LastBlockID
	} else if blockStore != nil {
		if meta := blockStore.LoadBlockMeta(anchor.Height); meta != nil {
			held = meta.BlockID
		}
	}
	if held.IsNil() || bytes.Equal(held.Hash, anchor.Hash) {
		return nil
	}
	return fmt.Errorf("witness trust anchor at height %d is %X, this node holds %X",
		anchor.Height, anchor.Hash, []byte(held.Hash))
}

// anchorWalker fetches the headers below a trust anchor.
type anchorWalker struct {
	logger      log.Logger
	clock       clockwork.Clock
	peers       *InMemPeerStore
	lightBlocks LightBlockFetcher
	retry       time.Duration
	// passed says block sync applied the anchor's height meanwhile.
	passed func() bool
}

// servedHeader is a header a peer served, not checked yet.
type servedHeader struct {
	header *types.Header
	peer   types.NodeID
}

// walk checks the anchor's header hash, then follows LastBlockID down to
// state's last block or the initial height. Each lower header must match the
// hash and state ID from the header above. It returns the first covered height
// and the complete IDs below the anchor in ascending order.
func (w *anchorWalker) walk(ctx context.Context, anchor TrustAnchor, state sm.State) (int64, []anchoredID, error) {
	low := state.LastBlockHeight + 1
	if state.LastBlockHeight == 0 {
		low = state.InitialHeight
	}
	if anchor.Height < low {
		return 0, nil, errAnchorPassed
	}
	// Grown as headers are proven, highest first: an anchor height no peer has
	// reached costs nothing.
	var ids []anchoredID
	fetched := map[int64]servedHeader{}
	refused := map[int64]map[types.NodeID]bool{}
	if len(anchor.Hash) != crypto.HashSize {
		return 0, nil, fmt.Errorf("%w: invalid anchor hash length %d", errAnchorNotConnected, len(anchor.Hash))
	}
	var want types.BlockID
	for height := anchor.Height; height >= low; {
		if height < anchor.Height && !want.IsComplete() {
			return 0, nil, fmt.Errorf("%w: the block ID established for height %d is incomplete: %v",
				errAnchorNotConnected, height, want)
		}
		served, ok := fetched[height]
		if !ok {
			if err := w.fetch(ctx, anchor.Height, height, low, fetched, refused); err != nil {
				return 0, nil, err
			}
			continue
		}
		delete(fetched, height)
		if height == anchor.Height {
			if !bytes.Equal(served.header.Hash(), anchor.Hash) {
				refuse(refused, height, served.peer, true)
				continue
			}
		} else {
			if !bytes.Equal(served.header.Hash(), want.Hash) || !bytes.Equal(served.header.StateID().Hash(), want.StateID) {
				refuse(refused, height, served.peer, true)
				continue
			}
			ids = append(ids, packBlockID(want))
		}
		delete(refused, height)
		want = served.header.LastBlockID
		height--
	}
	switch {
	case state.LastBlockHeight == 0 && !want.IsNil():
		return 0, nil, fmt.Errorf("%w: the header at the initial height %d names a previous block %v",
			errAnchorNotConnected, low, want)
	case state.LastBlockHeight != 0 && !want.Equals(state.LastBlockID):
		return 0, nil, fmt.Errorf("%w: the header at height %d names the previous block %v, this node's block %d is %v",
			errAnchorNotConnected, low, want, state.LastBlockHeight, state.LastBlockID)
	}
	slices.Reverse(ids)
	return low, ids, nil
}

// refuse records that peer served no usable header for height; mismatched says
// its header hash or state ID differed from the established block ID.
func refuse(refused map[int64]map[types.NodeID]bool, height int64, peer types.NodeID, mismatched bool) {
	if refused[height] == nil {
		refused[height] = map[types.NodeID]bool{}
	}
	refused[height][peer] = mismatched
}

// fetch requests the header at top, and those below it down to low, each from
// another peer that has not served an unusable header for that height. A peer
// serves the light block of a height only once it holds the next block, which
// carries the commit. When no peer is left to ask for the header at top, fetch
// reports it, unless it knows no peer yet, and waits before every peer may be
// asked again.
func (w *anchorWalker) fetch(
	ctx context.Context,
	anchorHeight, top, low int64,
	fetched map[int64]servedHeader,
	refused map[int64]map[types.NodeID]bool,
) error {
	if w.passed() {
		return errAnchorPassed
	}
	type request struct {
		height int64
		peer   types.NodeID
	}
	var requests []request
	busy := map[types.NodeID]bool{}
	peers := w.peers.All()
	for height := top; height >= low && height > top-maxAnchorFetches; height-- {
		if _, ok := fetched[height]; ok {
			continue
		}
		for _, peer := range peers {
			_, isRefused := refused[height][peer.peerID]
			if busy[peer.peerID] || isRefused || height < peer.base || height >= peer.height {
				continue
			}
			busy[peer.peerID] = true
			requests = append(requests, request{height: height, peer: peer.peerID})
			break
		}
	}
	served := make([]*types.LightBlock, len(requests))
	done := make(chan struct{}, len(requests))
	for i, req := range requests {
		go func() {
			defer func() { done <- struct{}{} }()
			reqCtx, cancel := context.WithTimeout(ctx, anchorHeaderTimeout)
			defer cancel()
			if lb, err := w.lightBlocks.LightBlock(reqCtx, req.height, req.peer); err == nil {
				served[i] = lb
			}
		}()
	}
	for range requests {
		<-done
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, req := range requests {
		lb := served[i]
		if lb == nil || lb.SignedHeader == nil || lb.Header == nil || lb.Height != req.height {
			refuse(refused, req.height, req.peer, false)
			continue
		}
		fetched[req.height] = servedHeader{header: lb.Header, peer: req.peer}
	}
	if _, ok := fetched[top]; ok || (len(requests) > 0 && requests[0].height == top) {
		return nil
	}
	w.reportUnserved(anchorHeight, top, peers, refused[top])
	delete(refused, top)
	// Known limitation: a window waits for its slowest request, and a peer that
	// does not answer is refused for one height only, so it costs every window
	// anchorHeaderTimeout while it stays connected.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.clock.After(w.retry):
		return nil
	}
}

// reportUnserved reports, unless no peer is known yet, why no peer is left to
// ask for the header at top.
func (w *anchorWalker) reportUnserved(anchorHeight, top int64, peers []PeerData, refused map[types.NodeID]bool) {
	if len(peers) == 0 {
		return
	}
	var maxPeerHeight int64
	for _, peer := range peers {
		maxPeerHeight = max(maxPeerHeight, peer.height)
	}
	mismatched := false
	for _, m := range refused {
		mismatched = mismatched || m
	}
	switch {
	case maxPeerHeight <= top && top == anchorHeight:
		w.logger.Error("no peer has reached the witness trust anchor height, asking again; "+
			"block sync does not hand over to consensus below it",
			"height", top,
			"anchor_height", anchorHeight,
			"max_peer_height", maxPeerHeight,
			"setting", "witness-trust-anchor",
			"retry_in", w.retry)
	case mismatched && top == anchorHeight:
		w.logger.Error("peers serve a header at the witness trust anchor height with a different hash, "+
			"asking again; check the anchor hash",
			"anchor_height", anchorHeight,
			"setting", "witness-trust-anchor",
			"retry_in", w.retry)
	case mismatched:
		w.logger.Error("peers serve a header below the witness trust anchor with a different hash or state ID, "+
			"asking again",
			"height", top,
			"anchor_height", anchorHeight,
			"retry_in", w.retry)
	default:
		w.logger.Error("no peer serves a header below the witness trust anchor, asking again; "+
			"witnesses are validated meanwhile",
			"height", top,
			"anchor_height", anchorHeight,
			"peers", len(peers),
			"retry_in", w.retry)
	}
}

// startAnchor compares a trust anchor at or below the last applied height with
// the block this node holds, or starts the walk that connects it.
func (s *Synchronizer) startAnchor(ctx context.Context, state sm.State) {
	if s.anchor == nil {
		return
	}
	if state.LastBlockHeight >= s.anchor.anchor.Height {
		s.checkHeldAnchor(state)
		return
	}
	s.Go(ctx, func(ctx context.Context) { s.connectAnchor(ctx, state) })
}

func (s *Synchronizer) checkHeldAnchor(state sm.State) {
	if s.anchor == nil || s.applier == nil || state.LastBlockHeight < s.anchor.anchor.Height {
		return
	}
	if !s.anchor.claimHeldCheck() {
		return
	}
	if err := heldAnchorMismatch(state, s.applier.store, s.anchor.anchor); err != nil {
		s.logger.Error("witness trust anchor differs from the block this node holds at its height",
			"error", err,
			"setting", "witness-trust-anchor")
	}
}

// checkHeldAnchorOnHandover compares a still-pending anchor with the committed
// state before normal handover stops the synchronizer and cancels the walker.
func (s *Synchronizer) checkHeldAnchorOnHandover(ctx context.Context) {
	if ctx.Err() != nil || s.anchor == nil || s.applier == nil {
		return
	}
	s.checkHeldAnchor(s.applier.State())
}

// connectAnchor walks the headers below the anchor down to state's last block
// and, once they connect, lets the applier omit the witnesses of their blocks.
func (s *Synchronizer) connectAnchor(ctx context.Context, state sm.State) {
	anchor := s.anchor.anchor
	walker := anchorWalker{
		logger:      s.logger,
		clock:       s.clock,
		peers:       s.peerStore,
		lightBlocks: s.lightBlocks,
		retry:       anchorRetryInterval,
		passed: func() bool {
			height, _ := s.GetStatus()
			return height > anchor.Height
		},
	}
	low, ids, err := walker.walk(ctx, anchor, state)
	if err == nil {
		err = s.applier.establishAnchor(s.anchor, low, ids)
	}
	switch {
	case err == nil:
		s.logger.Info("witness trust anchor connected, omitting the witnesses of its blocks",
			"anchor_height", anchor.Height,
			"from_height", low)
		s.wakeApply(ctx)
	case errors.Is(err, errAnchorPassed):
		s.checkHeldAnchor(s.applier.State())
	case ctx.Err() != nil:
	default:
		if s.anchor.reject() {
			s.logger.Error("witness trust anchor rejected, validating every witness",
				"anchor_height", anchor.Height,
				"error", err,
				"setting", "witness-trust-anchor")
		}
	}
}

// applyWake is the result of a job that only has the consumer apply what it
// holds.
type applyWake struct{}

// wakeApply has the consumer apply the blocks it holds, which may wait for a
// sidecar the anchor made unnecessary.
func (s *Synchronizer) wakeApply(ctx context.Context) {
	s.jobProgressCounter.Add(1)
	job := workerpool.NewJob(func(context.Context) workerpool.Result { return workerpool.Result{Value: applyWake{}} })
	if err := s.workerPool.Send(ctx, job); err != nil {
		s.jobProgressCounter.Add(-1)
	}
}
