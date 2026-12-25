package consensus

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	statemocks "github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/eventemitter"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const seedTestChainID = "seed-chain"

type seedWaveFixture struct {
	*seedWave
	valSet    *types.ValidatorSet
	privVals  []types.PrivValidator
	blockID   types.BlockID
	peerErrs  *chanQueue[peerErrorMsg]
	mtx       sync.Mutex // guards the two below
	sent      []*types.SeedShare
	announced []*BlockSeedMessage
}

func newSeedWaveFixture(t *testing.T, members int) *seedWaveFixture {
	t.Helper()
	valSet, privVals := types.RandValidatorSet(members)
	f := &seedWaveFixture{
		valSet:   valSet,
		privVals: privVals,
		blockID: types.BlockID{
			Hash:          crypto.Checksum([]byte("block")),
			PartSetHeader: types.PartSetHeader{Total: 1, Hash: crypto.Checksum([]byte("parts"))},
			StateID:       crypto.Checksum([]byte("state")),
		},
		peerErrs: &chanQueue[peerErrorMsg]{ch: make(chan peerErrorMsg, 10)},
	}
	emitter := eventemitter.New()
	emitter.AddListener(seedShareEventName, func(data eventemitter.EventData) error {
		f.mtx.Lock()
		defer f.mtx.Unlock()
		f.sent = append(f.sent, data.(*types.SeedShare))
		return nil
	})
	emitter.AddListener(blockSeedEventName, func(data eventemitter.EventData) error {
		f.mtx.Lock()
		defer f.mtx.Unlock()
		f.announced = append(f.announced, data.(*BlockSeedMessage))
		return nil
	})
	f.seedWave = newSeedWave(log.NewNopLogger(), NopMetrics(), emitter, f.peerErrs)
	return f
}

// target is the block at height, committed by the fixture's quorum, as read
// back from the store.
func (f *seedWaveFixture) newTarget(t *testing.T, height int64) *seedTarget {
	t.Helper()
	blocks := &statemocks.BlockStore{}
	blocks.On("LoadSeenCommitAt", height).Return(types.NewCommit(height, 0, f.blockID, nil, nil))
	target, err := newSeedTarget(blocks, seedTestChainID, height, f.valSet, f.valSet, types.TimeoutParams{})
	require.NoError(t, err)
	return target
}

func (f *seedWaveFixture) share(t *testing.T, member int, height int64) *types.SeedShare {
	t.Helper()
	return signSeedShare(t, f.privVals[member], f.valSet, seedTestChainID, height, f.blockID)
}

func signSeedShare(
	t *testing.T,
	pv types.PrivValidator,
	valSet *types.ValidatorSet,
	chainID string,
	height int64,
	blockID types.BlockID,
) *types.SeedShare {
	t.Helper()
	proTxHash, err := pv.GetProTxHash(context.Background())
	require.NoError(t, err)
	index, _ := valSet.GetByProTxHash(proTxHash)
	pb := &tmproto.SeedShare{Height: height, ValidatorProTxHash: proTxHash, ValidatorIndex: index}
	require.NoError(t, pv.SignSeedShare(context.Background(), chainID, valSet.QuorumType, valSet.QuorumHash, blockID, pb))
	share, err := types.SeedShareFromProto(pb)
	require.NoError(t, err)
	return share
}

// offer hands a share to the wave as the reactor does, and has everything in
// the inbox verified.
func (f *seedWaveFixture) offer(share *types.SeedShare, from types.NodeID) error {
	if err := f.offerShare(share, from, 1, func() bool { return true }); err != nil {
		return err
	}
	return f.verifyAll()
}

func (f *seedWaveFixture) verifyAll() error {
	var errs error
	for len(f.inbox) > 0 {
		errs = errors.Join(errs, f.verify(<-f.inbox))
	}
	return errs
}

func TestSeedWaveRecoversTheSeedFromSharesOfPeers(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	f.follow(9, f.valSet)
	f.start(f.newTarget(t, 8))
	threshold := f.valSet.QuorumTypeThresholdCount()

	for i := range threshold {
		require.Nil(t, f.seedOf(8))
		require.NoError(t, f.offer(f.share(t, i, 8), "peer"))
		require.Len(t, f.sent, i+1, "a share is passed on as it is counted")
		require.NoError(t, f.offer(f.share(t, i, 8), "other"), "a copy")
		require.Len(t, f.sent, i+1, "but not again at once")
	}
	seed := f.seedOf(8)
	require.NotNil(t, seed)
	require.NoError(t, seed.Verify(seedTestChainID, f.blockID, f.valSet))
	require.Len(t, f.announced, 1)
	require.Equal(t, f.valSet.QuorumHash, f.announced[0].QuorumHash)
	require.Len(t, f.known(), 1, "the consensus goroutine is woken")
	require.Nil(t, f.seedOf(9))

	// The last share comes too late to matter, and nobody is charged for it.
	require.NoError(t, f.offerShare(f.share(t, threshold, 8), "peer", 1, func() bool {
		t.Fatal("charged for a share that is not needed")
		return false
	}))
	require.Empty(t, f.inbox)
}

// Every node but the first stores a commit after some peer did, and gets shares
// for a block it has yet to store.
func TestSeedWaveKeepsSharesThatComeEarly(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	f.follow(8, f.valSet)

	forged := f.share(t, 0, 8)
	forged.Signature = f.share(t, 1, 8).Signature
	require.NoError(t, f.offer(forged, "forger"))
	for i := range f.valSet.QuorumTypeThresholdCount() {
		require.NoError(t, f.offer(f.share(t, i, 8), "peer"))
		require.NoError(t, f.offer(f.share(t, i, 8), "peer"), "a copy takes no place")
	}
	third := f.share(t, 0, 8)
	third.Signature = f.share(t, 2, 8).Signature
	require.NoError(t, f.offer(third, "forger"), "one peer has one share kept in one name")
	require.NoError(t, f.offer(third, "another forger"), "and all peers together two")
	require.NoError(t, f.offer(f.share(t, 0, 9), "peer"), "nor any for a later height")
	require.Equal(t, 1+f.valSet.QuorumTypeThresholdCount(), f.countEarly())
	require.Empty(t, f.sent, "nothing is verified, counted or passed on yet")
	require.Empty(t, f.peerErrs.ch)

	f.start(f.newTarget(t, 8))
	_ = f.verifyAll()
	require.NotNil(t, f.seedOf(8), "a forged share in a member's name does not keep the real one out")

	// Shares of a height that turned out to need no seed are dropped.
	require.NoError(t, f.offer(f.share(t, 0, 9), "peer"))
	require.Equal(t, 1, f.countEarly())
	f.follow(10, f.valSet)
	require.Zero(t, f.countEarly())
}

func (f *seedWaveFixture) countEarly() int {
	var count int
	for _, inputs := range f.early {
		count += len(inputs)
	}
	return count
}

func TestSeedWaveKeepsEarlySharesOfMembersOnly(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	other := newSeedWaveFixture(t, 4)
	f.follow(9, f.valSet)
	require.NoError(t, f.offer(other.share(t, 0, 9), "peer"))
	require.Zero(t, f.countEarly())
	f.follow(9, nil)
	require.NoError(t, f.offer(f.share(t, 0, 9), "peer"))
	require.Zero(t, f.countEarly())
}

func TestSeedWaveRefusesForgedInput(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	var charged atomic.Int32
	f.start(f.newTarget(t, 8))

	stranger := newSeedWaveFixture(t, 4)
	require.ErrorIs(t, f.offer(stranger.share(t, 0, 8), "peer"), errSeedShareWrongValidator)

	forgeries := map[string]*types.SeedShare{
		"another height": f.share(t, 0, 8),
		"another block":  signSeedShare(t, f.privVals[1], f.valSet, seedTestChainID, 8, stranger.newTarget(t, 8).blockIDWith("x")),
		"another chain":  signSeedShare(t, f.privVals[2], f.valSet, "other", 8, f.blockID),
	}
	forgeries["another height"].Signature = f.share(t, 0, 9).Signature
	for name, share := range forgeries {
		require.NoError(t, f.offerShare(share, types.NodeID(name), 7, func() bool { charged.Add(1); return true }))
		require.Len(t, f.inbox, 1)
		input := <-f.inbox
		err := f.verify(input)
		require.ErrorIs(t, err, types.ErrSeedShareInvalidSignature, name)
		f.reportForger(input, err)
		report := <-f.peerErrs.ch
		assert.Equal(t, types.NodeID(name), report.PeerID)
		assert.EqualValues(t, 7, report.ConnID)
		assert.True(t, report.Fatal)

		// That was the one signature check this peer gets at this height.
		require.NoError(t, f.offerShare(f.share(t, 3, 8), types.NodeID(name), 7, func() bool { charged.Add(1); return true }))
		require.Empty(t, f.inbox)
	}
	require.EqualValues(t, len(forgeries), charged.Load())
	require.Empty(t, f.sent, "nothing forged is passed on")

	forgedSeed := &BlockSeedMessage{
		Seed:       &types.BlockSeed{Height: 8, Signature: f.share(t, 0, 8).Signature},
		QuorumHash: f.valSet.QuorumHash,
	}
	f.offerSeed(forgedSeed, "seed forger", 1, func() bool { return true })
	require.ErrorIs(t, f.verifyAll(), types.ErrBlockSeedInvalidSignature)
	require.Nil(t, f.seedOf(8))
	f.offerSeed(&BlockSeedMessage{Seed: forgedSeed.Seed, QuorumHash: stranger.valSet.QuorumHash}, "peer", 1,
		func() bool { return true })
	require.Empty(t, f.inbox, "a seed of another quorum is not checked")
}

func (t *seedTarget) blockIDWith(name string) types.BlockID {
	blockID := t.blockID
	blockID.Hash = crypto.Checksum([]byte(name))
	return blockID
}

// A node outside the quorum holds no key shares to check a share against, but
// the quorum's public key is enough for the seed itself.
func TestSeedWaveWithoutKeySharesTakesTheSeed(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	shares := make([]*types.SeedShare, len(f.privVals))
	for i := range shares {
		shares[i] = f.share(t, i, 8)
	}
	seed, err := types.RecoverBlockSeed(seedTestChainID, f.blockID, f.valSet, shares)
	require.NoError(t, err)

	target := f.newTarget(t, 8)
	outside := f.valSet.Copy()
	for _, val := range outside.Validators {
		val.PubKey = nil
	}
	target.quorum, target.next = outside, outside
	f.start(target)
	require.NoError(t, f.offer(shares[0], "peer"))
	require.Empty(t, f.sent)

	f.offerSeed(&BlockSeedMessage{Seed: seed, QuorumHash: f.valSet.QuorumHash}, "peer", 1, func() bool { return true })
	require.NoError(t, f.verifyAll())
	require.Equal(t, seed, f.seedOf(8))
	require.Len(t, f.announced, 1, "and passes it on")
}

func TestSeedWavePassesAShareOnAgain(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	clock := clockwork.NewFakeClock()
	f.clock = clock
	target := f.newTarget(t, 8)
	f.start(target)
	require.NoError(t, f.offer(f.share(t, 0, 8), "peer"))
	require.Len(t, f.sent, 1)

	clock.Advance(target.interval/2 - time.Millisecond)
	require.NoError(t, f.offer(f.share(t, 0, 8), "peer"))
	require.Len(t, f.sent, 1)
	clock.Advance(time.Millisecond)
	altered := f.share(t, 0, 8)
	altered.Signature = f.share(t, 1, 8).Signature
	require.NoError(t, f.offer(altered, "peer"))
	require.Len(t, f.sent, 2)
	require.Same(t, f.sent[0], f.sent[1], "what goes out is the share this node verified")

	clock.Advance(target.interval - time.Millisecond)
	require.NoError(t, f.offer(f.share(t, 0, 8), "peer"))
	require.Len(t, f.sent, 2, "the time between two doubles")
	clock.Advance(time.Millisecond)
	require.NoError(t, f.offer(f.share(t, 0, 8), "peer"))
	require.Len(t, f.sent, 3)

	// However long the seed takes, a share is due again within a bounded time.
	for range 10 {
		clock.Advance(maxSeedRelayIntervals * target.interval)
		sent := len(f.sent)
		require.NoError(t, f.offer(f.share(t, 0, 8), "peer"))
		require.Len(t, f.sent, sent+1)
	}
}

// Every peer passes on every share, so a node behind them gets many copies. A
// peer pays only for a share this node keeps.
func TestSeedWaveChargesForNewSharesOnly(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	f.follow(8, f.valSet)
	share := f.share(t, 0, 8)
	var charged int
	charge := func() bool { charged++; return true }
	for i := range 20 {
		require.NoError(t, f.offerShare(share, types.NodeID(fmt.Sprint(i)), 1, charge))
	}
	require.Equal(t, 1, charged)
	require.Equal(t, 1, f.countEarly())
	require.NoError(t, f.offerShare(f.share(t, 1, 8), "poor", 1, func() bool { return false }))
	require.Equal(t, 1, f.countEarly(), "a peer that cannot pay has nothing kept")

	f.start(f.newTarget(t, 8))
	require.NoError(t, f.verifyAll())
	for i := range 20 {
		require.NoError(t, f.offerShare(share, types.NodeID(fmt.Sprint(i)), 1, charge))
	}
	require.Equal(t, 1, charged, "nor for a copy of a counted share")
}

// flakySeedSigner fails the first signatures it is asked for.
type flakySeedSigner struct {
	types.PrivValidator
	failures atomic.Int32
	signed   atomic.Int32
}

func (s *flakySeedSigner) SignSeedShare(
	ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	blockID types.BlockID,
	share *tmproto.SeedShare,
) error {
	if s.failures.Add(-1) >= 0 {
		return errors.New("core is restarting")
	}
	s.signed.Add(1)
	return s.PrivValidator.SignSeedShare(ctx, chainID, quorumType, quorumHash, blockID, share)
}

func TestSeedWaveSignsItsOwnShare(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newSeedWaveFixture(t, 1)
	signer := &flakySeedSigner{PrivValidator: f.privVals[0]}
	signer.failures.Store(2)
	pv := privValidator{PrivValidator: signer}
	require.NoError(t, pv.init(ctx))

	f.start(f.newTarget(t, 8))
	require.Zero(t, signer.signed.Load(), "nothing is signed before the wave runs, as during replay")
	f.run(ctx, pv)
	select {
	case <-f.known():
	case <-time.After(10 * time.Second):
		t.Fatal("no seed")
	}
	require.NotNil(t, f.seedOf(8))
	require.EqualValues(t, 1, signer.signed.Load(), "a share is signed once, and only sent again")

	// A member that only the update of the block itself brought in signs too.
	val := f.valSet.Validators[0]
	revived := f.valSet.Copy()
	revived.Validators = nil
	require.NotNil(t, seedMember(val.ProTxHash, revived, f.valSet))
	otherQuorum := f.valSet.Copy()
	otherQuorum.QuorumHash = crypto.RandQuorumHash()
	require.Nil(t, seedMember(val.ProTxHash, revived, otherQuorum))
}

// All shares of a large quorum can be there before the node has stored the block.
// Checking them must not wait for, or take from, what the node may spend on
// votes: every one that is lost costs a resend interval.
func TestSeedWaveOfALargeQuorumNeedsNoResend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const members = 100
	f := newSeedWaveFixture(t, members)
	f.follow(8, f.valSet)
	for i := range members {
		require.NoError(t, f.offerShare(f.share(t, i, 8), "peer", 1, func() bool { return true }))
	}
	target := f.newTarget(t, 8)
	f.start(target)
	f.run(ctx, privValidator{})
	select {
	case <-target.done:
	case <-time.After(20 * time.Second):
		t.Fatal("no seed from the shares that came early")
	}
	require.NotNil(t, f.seedOf(8))
}

func TestSeedShareInterval(t *testing.T) {
	for propose, want := range map[time.Duration]time.Duration{
		40 * time.Millisecond: 250 * time.Millisecond,
		4 * time.Second:       500 * time.Millisecond,
		50 * time.Second:      time.Second,
	} {
		require.Equal(t, want, seedShareInterval(types.TimeoutParams{Propose: propose}), "propose timeout %v", propose)
	}
}

// State sync stores the commit of its snapshot as the latest one, not by height.
func TestSeedWaveFindsTheCommitOfASnapshot(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	blocks := store.NewBlockStore(dbm.NewMemDB())
	require.NoError(t, blocks.SaveSeenCommit(types.NewCommit(8, 0, f.blockID, nil, &types.CommitSigns{
		QuorumSigns: types.QuorumSigns{BlockSign: make([]byte, types.SignatureSize)},
		QuorumHash:  f.valSet.QuorumHash,
	})))
	target, err := newSeedTarget(blocks, seedTestChainID, 8, f.valSet, f.valSet, types.TimeoutParams{})
	require.NoError(t, err)
	require.Equal(t, f.blockID.Hash, target.blockID.Hash)
	_, err = newSeedTarget(blocks, seedTestChainID, 9, f.valSet, f.valSet, types.TimeoutParams{})
	require.Error(t, err)
}

func TestSeedWaveSignsOnlyWhatIsStored(t *testing.T) {
	f := newSeedWaveFixture(t, 4)
	blocks := &statemocks.BlockStore{}
	blocks.On("LoadSeenCommitAt", int64(8)).Return((*types.Commit)(nil))
	blocks.On("LoadBlockCommit", int64(8)).Return((*types.Commit)(nil))
	blocks.On("LoadSeenCommit").Return(types.NewCommit(7, 0, f.blockID, nil, nil))
	_, err := newSeedTarget(blocks, seedTestChainID, 8, f.valSet, f.valSet, types.TimeoutParams{})
	require.ErrorContains(t, err, "no stored commit")

	blocks = &statemocks.BlockStore{}
	blocks.On("LoadSeenCommitAt", int64(8)).Return(types.NewCommit(7, 0, f.blockID, nil, nil))
	_, err = newSeedTarget(blocks, seedTestChainID, 8, f.valSet, f.valSet, types.TimeoutParams{})
	require.ErrorContains(t, err, "no stored commit")
}
