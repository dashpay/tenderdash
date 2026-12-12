package blocksync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/internal/consensus"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

var (
	// errSidecarNeeded is returned for a verified block with a witness commitment,
	// under CONSENSUS_VERSION_3, when no sidecar is given.
	errSidecarNeeded = errors.New("the witness sidecar of the block is needed")
	// errWrongSidecar is returned for a sidecar that is not the one the verified
	// block commits to: whoever served it is faulty.
	errWrongSidecar = errors.New("served sidecar does not match the block's witness commitment")
)

type (
	applierOptionFunc func(*blockApplier)
	blockApplier      struct {
		mtx       sync.Mutex
		logger    log.Logger
		blockExec sm.Executor
		store     sm.BlockStore
		state     sm.State
		metrics   *consensus.Metrics
		stats     applyStats
		// lastCommit is the commit of the block most recently applied onto state,
		// with the proof of its verification. The next block carries that commit
		// as its LastCommit, so this is offered back when that block is validated
		// and applied, sparing a second threshold verification of the same commit.
		// Guarded by mtx, like state.
		lastCommit types.VerifiedCommit
		// lastDone is when the previous Apply returned, so the time the applier
		// sits idle waiting for the next block can be measured
		lastDone time.Time
		// Retain a successful ProcessProposal across commit-extension rejection,
		// so a retry of the same block and round does not process it again.
		processedState *sm.CurrentRoundState
		// processedBlockID is the complete block ID of processedState's block.
		processedBlockID types.BlockID
		// anchor holds the block IDs whose blocks are processed with their
		// witnesses omitted; nil without a witness trust anchor.
		anchor *anchorChain
	}
)

func applierWithMetrics(metrics *consensus.Metrics) applierOptionFunc {
	return func(applier *blockApplier) {
		applier.metrics = metrics
	}
}

func applierWithLogger(logger log.Logger) applierOptionFunc {
	return func(applier *blockApplier) {
		applier.logger = logger
	}
}

func applierWithState(state sm.State) applierOptionFunc {
	return func(applier *blockApplier) {
		applier.state = state
	}
}

func newBlockApplier(blockExec sm.Executor, store sm.BlockStore, opts ...applierOptionFunc) *blockApplier {
	applier := &blockApplier{
		blockExec: blockExec,
		store:     store,
		logger:    log.NewNopLogger(),
		metrics:   consensus.NopMetrics(),
	}
	for _, opt := range opts {
		opt(applier)
	}
	return applier
}

// Apply safely verifies, saves to the store and executes a block with commit.
// blockBytes is the block as it was committed, the bytes block was decoded
// from.
func (e *blockApplier) Apply(
	ctx context.Context,
	block *types.Block,
	blockBytes []byte,
	commit *types.Commit,
) error {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	e.observeWait()
	defer func() { e.lastDone = time.Now() }()
	return e.apply(ctx, block, blockBytes, commit, nil, 0)
}

// ApplyBytes is Apply for a block held only as the bytes it was committed with:
// it decodes the block from them first. Block sync keeps pending blocks in that
// form, so that a response waiting for a lower height does not hold a decoded
// copy beside its bytes. sidecar is the served witness sidecar of the block, or
// nil.
func (e *blockApplier) ApplyBytes(ctx context.Context, blockBytes []byte, commit *types.Commit, sidecar []byte) error {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	e.observeWait()
	defer func() { e.lastDone = time.Now() }()

	start := time.Now()
	block, err := decodeBlockAt(blockBytes, e.state.ConsensusParams.Version.SegregatedWitnessEnabled())
	decodeTime := e.observeSince("decode", start)
	if err != nil {
		return err
	}
	return e.apply(ctx, block, blockBytes, commit, sidecar, decodeTime)
}

// observeWait records the time between the end of the previous apply and the
// start of this one. With a fast application this is what the sync rate is
// actually limited by, and it is block fetching, not block execution.
func (e *blockApplier) observeWait() {
	if !e.lastDone.IsZero() {
		e.observeSince("wait", e.lastDone)
	}
}

// apply is Apply with the lock held. decodeTime is how long decoding block
// took, counted with building its part set in the per-block timings.
//
// Under CONSENSUS_VERSION_3 a block with a witness commitment is processed with
// sidecar, after the block and its commit are verified; errSidecarNeeded asks
// for it, and errWrongSidecar refuses one that is not the committed one. A block
// the trust anchor establishes is processed with its witnesses omitted instead. Below
// it the commitment is skipped, as earlier releases skip it.
func (e *blockApplier) apply(
	ctx context.Context,
	block *types.Block,
	blockBytes []byte,
	commit *types.Commit,
	sidecar []byte,
	decodeTime time.Duration,
) error {
	params := e.state.ConsensusParams
	if !params.Version.SegregatedWitnessEnabled() {
		block.WitnessPartSetHeader = nil
	} else if size := int64(len(blockBytes)); size > params.Block.MaxBytes {
		return fmt.Errorf("block of %d bytes exceeds the maximum of %d bytes", size, params.Block.MaxBytes)
	}

	// The part set is needed twice: to derive the block ID and to persist the
	// block. Building it builds a Merkle tree over the parts, so build it once
	// and pass it to both. It is cut from the bytes the block was committed
	// with, not from block: the commit's part set header is computed over those
	// bytes, and a re-encoding of block drops unknown fields and non-canonical
	// encoding. Only the standard cut is rebuilt, the one honest proposers use.
	// Consensus does not require it yet, and a block committed with another cut
	// fails the commit check whichever peer serves it.
	start := time.Now()
	blockParts := types.NewPartSetFromData(blockBytes, types.BlockPartSizeBytes)
	blockID := block.BlockID(blockParts)
	partSetTime := decodeTime + e.observeSince("partset", start)

	start = time.Now()
	verified, err := e.verify(ctx, blockID, block, commit)
	if err != nil {
		return err
	}
	verifyTime := time.Since(start)
	omit, err := e.anchorOmits(block, blockID)
	if err != nil {
		return err
	}
	witnesses := sm.BlockWitnesses{Omitted: omit}
	if !omit {
		if witnesses, err = blockWitnesses(block, sidecar, params.Block.MaxWitnessBytes); err != nil {
			return err
		}
	}

	// Validate the app response before persisting; save before FinalizeBlock so
	// crash recovery never finds the block store behind the application.
	start = time.Now()
	// Same reuse rule as consensus' ensureProcess: the same complete block ID,
	// which blocks with the same header and different sidecars do not share.
	if e.processedState == nil || e.processedState.Params.Source != sm.ProcessProposalSource ||
		e.processedState.WitnessesOmitted || !e.processedBlockID.Equals(blockID) ||
		!e.processedState.MatchesBlock(block.Header, commit.Round) {
		e.processedState = nil
		processed, err := e.blockExec.ProcessProposal(ctx, block, witnesses, commit.Round, e.state, true,
			e.lastCommit)
		if err != nil {
			panic(fmt.Sprintf("failed to process committed block (%d:%X): %v", block.Height, block.Hash(), err))
		}
		e.processedState = &processed
		e.processedBlockID = blockID
	}
	if err := sm.VerifyCommitExtensions(ctx, e.blockExec, commit); err != nil {
		e.metrics.CommitVerifyFailures.With("reason", consensus.CommitVerifyFailureReason(err)).Add(1)
		return err
	}
	processTime := time.Since(start)

	start = time.Now()
	if witnesses.Parts != nil || witnesses.Omitted {
		status := types.WitnessStatusValidated
		if witnesses.Omitted {
			status = types.WitnessStatusOmitted
		}
		err := e.store.SaveBlockWithWitness(block, blockParts, commit, witnesses.Parts, status)
		if err != nil {
			panic(fmt.Sprintf("failed to save committed block (%d:%X) with its witness status: %v",
				block.Height, block.Hash(), err))
		}
	} else {
		e.store.SaveBlock(block, blockParts, commit)
	}
	saveTime := e.observeSince("save", start)

	start = time.Now()
	// Block sync never proposes, so the response hints are not needed here.
	e.state, _, err = e.blockExec.FinalizeBlock(ctx, e.state, *e.processedState, blockID, block, commit, e.lastCommit)
	if err != nil {
		panic(fmt.Sprintf("failed to finalize committed block (%d:%X): %v", block.Height, block.Hash(), err))
	}
	// commit comes back as the next block's LastCommit
	e.processedState = nil
	e.lastCommit = verified
	execTime := processTime + time.Since(start)
	e.metrics.ObserveBlockSyncStage("exec", execTime)

	e.stats.add(partSetTime, verifyTime, saveTime, execTime)
	// ByteSize is the length of the bytes the part set was cut from, so the
	// metric costs nothing extra here
	e.metrics.RecordConsMetrics(block, blockParts.ByteSize())
	return nil
}

// anchorOmits says the verified block, with blockID, is processed with its
// witnesses omitted: the trust anchor establishes blockID for its height and the
// block has a witness commitment. Another block at such a height is refused, as
// its peer is faulty, unless it is the block at the anchor's height with the
// anchor's hash: its commit verified, so the anchor's part-set header is wrong.
// The anchor is then rejected and that block is validated with its sidecar; the
// blocks below it, proven by the hash chain alone, may already be omitted.
func (e *blockApplier) anchorOmits(block *types.Block, blockID types.BlockID) (bool, error) {
	want, ok := e.anchor.blockID(block.Height)
	switch {
	case !ok:
		return false, nil
	case want.Equals(blockID):
		return block.WitnessPartSetHeader != nil, nil
	case block.Height == e.anchor.anchor.Height && bytes.Equal(want.Hash, blockID.Hash):
		e.anchor.reject()
		e.logger.Error("witness trust anchor names the committed block with another part-set header, validating every witness",
			"height", block.Height,
			"anchor", want,
			"committed", blockID,
			"setting", "witness-trust-anchor")
		return false, nil
	default:
		return false, fmt.Errorf("%w at height %d: served %v, established %v", errNotAnchoredBlock, block.Height, blockID, want)
	}
}

// setAnchor sets the trust anchor whose blocks are processed with their
// witnesses omitted.
func (e *blockApplier) setAnchor(anchor *anchorChain) {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	e.anchor = anchor
}

// establishAnchor has the trust anchor omit the witnesses of the blocks whose
// block IDs, from low up, its walk established, unless they disagree with the
// last block applied meanwhile.
func (e *blockApplier) establishAnchor(anchor *anchorChain, low int64, ids []anchoredID) error {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	last := e.state.LastBlockHeight
	switch {
	case last >= anchor.anchor.Height:
		return errAnchorPassed
	case last >= low && !ids[last-low].blockID().Equals(e.state.LastBlockID):
		return fmt.Errorf("%w: block %d applied meanwhile is %v, the anchor establishes %v",
			errAnchorNotConnected, last, e.state.LastBlockID, ids[last-low].blockID())
	}
	anchor.establish(low, ids)
	return nil
}

// blockWitnesses returns the sidecar block is processed with: none for a block
// without a witness commitment, otherwise sidecar cut into parts, which must give
// the committed witness part set header.
func blockWitnesses(block *types.Block, sidecar []byte, maxWitnessBytes int64) (sm.BlockWitnesses, error) {
	header := block.WitnessPartSetHeader
	switch {
	case header == nil:
		return sm.BlockWitnesses{}, nil
	case sidecar == nil:
		return sm.BlockWitnesses{}, errSidecarNeeded
	case int64(len(sidecar)) > maxWitnessBytes:
		return sm.BlockWitnesses{}, fmt.Errorf("%w: %d bytes, max %d", errWrongSidecar, len(sidecar), maxWitnessBytes)
	}
	parts, err := types.MakeWitnessPartSet(sidecar)
	if err != nil {
		return sm.BlockWitnesses{}, fmt.Errorf("%w: %w", errWrongSidecar, err)
	}
	if !parts.Header().Equals(*header) {
		return sm.BlockWitnesses{}, fmt.Errorf("%w: part set header %v, committed %v", errWrongSidecar, parts.Header(), *header)
	}
	return sm.BlockWitnesses{Parts: parts}, nil
}

// Timings returns the average per-block cost of each stage of the apply
// pipeline since the previous call, and resets the counters. It reports false
// when no block was applied since then.
func (e *blockApplier) Timings() (applyTimings, bool) {
	return e.stats.take()
}

// State safely returns the last version of a state
func (e *blockApplier) State() sm.State {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	return e.state
}

// UpdateState safely updates a state on a new one
func (e *blockApplier) UpdateState(newState sm.State) {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	e.state = newState
	e.processedState = nil
	// the commit lastCommit verified was applied onto the replaced state, not onto
	// newState
	e.lastCommit = types.VerifiedCommit{}
}

// verify checks commit and then block against the current state, before the
// block is persisted. It returns commit with the proof of its verification;
// the next block carries commit as its LastCommit.
func (e *blockApplier) verify(
	ctx context.Context,
	blockID types.BlockID,
	block *types.Block,
	commit *types.Commit,
) (types.VerifiedCommit, error) {
	start := time.Now()
	verified, err := e.blockExec.VerifyCommit(e.state, blockID, block.Height, commit)
	e.observeSince("verify_commit", start)

	// If either of the checks failed we log the error and request for a new block
	// at that height
	if err != nil {
		err = fmt.Errorf("invalid a commit: %w", err)
		e.logger.Error(err.Error(),
			"commit", commit,
			"block_id", blockID,
			"height", block.Height,
		)
		return types.VerifiedCommit{}, err
	}
	// validate the block before we persist it
	start = time.Now()
	err = e.blockExec.ValidateBlock(ctx, e.state, block, e.lastCommit)
	e.observeSince("verify_block", start)
	if err != nil {
		err = fmt.Errorf("invalid block: %w", err)
		e.logger.Error(err.Error(),
			"commit", commit,
			"block_id", blockID,
			"height", block.Height,
		)
		return types.VerifiedCommit{}, err
	}
	return verified, nil
}

// observeSince records the time since start under stage and returns it, so the
// same measurement can also feed the per-block averages in applyStats.
func (e *blockApplier) observeSince(stage string, start time.Time) time.Duration {
	elapsed := time.Since(start)
	e.metrics.ObserveBlockSyncStage(stage, elapsed)
	return elapsed
}

// applyTimings is the average time a single block spends in each stage of the
// apply pipeline.
type applyTimings struct {
	// PartSet is decoding the block, when it is held as bytes, and the Merkle
	// tree over its parts
	PartSet time.Duration
	// Verify is commit signature verification and block validation
	Verify time.Duration
	// Save is persisting the block to the block store
	Save time.Duration
	// Exec is the ABCI round trip and the state store writes that follow it
	Exec time.Duration
}

// applyStats accumulates per-stage timings of the block apply pipeline. Block
// sync applies blocks one at a time, so this is where a slow sync shows up; the
// breakdown attributes it to building the part set, signature verification,
// disk or the ABCI application without needing a profiler.
type applyStats struct {
	mtx     sync.Mutex
	blocks  int64
	partSet time.Duration
	verify  time.Duration
	save    time.Duration
	exec    time.Duration
}

// add records the timings of a single applied block
func (s *applyStats) add(partSet, verify, save, exec time.Duration) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.blocks++
	s.partSet += partSet
	s.verify += verify
	s.save += save
	s.exec += exec
}

// take returns the per-block averages accumulated so far and resets the
// counters, so each caller sees the interval since the previous call
func (s *applyStats) take() (applyTimings, bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.blocks == 0 {
		return applyTimings{}, false
	}
	blocks := time.Duration(s.blocks)
	timings := applyTimings{
		PartSet: s.partSet / blocks,
		Verify:  s.verify / blocks,
		Save:    s.save / blocks,
		Exec:    s.exec / blocks,
	}
	s.blocks = 0
	s.partSet, s.verify, s.save, s.exec = 0, 0, 0, 0
	return timings, true
}
