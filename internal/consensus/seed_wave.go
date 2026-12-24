package consensus

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/dashpay/tenderdash/internal/p2p"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const (
	// seedShareEventName is emitted with a *types.SeedShare the reactor is to
	// send to the members of the quorum: this validator's own, or one it counted.
	seedShareEventName = "seedShare"
	// blockSeedEventName is emitted with the seedAnnouncement of a seed this node
	// just learned, for the reactor to broadcast.
	blockSeedEventName = "blockSeed"

	// seedInboxSize is how many shares and seeds from peers may wait for their
	// signature check. It holds the shares of the largest quorum kept early.
	seedInboxSize = 256
	// seedVerifiers is how many of them are checked at the same time.
	seedVerifiers = 4
	// maxEarlySeedSharesPerMember bounds the shares kept unchecked for a block
	// this node has not stored yet.
	maxEarlySeedSharesPerMember = 2

	// The time between two broadcasts of this validator's own share is a
	// fraction of the propose timeout, within these bounds. A chain can have a
	// propose timeout far longer than a message takes, and a lost share must not
	// hold its next block back for that long.
	seedShareMinInterval     = 250 * time.Millisecond
	seedShareMaxInterval     = time.Second
	seedShareIntervalDivisor = 8

	seedSignFirstRetry = 250 * time.Millisecond
	seedSignMaxRetry   = 2 * time.Second
	seedSignTimeout    = 10 * time.Second
)

// errSeedShareWrongValidator is returned for a seed share in the name of a
// validator that is not in the quorum of the block.
var errSeedShareWrongValidator = errors.New("seed share names a validator that is not in the quorum")

// seedAnnouncement is a seed with the quorum that signed it.
type seedAnnouncement struct {
	seed       *types.BlockSeed
	quorumHash []byte
}

func (a seedAnnouncement) toProto() *tmcons.BlockSeed {
	return &tmcons.BlockSeed{Seed: *a.seed.ToProto(), QuorumHash: a.quorumHash}
}

// seedTarget is the committed block whose seed the node collects.
type seedTarget struct {
	height  int64
	chainID string
	// blockID is read back from the block store, never taken from a proposal or
	// a round state: what a share signs is what this node has stored a verified
	// commit for.
	blockID types.BlockID
	// quorum is the validator set that committed the block. next is that of the
	// following height, which belongs to the same quorum but can list a member
	// the first one left out.
	quorum, next *types.ValidatorSet
	// interval is the time between broadcasts of this validator's share.
	interval time.Duration

	// The fields below are guarded by the lock of the wave.

	shares map[string]*types.SeedShare
	// relays holds when each share may be passed on again, by validator.
	relays map[string]seedRelay
	// struck holds the peers that sent a share or seed that does not verify.
	struck     map[types.NodeID]struct{}
	recovering bool
	seed       *types.BlockSeed
	// done is closed once the seed is known, or the wave moved on without it.
	done    chan struct{}
	started time.Time
}

// seedRelay is when a counted share may be passed on again: once gap has passed
// since at. gap doubles each time.
type seedRelay struct {
	at  time.Time
	gap time.Duration
}

func (t *seedTarget) member(proTxHash types.ProTxHash) *types.Validator {
	return seedMember(proTxHash, t.quorum, t.next)
}

// seedMember finds a member of the quorum of a, which b belongs to as well
// unless it is nil or names another one.
func seedMember(proTxHash types.ProTxHash, a, b *types.ValidatorSet) *types.Validator {
	if a == nil {
		return nil
	}
	if _, val := a.GetByProTxHash(proTxHash); val != nil {
		return val
	}
	if b != nil && sameQuorum(a, b) {
		_, val := b.GetByProTxHash(proTxHash)
		return val
	}
	return nil
}

// newSeedTarget returns the target for the block at height, whose commit the
// store holds. quorum committed it, next is the validator set after it.
func newSeedTarget(
	store sm.BlockStore,
	chainID string,
	height int64,
	quorum, next *types.ValidatorSet,
	timeouts types.TimeoutParams,
) (*seedTarget, error) {
	commit := store.LoadSeenCommitAt(height)
	if commit == nil {
		commit = store.LoadBlockCommit(height)
	}
	if commit == nil {
		// State sync stores the commit of its snapshot as the latest one only.
		commit = store.LoadSeenCommit()
	}
	if commit == nil || commit.Height != height {
		return nil, fmt.Errorf("no stored commit for height %d", height)
	}
	return &seedTarget{
		height:   height,
		chainID:  chainID,
		blockID:  commit.BlockID,
		quorum:   quorum,
		next:     next,
		interval: min(max(timeouts.TimeoutParamsOrDefaults().Propose/seedShareIntervalDivisor, seedShareMinInterval), seedShareMaxInterval),
		shares:   make(map[string]*types.SeedShare),
		relays:   make(map[string]seedRelay),
		struck:   make(map[types.NodeID]struct{}),
		done:     make(chan struct{}),
	}, nil
}

// seedInput is a share or seed from a peer. Exactly one of the two is set.
type seedInput struct {
	share  *types.SeedShare
	seed   *types.BlockSeed
	from   types.NodeID
	connID uint64
}

// seedWave obtains the seed of the last committed block: it signs this
// validator's share, passes on the shares of the others, and recovers the seed
// once it has enough of them.
//
// None of it runs on the consensus goroutine, which spends the time right after
// a commit finalizing the block: the shares of a quorum come in and are checked
// meanwhile. The consensus goroutine points the wave at a block (start), and
// learns the outcome from known and seedOf.
//
// Its signature checks do not draw on the verification budget. That budget has
// one consumer, the scheduler of the peer lanes, and is smaller than the share
// checks of one large quorum. What a peer can make this node check is bounded
// without it: one share per member and height that verifies, and one per
// connection that does not (see reportForger), on seedVerifiers goroutines.
type seedWave struct {
	logger     log.Logger
	metrics    *Metrics
	emitter    *eventemitter.EventEmitter
	peerErrors *chanQueue[peerErrorMsg]
	clock      clockwork.Clock

	inbox chan seedInput
	// startedCh wakes the goroutine that signs, knownCh the consensus goroutine.
	startedCh chan struct{}
	knownCh   chan struct{}

	mtx    sync.Mutex
	target *seedTarget
	// deciding is the height the node works on: the only one for which it keeps
	// shares unchecked, in early, by validator.
	deciding   int64
	validators *types.ValidatorSet
	early      map[string][]seedInput
}

func newSeedWave(
	logger log.Logger,
	metrics *Metrics,
	emitter *eventemitter.EventEmitter,
	peerErrors *chanQueue[peerErrorMsg],
) *seedWave {
	return &seedWave{
		logger:     logger,
		metrics:    metrics,
		emitter:    emitter,
		peerErrors: peerErrors,
		clock:      clockwork.NewRealClock(),
		inbox:      make(chan seedInput, seedInboxSize),
		startedCh:  make(chan struct{}, 1),
		knownCh:    make(chan struct{}, 1),
	}
}

// run starts the goroutines of the wave. Until then nothing is signed, in
// particular not while the WAL is replayed.
//
// Nobody waits for them to end: a call to the signer can outlive ctx.
func (w *seedWave) run(ctx context.Context, pv privValidator) {
	for range seedVerifiers {
		go w.verifyInbox(ctx)
	}
	if !pv.IsZero() {
		go w.shareOwn(ctx, pv)
	}
}

// start points the wave at a block that needs a seed and whose commit is
// stored. It does nothing if the wave is there already.
func (w *seedWave) start(target *seedTarget) {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	if w.target != nil && w.target.height == target.height {
		return
	}
	w.closeLocked()
	target.started = w.clock.Now()
	w.target = target
	var early map[string][]seedInput
	if w.deciding == target.height {
		early = w.early
	}
	w.decideLocked(target.height+1, target.next)
	for _, inputs := range early {
		for _, input := range inputs {
			w.enqueue(input)
		}
	}
	wake(w.startedCh)
}

// follow tells the wave which height the node works on, with which validators.
// They are nil below the consensus version that has seeds, and no share is kept
// early then.
func (w *seedWave) follow(height int64, validators *types.ValidatorSet) {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	w.decideLocked(height, validators)
}

func (w *seedWave) decideLocked(height int64, validators *types.ValidatorSet) {
	w.validators = validators
	if w.deciding != height {
		w.deciding = height
		w.early = nil
	}
}

// stop ends the collection of a seed nobody needs any more.
func (w *seedWave) stop() {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	w.closeLocked()
	w.target = nil
}

func (w *seedWave) closeLocked() {
	if w.target != nil && w.target.seed == nil {
		close(w.target.done)
	}
}

// collecting reports whether the wave is at the block of height.
func (w *seedWave) collecting(height int64) bool {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.target != nil && w.target.height == height
}

// known is signaled when a seed becomes known.
func (w *seedWave) known() <-chan struct{} { return w.knownCh }

// seedOf returns the seed of the block at height, once known.
func (w *seedWave) seedOf(height int64) *types.BlockSeed {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	if w.target == nil || w.target.height != height {
		return nil
	}
	return w.target.seed
}

// learn takes a verified seed of the block at the wave, and has it announced
// if it is news.
func (w *seedWave) learn(seed *types.BlockSeed) {
	w.mtx.Lock()
	t := w.target
	if t == nil || t.height != seed.Height || t.seed != nil {
		w.mtx.Unlock()
		return
	}
	t.seed = seed
	close(t.done)
	elapsed := w.clock.Now().Sub(t.started)
	w.mtx.Unlock()

	w.metrics.BlockSeedSeconds.Observe(elapsed.Seconds())
	w.logger.Debug("block seed known", "height", seed.Height, "took", elapsed)
	w.emitter.Emit(blockSeedEventName, seedAnnouncement{seed: seed, quorumHash: t.quorum.QuorumHash})
	wake(w.knownCh)
}

// offerShare takes a share from a peer if it can be news, without checking its
// signature. Taken is false for one that is not worth the check. It returns an
// error only for a share no honest peer would have sent. charge is asked right
// before the share is taken and may refuse it.
func (w *seedWave) offerShare(share *types.SeedShare, from types.NodeID, connID uint64, charge func() bool) error {
	w.mtx.Lock()
	input := seedInput{share: share, from: from, connID: connID}
	switch t := w.target; {
	case t != nil && share.Height == t.height:
		wanted, again, err := w.screenLocked(t, input)
		w.mtx.Unlock()
		if again != nil {
			w.emitter.Emit(seedShareEventName, again)
		}
		if err == nil && wanted && charge() {
			w.enqueue(input)
		}
		return err
	case share.Height == w.deciding && w.validators != nil:
		defer w.mtx.Unlock()
		if seedMember(share.ValidatorProTxHash, w.validators, nil) == nil || !charge() {
			return nil
		}
		w.keepEarlyLocked(input)
		return nil
	default:
		// The sender may be a height behind or ahead.
		w.mtx.Unlock()
		return nil
	}
}

// offerSeed is offerShare for a seed another node recovered.
func (w *seedWave) offerSeed(a seedAnnouncement, from types.NodeID, connID uint64, charge func() bool) {
	w.mtx.Lock()
	t := w.target
	wanted := t != nil && t.height == a.seed.Height && t.seed == nil && t.quorum.QuorumHash.Equal(a.quorumHash) &&
		!t.hasStruckLocked(from)
	w.mtx.Unlock()
	if wanted && charge() {
		w.enqueue(seedInput{seed: a.seed, from: from, connID: connID})
	}
}

func (t *seedTarget) hasStruckLocked(peer types.NodeID) bool {
	_, struck := t.struck[peer]
	return struck
}

// screenLocked runs the checks on a share for t that need no signature
// verification. For a share the wave has counted it returns the counted one if
// it is due to be passed on again.
//
// A node passes a share on as it counts it, and that can be lost on its way
// out. A validator sends its own share again every interval until the seed is
// known, but to a node that counted it those copies are not news. So a copy
// that arrives at least half an interval after the share was passed on has it
// passed on once more. Every copy a node passes on can set off others, so the
// time doubles with each: a wave that takes long, because the nodes are
// overloaded, does not feed itself. No signature check is needed: what goes out
// is the share this node verified, not the copy.
func (w *seedWave) screenLocked(t *seedTarget, input seedInput) (bool, *types.SeedShare, error) {
	share := input.share
	val := t.member(share.ValidatorProTxHash)
	if val == nil {
		return false, nil, errSeedShareWrongValidator
	}
	if t.seed != nil || t.hasStruckLocked(input.from) {
		return false, nil, nil
	}
	key := string(share.ValidatorProTxHash)
	if counted := t.shares[key]; counted != nil {
		now, last := w.clock.Now(), t.relays[key]
		if now.Sub(last.at) < last.gap {
			return false, nil, nil
		}
		t.relays[key] = seedRelay{at: now, gap: 2 * last.gap}
		return false, counted, nil
	}
	// A node outside the quorum does not hold the members' key shares. It takes
	// the seed from its peers instead.
	return val.PubKey != nil, nil, nil
}

// keepEarlyLocked keeps a share for the block the node is deciding. The sender
// stored the commit before this node did, which is the normal case for every
// node but the first. Two different shares can name one member, of which one is
// forged; both are kept, so whoever sends the forged one first gains nothing. A
// peer gets one of the two places only, so it cannot take both with forgeries.
func (w *seedWave) keepEarlyLocked(input seedInput) {
	key := string(input.share.ValidatorProTxHash)
	kept := w.early[key]
	if len(kept) >= maxEarlySeedSharesPerMember {
		return
	}
	for _, other := range kept {
		if other.from == input.from || other.share.Signature.Equal(input.share.Signature) {
			return
		}
	}
	if w.early == nil {
		w.early = make(map[string][]seedInput)
	}
	w.early[key] = append(kept, input)
}

// enqueue hands an input to the verifiers. One there is no room for is dropped:
// shares and seeds are sent again until the seed is known.
func (w *seedWave) enqueue(input seedInput) {
	select {
	case w.inbox <- input:
	default:
		w.logger.Debug("dropping seed share or seed there is no room for", "peer", input.from)
	}
}

func (w *seedWave) verifyInbox(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case input := <-w.inbox:
			err := w.verify(input)
			if err == nil {
				continue
			}
			w.logger.Debug("rejected seed share or seed", "peer", input.from, "err", err)
			if errors.Is(err, types.ErrSeedShareInvalidSignature) || errors.Is(err, types.ErrBlockSeedInvalidSignature) {
				w.reportForger(input, err)
			}
		}
	}
}

// reportForger costs a peer its connection. A node passes on only shares and
// seeds it verified, for a block that is final, so an honest peer never sends
// one that does not verify.
func (w *seedWave) reportForger(input seedInput, err error) {
	if w.peerErrors == nil {
		return
	}
	select {
	case w.peerErrors.ch <- peerErrorMsg{
		PeerID: input.from,
		ConnID: input.connID,
		Err:    fmt.Errorf("%w: %w", p2p.ErrRejectedPeerInput, err),
		Fatal:  true,
	}:
	default:
	}
}

// verify checks an input against the block the wave is at, and counts it.
func (w *seedWave) verify(input seedInput) error {
	w.mtx.Lock()
	t := w.target
	var wanted bool
	var err error
	switch {
	case t == nil:
	case input.seed != nil:
		wanted = t.height == input.seed.Height && t.seed == nil && !t.hasStruckLocked(input.from)
	case t.height == input.share.Height:
		wanted, _, err = w.screenLocked(t, input)
	}
	w.mtx.Unlock()
	if err != nil || !wanted {
		return err
	}
	if input.seed != nil {
		err = input.seed.Verify(t.chainID, t.blockID, t.quorum)
	} else {
		err = input.share.Verify(t.chainID, t.quorum.QuorumType, t.quorum.QuorumHash, t.blockID,
			t.member(input.share.ValidatorProTxHash).PubKey)
	}
	if err != nil {
		w.mtx.Lock()
		t.struck[input.from] = struct{}{}
		w.mtx.Unlock()
		return err
	}
	if input.seed != nil {
		w.learn(input.seed)
		return nil
	}
	w.count(t, input.share)
	return nil
}

// count takes a verified share, passes it on if it is news, and recovers the
// seed once there are enough.
func (w *seedWave) count(t *seedTarget, share *types.SeedShare) {
	key := string(share.ValidatorProTxHash)
	w.mtx.Lock()
	if w.target != t || t.seed != nil || t.shares[key] != nil {
		w.mtx.Unlock()
		return
	}
	t.shares[key] = share
	t.relays[key] = seedRelay{at: w.clock.Now(), gap: t.interval / 2}
	enough := !t.recovering && len(t.shares) >= t.quorum.QuorumTypeThresholdCount()
	t.recovering = t.recovering || enough
	collected := t.collectLocked()
	w.mtx.Unlock()

	w.emitter.Emit(seedShareEventName, share)
	for enough {
		seed, err := types.RecoverBlockSeed(t.chainID, t.blockID, t.quorum, collected)
		if err == nil {
			w.learn(seed)
			return
		}
		w.logger.Error("cannot recover block seed", "height", t.height, "shares", len(collected), "err", err)
		// Shares counted meanwhile started no recovery of their own. Without
		// any, the next share does.
		w.mtx.Lock()
		enough = len(t.shares) > len(collected)
		t.recovering = enough
		collected = t.collectLocked()
		w.mtx.Unlock()
	}
}

func (t *seedTarget) collectLocked() []*types.SeedShare {
	shares := make([]*types.SeedShare, 0, len(t.shares))
	for _, share := range t.shares {
		shares = append(shares, share)
	}
	return shares
}

// shareOwn signs this validator's share for each block the wave is pointed at,
// and broadcasts it until the seed is known. One share at a time: the signer
// can be Dash Core, over a client whose calls cannot be interrupted.
func (w *seedWave) shareOwn(ctx context.Context, pv privValidator) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.startedCh:
		}
		w.mtx.Lock()
		t := w.target
		w.mtx.Unlock()
		if t == nil || t.member(pv.ProTxHash) == nil {
			continue
		}
		share := w.signOwn(ctx, pv, t)
		if share == nil {
			continue
		}
		w.count(t, share)
		for w.wait(ctx, t, t.interval) {
			w.emitter.Emit(seedShareEventName, share)
		}
	}
}

// signOwn signs this validator's share for t, trying again until it succeeds,
// and returns nil if the share is not needed any more.
func (w *seedWave) signOwn(ctx context.Context, pv privValidator, t *seedTarget) *types.SeedShare {
	index, _ := t.quorum.GetByProTxHash(pv.ProTxHash)
	pb := &tmproto.SeedShare{
		Height:             t.height,
		ValidatorProTxHash: pv.ProTxHash,
		ValidatorIndex:     max(index, 0),
	}
	for retry := seedSignFirstRetry; ; retry = min(2*retry, seedSignMaxRetry) {
		signCtx, cancel := context.WithTimeout(ctx, seedSignTimeout)
		err := pv.SignSeedShare(signCtx, t.chainID, t.quorum.QuorumType, t.quorum.QuorumHash, t.blockID, pb)
		cancel()
		var share *types.SeedShare
		if err == nil {
			share, err = types.SeedShareFromProto(pb)
		}
		if pubKey := t.member(pv.ProTxHash).PubKey; err == nil && pubKey != nil {
			err = share.Verify(t.chainID, t.quorum.QuorumType, t.quorum.QuorumHash, t.blockID, pubKey)
		}
		if err == nil {
			return share
		}
		if errors.Is(err, types.ErrSigningNotSupported) {
			w.logger.Error("this node's signer cannot sign seed shares", "height", t.height)
			return nil
		}
		w.logger.Error("cannot sign seed share; trying again", "height", t.height, "retry_in", retry, "err", err)
		if !w.wait(ctx, t, retry) {
			return nil
		}
	}
}

// wait reports whether the seed of t is still wanted after d.
func (w *seedWave) wait(ctx context.Context, t *seedTarget, d time.Duration) bool {
	timer := w.clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.done:
		return false
	case <-timer.Chan():
		return true
	}
}

// wake signals ch without waiting; a signal that is still pending stands for
// both.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
