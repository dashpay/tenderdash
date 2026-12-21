package blocksync

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	clientmocks "github.com/dashpay/tenderdash/internal/p2p/client/mocks"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/promise"
	"github.com/dashpay/tenderdash/libs/workerpool"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	"github.com/dashpay/tenderdash/types"
)

// fakeLightBlockFetcher serves, per peer, the light blocks it holds.
type fakeLightBlockFetcher struct {
	mtx      sync.Mutex
	byPeer   map[types.NodeID]map[int64]*types.LightBlock
	requests []lightBlockReq
}

type lightBlockReq struct {
	peer   types.NodeID
	height int64
}

func (f *fakeLightBlockFetcher) LightBlock(_ context.Context, height int64, peer types.NodeID) (*types.LightBlock, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.requests = append(f.requests, lightBlockReq{peer: peer, height: height})
	return f.byPeer[peer][height], nil
}

func (f *fakeLightBlockFetcher) requested(peer types.NodeID, height int64) bool {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	for _, r := range f.requests {
		if r.peer == peer && r.height == height {
			return true
		}
	}
	return false
}

func (f *fakeLightBlockFetcher) count() int {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return len(f.requests)
}

// buildAnchorTestChain returns the headers and complete block IDs of a chain
// from initialHeight to tip, each header naming the block ID below it.
func buildAnchorTestChain(t *testing.T, initialHeight, tip int64) (map[int64]*types.Header, map[int64]types.BlockID) {
	t.Helper()
	genDoc, _ := factory.RandGenesisDoc(1, factory.ConsensusParams())
	genDoc.InitialHeight = initialHeight
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	headers := map[int64]*types.Header{}
	blockIDs := map[int64]types.BlockID{}
	var lastBlockID types.BlockID
	proposer := state.Validators.Validators[0]
	for h := initialHeight; h <= tip; h++ {
		block := state.MakeBlock(h, types.Txs{types.Tx("tx")}, types.NewCommit(h-1, 0, lastBlockID, nil, nil), nil,
			proposer.ProTxHash, 0)
		block.LastBlockID = lastBlockID
		block.AppHash = make([]byte, crypto.DefaultAppHashSize)
		block.Version.App = kvstore.ProtocolVersion
		bid := block.BlockID(types.NewPartSetFromData(blockBytes(t, block), types.BlockPartSizeBytes))
		headers[h] = &block.Header
		blockIDs[h] = bid
		lastBlockID = bid
	}
	return headers, blockIDs
}

func lightBlocks(headers map[int64]*types.Header) map[int64]*types.LightBlock {
	out := make(map[int64]*types.LightBlock, len(headers))
	for h, header := range headers {
		out[h] = &types.LightBlock{SignedHeader: &types.SignedHeader{Header: header}}
	}
	return out
}

func newTestWalker(logger log.Logger, peers *InMemPeerStore, fetcher LightBlockFetcher) *anchorWalker {
	return &anchorWalker{
		logger:      logger,
		clock:       clockwork.NewRealClock(),
		peers:       peers,
		lightBlocks: fetcher,
		retry:       10 * time.Millisecond,
		passed:      func() bool { return false },
	}
}

func requireEstablished(t *testing.T, want map[int64]types.BlockID, low int64, ids []anchoredID, from, to int64) {
	t.Helper()
	require.Equal(t, from, low)
	require.Len(t, ids, int(to-from+1))
	for h := from; h <= to; h++ {
		require.True(t, want[h].Equals(ids[h-low].blockID()), "height %d", h)
	}
}

func TestAnchorWalkFromAnEmptyState(t *testing.T) {
	for _, initialHeight := range []int64{1, 5} {
		anchorHeight := initialHeight + 20
		headers, blockIDs := buildAnchorTestChain(t, initialHeight, anchorHeight)
		peers := NewInMemPeerStore(newPeerData("a", initialHeight, anchorHeight+1),
			newPeerData("b", initialHeight, anchorHeight+1))
		fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
			"a": lightBlocks(headers),
			"b": lightBlocks(headers),
		}}

		low, ids, err := newTestWalker(log.NewNopLogger(), peers, fetcher).walk(context.Background(),
			TrustAnchor{Height: anchorHeight, BlockID: blockIDs[anchorHeight]}, sm.State{InitialHeight: initialHeight})
		require.NoError(t, err)
		requireEstablished(t, blockIDs, low, ids, initialHeight, anchorHeight)
	}
}

// From an empty state the walk ends at the initial height, whose header must
// name no previous block.
func TestAnchorWalkFromAnEmptyStateRefusesAPreviousBlockAtTheInitialHeight(t *testing.T) {
	headers, blockIDs := buildAnchorTestChain(t, 1, 3)
	peers := NewInMemPeerStore(newPeerData("a", 1, 4))
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{"a": lightBlocks(headers)}}

	// Initial height 2: its header names block 1.
	_, _, err := newTestWalker(log.NewNopLogger(), peers, fetcher).walk(context.Background(),
		TrustAnchor{Height: 3, BlockID: blockIDs[3]}, sm.State{InitialHeight: 2})
	require.ErrorIs(t, err, errAnchorNotConnected)
	require.ErrorContains(t, err, "initial height 2")
}

func TestAnchorWalkFromAnAppliedHeight(t *testing.T) {
	headers, blockIDs := buildAnchorTestChain(t, 1, 6)
	peers := NewInMemPeerStore(newPeerData("a", 1, 7))
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{"a": lightBlocks(headers)}}
	walker := newTestWalker(log.NewNopLogger(), peers, fetcher)
	anchor := TrustAnchor{Height: 5, BlockID: blockIDs[5]}
	state := sm.State{InitialHeight: 1, LastBlockHeight: 2, LastBlockID: blockIDs[2]}

	low, ids, err := walker.walk(context.Background(), anchor, state)
	require.NoError(t, err)
	requireEstablished(t, blockIDs, low, ids, 3, 5)
	require.False(t, fetcher.requested("a", 2), "the walk ends at the last applied height")

	// The header above the last applied block must name its complete block ID,
	// part-set header included.
	other := blockIDs[2].Copy()
	other.PartSetHeader.Total++
	state.LastBlockID = other
	_, _, err = walker.walk(context.Background(), anchor, state)
	require.ErrorIs(t, err, errAnchorNotConnected)
}

// A state ID mismatch from every available provider leaves the walk pending.
func TestAnchorWalkRetriesWhenStateIDIsUnavailable(t *testing.T) {
	headers, blockIDs := buildAnchorTestChain(t, 1, 1)
	peers := NewInMemPeerStore(newPeerData("a", 1, 2), newPeerData("b", 1, 2))
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"a": lightBlocks(headers),
		"b": lightBlocks(headers),
	}}
	anchor := TrustAnchor{Height: 1, BlockID: blockIDs[1].Copy()}
	anchor.BlockID.StateID[0] ^= 0xff
	walker := newTestWalker(log.NewNopLogger(), peers, fetcher)
	walker.passed = func() bool { return fetcher.count() >= 3 }

	_, ids, err := walker.walk(context.Background(), anchor, sm.State{InitialHeight: 1})
	require.ErrorIs(t, err, errAnchorPassed)
	require.Empty(t, ids)
	require.True(t, fetcher.requested("a", 1))
	require.True(t, fetcher.requested("b", 1))
}

// A peer whose latest block is at the requested height is not asked for it; a
// peer that serves another header, or none, is passed over for another.
func TestAnchorWalkAsksAnotherPeer(t *testing.T) {
	headers, blockIDs := buildAnchorTestChain(t, 1, 4)
	forged, _ := buildAnchorTestChain(t, 1, 4)
	forged[4].AppHash = bytes.Repeat([]byte{0xaa}, crypto.DefaultAppHashSize)
	peers := NewInMemPeerStore(
		newPeerData("at anchor", 1, 4),
		newPeerData("forging", 1, 5),
		newPeerData("missing", 1, 5),
		newPeerData("good", 1, 5),
	)
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"at anchor": lightBlocks(headers),
		"forging":   lightBlocks(forged),
		"good":      lightBlocks(headers),
	}}

	low, ids, err := newTestWalker(log.NewNopLogger(), peers, fetcher).walk(context.Background(),
		TrustAnchor{Height: 4, BlockID: blockIDs[4]}, sm.State{InitialHeight: 1})
	require.NoError(t, err)
	requireEstablished(t, blockIDs, low, ids, 1, 4)
	require.False(t, fetcher.requested("at anchor", 4))
	require.True(t, fetcher.requested("forging", 4))
	require.True(t, fetcher.requested("good", 4))
}

// While no peer serves the anchor's header the walk reports it and asks again;
// it ends once block sync passes the anchor's height.
func TestAnchorWalkKeepsAskingWhileNoPeerServesTheAnchor(t *testing.T) {
	headers, blockIDs := buildAnchorTestChain(t, 1, 3)
	peers := NewInMemPeerStore(newPeerData("a", 1, 4))
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{"a": lightBlocks(headers)}}
	anchor := TrustAnchor{Height: 3, BlockID: blockIDs[3].Copy()}
	anchor.BlockID.Hash[0] ^= 0xff
	var logs bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelError, &logs)
	require.NoError(t, err)
	walker := newTestWalker(logger, peers, fetcher)
	walker.passed = func() bool { return fetcher.count() >= 3 }

	_, _, err = walker.walk(context.Background(), anchor, sm.State{InitialHeight: 1})
	require.ErrorIs(t, err, errAnchorPassed)
	require.Contains(t, logs.String(), "with a different hash or state ID")
}

// An anchor height above every peer's latest block, such as a mistyped one,
// allocates nothing and is reported as such while the walk keeps asking.
func TestAnchorWalkAboveEveryPeerIsReportedWithoutAllocating(t *testing.T) {
	_, blockIDs := buildAnchorTestChain(t, 1, 1)
	peers := NewInMemPeerStore(newPeerData("a", 1, 10))
	fetcher := &fakeLightBlockFetcher{}
	var logs bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelError, &logs)
	require.NoError(t, err)
	walker := newTestWalker(logger, peers, fetcher)
	rounds := 0
	walker.passed = func() bool {
		rounds++
		return rounds > 3
	}

	_, _, err = walker.walk(context.Background(), TrustAnchor{Height: 1 << 50, BlockID: blockIDs[1]}, sm.State{InitialHeight: 1})
	require.ErrorIs(t, err, errAnchorPassed)
	require.Zero(t, fetcher.count())
	require.Contains(t, logs.String(), "no peer has reached the witness trust anchor height")
	require.Contains(t, logs.String(), "witness-trust-anchor")
}

func TestHeldAnchorMismatch(t *testing.T) {
	ctx := context.Background()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	bs := store.NewBlockStore(dbm.NewMemDB())
	blockIDs := map[int64]types.BlockID{}
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for h := int64(1); h <= 3; h++ {
		proposer := state.GetProposerFromState(h, 0)
		block := state.MakeBlock(h, types.Txs{types.Tx("tx")}, lastCommit, nil, proposer.ProTxHash, 0)
		block.AppHash = make([]byte, crypto.DefaultAppHashSize)
		block.ResultsHash, err = abci.TxResultsHash(factory.ExecTxResults(block.Txs))
		require.NoError(t, err)
		block.Version.App = kvstore.ProtocolVersion
		parts := types.NewPartSetFromData(blockBytes(t, block), types.BlockPartSizeBytes)
		bid, commit := commitBlock(ctx, t, state, privVals[0], block, parts)
		bs.SaveBlock(block, parts, commit)
		blockIDs[h] = bid
		state.LastBlockHeight = h
		state.LastBlockID = bid
		lastCommit = commit
	}
	otherPartSet := func(id types.BlockID) types.BlockID {
		id = id.Copy()
		id.PartSetHeader.Total++
		return id
	}
	noLastBlockID := state
	noLastBlockID.LastBlockID = types.BlockID{}

	testCases := []struct {
		name     string
		state    sm.State
		store    sm.BlockStore
		anchor   TrustAnchor
		mismatch bool
	}{
		{"at the last height, equal", state, bs, TrustAnchor{3, blockIDs[3]}, false},
		{"at the last height, another part-set header", state, bs, TrustAnchor{3, otherPartSet(blockIDs[3])}, true},
		{"below the last height, equal", state, bs, TrustAnchor{1, blockIDs[1]}, false},
		{"below the last height, another part-set header", state, bs, TrustAnchor{1, otherPartSet(blockIDs[1])}, true},
		{"below the last height, block not held", state, store.NewBlockStore(dbm.NewMemDB()),
			TrustAnchor{1, otherPartSet(blockIDs[1])}, false},
		{"at the last height, no last block ID", noLastBlockID, bs, TrustAnchor{3, otherPartSet(blockIDs[3])}, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := heldAnchorMismatch(tc.state, tc.store, tc.anchor)
			if tc.mismatch {
				require.ErrorContains(t, err, "witness trust anchor at height")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// anchoredWitnessChain is an applier at genesis with witnesses allowed and two
// different committed blocks at height 1.
type anchoredWitnessChain struct {
	applier *blockApplier
	app     *processProposalRecorder
	block   witnessBlock
	other   witnessBlock
}

func newAnchoredWitnessChain(ctx context.Context, t *testing.T) anchoredWitnessChain {
	t.Helper()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	app := &processProposalRecorder{}
	applier, _ := newRealApplier(ctx, t, genDoc, app, enableWitnesses())
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	return anchoredWitnessChain{
		applier: applier,
		app:     app,
		block:   makeWitnessBlock(ctx, t, applier.State(), privVals[0], 1, lastCommit, []byte("witness")),
		other:   makeWitnessBlock(ctx, t, applier.State(), privVals[0], 1, lastCommit, []byte("other")),
	}
}

func (wb witnessBlock) blockID() types.BlockID {
	return wb.block.BlockID(types.NewPartSetFromData(wb.served, types.BlockPartSizeBytes))
}

// anchorAt establishes id as the anchor at height 1, as a connected walk does.
func (c anchoredWitnessChain) anchorAt(t *testing.T, id types.BlockID) *anchorChain {
	t.Helper()
	anchor := &anchorChain{anchor: TrustAnchor{Height: 1, BlockID: id}}
	c.applier.setAnchor(anchor)
	require.NoError(t, c.applier.establishAnchor(anchor, 1, []anchoredID{packBlockID(id)}))
	return anchor
}

// The anchor block is processed with its witnesses omitted and saved with the
// status omitted, so the validated and witness bases lie above it; sidecar
// pruning has nothing to delete there.
func TestApplyOmitsTheWitnessesOfAnAnchoredBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	c.anchorAt(t, c.block.blockID())

	require.NoError(t, c.applier.ApplyBytes(ctx, c.block.served, c.block.commit, nil))

	bs := c.applier.store.(*store.BlockStore)
	require.Equal(t, int64(1), bs.Height())
	require.Equal(t, types.WitnessStatusOmitted, bs.LoadWitnessStatus(1))
	require.Nil(t, bs.LoadWitnessData(1))
	require.Len(t, c.app.requests, 1)
	require.True(t, c.app.requests[0].WitnessesOmitted)
	require.Empty(t, c.app.requests[0].Witnesses)
	require.NotNil(t, c.app.requests[0].WitnessPartSetHeader)
	base, ok := bs.ValidatedBase()
	require.True(t, ok)
	require.Equal(t, int64(2), base)
	base, ok = bs.WitnessBase()
	require.True(t, ok)
	require.Equal(t, int64(2), base)
	pruned, err := bs.PruneSidecars(2)
	require.NoError(t, err)
	require.Zero(t, pruned)
	require.Equal(t, types.WitnessStatusOmitted, bs.LoadWitnessStatus(1))
}

// Test vector: without an anchor nothing is omitted; the block waits for its
// sidecar.
func TestApplyWithoutAnAnchorOmitsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)

	require.ErrorIs(t, c.applier.ApplyBytes(ctx, c.block.served, c.block.commit, nil), errSidecarNeeded)
	require.Empty(t, c.app.requests)
}

// Another committed block at an anchored height is refused before it is
// processed.
func TestApplyRefusesABlockOtherThanTheAnchoredOne(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	c.anchorAt(t, c.block.blockID())

	err := c.applier.ApplyBytes(ctx, c.other.served, c.other.commit, c.other.sidecar)
	require.ErrorIs(t, err, errNotAnchoredBlock)
	require.Zero(t, c.applier.store.Height())
	require.Empty(t, c.app.requests)
}

func TestApplyChecksCommittedPartsBeforeOmittingWitnesses(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	committed := c.block.commit.BlockID
	anchor := c.anchorAt(t, committed)

	// The extra field changes the parts but leaves the decoded header intact.
	served := withUnknownField(t, c.block.block)
	block, err := decodeBlockAt(served, true)
	require.NoError(t, err)
	id := block.BlockID(types.NewPartSetFromData(served, types.BlockPartSizeBytes))
	require.Equal(t, committed.Hash, id.Hash)
	require.Equal(t, committed.StateID, id.StateID)
	require.NotEqual(t, committed.PartSetHeader, id.PartSetHeader)

	err = c.applier.ApplyBytes(ctx, served, c.block.commit, nil)
	require.ErrorContains(t, err, "invalid commit -- wrong block ID")
	require.Zero(t, c.applier.store.Height())
	require.Equal(t, types.WitnessStatusNone, c.applier.store.(*store.BlockStore).LoadWitnessStatus(1))
	require.Empty(t, c.app.requests)
	require.True(t, anchor.covers(1))

	require.NoError(t, c.applier.ApplyBytes(ctx, c.block.served, c.block.commit, nil))
	require.Len(t, c.app.requests, 1)
	require.True(t, c.app.requests[0].WitnessesOmitted)
}

// Test vector: an anchor whose hash matches the served block and whose
// part-set header does not omits nothing for the anchor block itself: the
// anchor is rejected and that block is processed with its witnesses.
func TestApplyAnchorWithTheBlockHashAndAnotherPartSetHeaderOmitsNothingForTheAnchorBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	id := c.block.blockID().Copy()
	id.PartSetHeader.Total++
	anchor := c.anchorAt(t, id)

	require.ErrorIs(t, c.applier.ApplyBytes(ctx, c.block.served, c.block.commit, nil), errSidecarNeeded)
	require.Empty(t, c.app.requests)
	require.False(t, anchor.covers(1))
	require.False(t, anchor.holdsHandover(1))

	require.NoError(t, c.applier.ApplyBytes(ctx, c.block.served, c.block.commit, c.block.sidecar))
	require.Equal(t, types.WitnessStatusValidated, c.applier.store.(*store.BlockStore).LoadWitnessStatus(1))
	require.False(t, c.app.requests[0].WitnessesOmitted)
}

// A walk that connects lets the block waiting for its sidecar apply with its
// witnesses omitted, and its sidecar is no longer requested.
func TestConnectedAnchorAppliesTheBlockWaitingForItsSidecar(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"header peer": {1: {SignedHeader: &types.SignedHeader{Header: &c.block.block.Header}}},
	}}
	resultCh := make(chan workerpool.Result, 1)
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), c.applier,
		WithWorkerPool(workerpool.New(1, workerpool.WithResultCh(resultCh))),
		WithTrustAnchor(TrustAnchor{Height: 1, BlockID: c.block.blockID()}, fetcher))
	pool.setWitnessParams(c.applier.State().ConsensusParams)
	pool.AddPeer(newPeerData("header peer", 1, 2))
	resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: c.block.served, Commit: c.block.commit.ToProto()},
		"block peer")
	require.NoError(t, err)
	require.NoError(t, pool.addBlock(*resp))
	require.NoError(t, pool.applyPending(ctx, ctx))
	require.Equal(t, []int64{1}, pool.witnessHeights(), "the block waits for its sidecar")

	pool.workerPool.Run(ctx)
	defer pool.workerPool.Stop(context.Background())
	pool.connectAnchor(ctx, c.applier.State())
	require.True(t, pool.anchor.covers(1))
	require.Empty(t, pool.witnessHeights())
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	height, _ := pool.GetStatus()
	require.Equal(t, int64(2), height)
	require.Equal(t, types.WitnessStatusOmitted, c.applier.store.(*store.BlockStore).LoadWitnessStatus(1))
}

// Test vector: an anchor that cannot be connected is rejected; nothing is
// omitted and it no longer holds block sync.
func TestUnconnectedAnchorOmitsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	// The authenticated header at the initial height names a previous block.
	headers, blockIDs := buildAnchorTestChain(t, 1, 2)
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"header peer": lightBlocks(headers),
	}}
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), c.applier,
		WithTrustAnchor(TrustAnchor{Height: 2, BlockID: blockIDs[2]}, fetcher))
	pool.AddPeer(newPeerData("header peer", 1, 3))

	state := c.applier.State()
	state.InitialHeight = 2
	pool.connectAnchor(ctx, state)

	require.False(t, pool.anchor.covers(1))
	require.False(t, pool.anchor.holdsHandover(1))
	require.ErrorIs(t, c.applier.ApplyBytes(ctx, c.block.served, c.block.commit, nil), errSidecarNeeded)
}

// A peer that serves another block for an anchored height is faulty.
func TestPeerServingAnotherBlockForAnAnchoredHeightIsFaulty(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newAnchoredWitnessChain(ctx, t)
	c.anchorAt(t, c.block.blockID())
	blockClient := clientmocks.NewBlockClient(t)
	pool, resultCh := newWitnessPool(t, blockClient, c.applier, log.NewNopLogger(), newPeerData("bad", 1, 10))
	resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: c.other.served, Commit: c.other.commit.ToProto()},
		"bad")
	require.NoError(t, err)
	require.NoError(t, pool.addBlock(*resp))
	blockClient.On("Send", mock.Anything, mock.MatchedBy(func(peerErr p2p.PeerError) bool {
		return peerErr.NodeID == "bad" && errors.Is(peerErr.Err, errNotAnchoredBlock)
	})).Once().Return(nil)

	resultCh <- workerpool.Result{Value: applyWake{}}
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	require.Zero(t, c.applier.store.Height())
	require.NotContains(t, pool.pendingToApply, int64(1))
	_, found := pool.peerStore.Get("bad")
	require.False(t, found)
}

// holdObservingLogger reports the Info line that block sync logs when it holds
// the handover below the anchor height.
type holdObservingLogger struct {
	log.Logger
	held chan struct{}
}

func (l *holdObservingLogger) Info(msg string, _ ...interface{}) {
	if strings.Contains(msg, "below the witness trust anchor height") {
		select {
		case l.held <- struct{}{}:
		default:
		}
	}
}

// Block sync does not hand over to consensus below the anchor's height, unless
// the anchor was rejected.
func TestWaitForSyncHoldsBelowTheAnchorHeight(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		clock := clockwork.NewFakeClock()
		logger := &holdObservingLogger{Logger: log.NewNopLogger(), held: make(chan struct{}, 1)}
		pool := NewSynchronizer(5, nil, newBlockApplier(nil, nil), WithClock(clock), WithLogger(logger),
			WithTrustAnchor(TrustAnchor{Height: 10}, nil))
		pool.lastAdvance = clock.Now()
		pool.lastBlockTime = clock.Now()
		// Caught up: without the anchor, block sync hands over on the first tick.
		pool.AddPeer(newPeerData("peer", 1, 4))
		if rejected {
			pool.anchor.reject()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		done := make(chan bool, 1)
		go func() {
			caughtUp, _ := pool.WaitForSync(ctx)
			done <- caughtUp
		}()
		require.NoError(t, clock.BlockUntilContext(ctx, 1))
		clock.Advance(switchToConsensusIntervalSeconds * time.Second)
		if rejected {
			select {
			case caughtUp := <-done:
				require.True(t, caughtUp)
			case <-ctx.Done():
				t.Fatal("a rejected anchor held block sync")
			}
		} else {
			select {
			case <-logger.held:
			case <-ctx.Done():
				t.Fatal("block sync did not hold the handover below the anchor height")
			}
			select {
			case <-done:
				t.Fatal("handed over below the anchor height")
			default:
			}
		}
		cancel()
		if !rejected {
			<-done
		}
	}
}

func TestAnchorChainHoldsHandoverUpToTheAnchorHeight(t *testing.T) {
	anchor := &anchorChain{anchor: TrustAnchor{Height: 10}}
	require.True(t, anchor.holdsHandover(10), "the anchor block is not applied yet")
	require.False(t, anchor.holdsHandover(11))
	anchor.reject()
	require.False(t, anchor.holdsHandover(10))
	require.False(t, (*anchorChain)(nil).holdsHandover(10))
}

// establishAnchor checks the walk's result against a block applied while it
// ran.
func TestEstablishAnchorChecksTheBlockAppliedMeanwhile(t *testing.T) {
	_, blockIDs := buildAnchorTestChain(t, 1, 5)
	ids := make([]anchoredID, 0, 5)
	for h := int64(1); h <= 5; h++ {
		ids = append(ids, packBlockID(blockIDs[h]))
	}
	other := blockIDs[2].Copy()
	other.PartSetHeader.Total++
	testCases := []struct {
		name    string
		state   sm.State
		wantErr error
	}{
		{"nothing applied meanwhile", sm.State{InitialHeight: 1}, nil},
		{"the established block applied meanwhile", sm.State{LastBlockHeight: 2, LastBlockID: blockIDs[2]}, nil},
		{"another block applied meanwhile", sm.State{LastBlockHeight: 2, LastBlockID: other}, errAnchorNotConnected},
		{"the anchor applied meanwhile", sm.State{LastBlockHeight: 5, LastBlockID: blockIDs[5]}, errAnchorPassed},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			anchor := &anchorChain{anchor: TrustAnchor{Height: 5, BlockID: blockIDs[5]}}
			applier := newBlockApplier(nil, nil, applierWithState(tc.state))

			err := applier.establishAnchor(anchor, 1, ids)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.False(t, anchor.covers(5))
				return
			}
			require.NoError(t, err)
			require.True(t, anchor.covers(5))
		})
	}
}

// A block whose witnesses the anchor omits does not count as waiting for a
// sidecar.
func TestStallSnapshotDoesNotAwaitAnOmittedSidecar(t *testing.T) {
	_, blockIDs := buildAnchorTestChain(t, 1, 1)
	pool := NewSynchronizer(1, nil, newBlockApplier(nil, nil),
		WithTrustAnchor(TrustAnchor{Height: 1, BlockID: blockIDs[1]}, nil))
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	require.True(t, pool.stallSnapshot().awaitingSidecar)

	pool.anchor.establish(1, []anchoredID{packBlockID(blockIDs[1])})
	require.False(t, pool.stallSnapshot().awaitingSidecar)
}

// A response for another height is not taken for a header with another hash.
func TestAnchorWalkRefusesAResponseForAnotherHeight(t *testing.T) {
	headers, blockIDs := buildAnchorTestChain(t, 1, 2)
	peers := NewInMemPeerStore(newPeerData("a", 1, 3))
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"a": {2: {SignedHeader: &types.SignedHeader{Header: headers[1]}}},
	}}
	var logs bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelError, &logs)
	require.NoError(t, err)
	walker := newTestWalker(logger, peers, fetcher)
	walker.passed = func() bool { return fetcher.count() >= 2 }

	_, _, err = walker.walk(context.Background(), TrustAnchor{Height: 2, BlockID: blockIDs[2]}, sm.State{InitialHeight: 1})
	require.ErrorIs(t, err, errAnchorPassed)
	require.Contains(t, logs.String(), "no peer serves a header below the witness trust anchor")
	require.NotContains(t, logs.String(), "with a different hash or state ID")
}

// anchoredRange is a chain of committed witness blocks from height 1 and an
// applier at genesis of the same chain.
type anchoredRange struct {
	applier     *blockApplier
	app         *processProposalRecorder
	blocks      []witnessBlock
	lightBlocks map[int64]*types.LightBlock
}

func newAnchoredRange(ctx context.Context, t *testing.T, tip int64) anchoredRange {
	t.Helper()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	builder, _ := newRealApplier(ctx, t, genDoc, &processProposalRecorder{}, enableWitnesses())
	r := anchoredRange{app: &processProposalRecorder{}, lightBlocks: map[int64]*types.LightBlock{}}
	r.applier, _ = newRealApplier(ctx, t, genDoc, r.app, enableWitnesses())
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for h := int64(1); h <= tip; h++ {
		wb := makeWitnessBlock(ctx, t, builder.State(), privVals[0], h, lastCommit, []byte{byte(h)})
		require.NoError(t, builder.ApplyBytes(ctx, wb.served, wb.commit, wb.sidecar))
		r.blocks = append(r.blocks, wb)
		r.lightBlocks[h] = &types.LightBlock{SignedHeader: &types.SignedHeader{Header: &wb.block.Header}}
		lastCommit = wb.commit
	}
	return r
}

// syncFrom returns a running synchronizer over r's applier with anchor, its
// headers served by a peer above it, and every block of r held to apply.
func (r anchoredRange) syncFrom(ctx context.Context, t *testing.T, anchor TrustAnchor) *Synchronizer {
	t.Helper()
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), r.applier,
		WithWorkerPool(workerpool.New(1, workerpool.WithResultCh(make(chan workerpool.Result, 1)))),
		WithTrustAnchor(anchor,
			&fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{"header peer": r.lightBlocks}}))
	pool.setWitnessParams(r.applier.State().ConsensusParams)
	pool.AddPeer(newPeerData("header peer", 1, int64(len(r.blocks))+1))
	for _, wb := range r.blocks {
		resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: wb.served, Commit: wb.commit.ToProto()},
			"block peer")
		require.NoError(t, err)
		require.NoError(t, pool.addBlock(*resp))
	}
	pool.workerPool.Run(ctx)
	t.Cleanup(func() { pool.workerPool.Stop(context.Background()) })
	return pool
}

// Every block of an anchored range is applied through the synchronizer with its
// witnesses omitted, and none of their sidecars is requested.
func TestSynchronizerAppliesAnAnchoredRangeWithWitnessesOmitted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const anchorHeight = 3
	r := newAnchoredRange(ctx, t, anchorHeight)
	pool := r.syncFrom(ctx, t, TrustAnchor{Height: anchorHeight, BlockID: r.blocks[anchorHeight-1].blockID()})

	pool.connectAnchor(ctx, r.applier.State())
	require.Empty(t, pool.witnessHeights())
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	height, _ := pool.GetStatus()
	require.Equal(t, int64(anchorHeight+1), height)
	bs := r.applier.store.(*store.BlockStore)
	require.Len(t, r.app.requests, anchorHeight)
	for h := int64(1); h <= anchorHeight; h++ {
		require.Equal(t, types.WitnessStatusOmitted, bs.LoadWitnessStatus(h), "height %d", h)
		require.True(t, r.app.requests[h-1].WitnessesOmitted, "height %d", h)
	}
}

// An anchor with the hash of the committed block at its height and another
// part-set header: the blocks below it, proven by the hash chain, are applied
// with their witnesses omitted; at the anchor height the anchor is rejected with
// an error naming the setting, the anchor block's sidecar is requested and the
// block is validated with it, and the handover is no longer held.
func TestSynchronizerRejectsAnAnchorWithAnotherPartSetHeaderAtItsHeight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const anchorHeight = 4
	r := newAnchoredRange(ctx, t, anchorHeight)
	var logs bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelError, &logs)
	require.NoError(t, err)
	r.applier.logger = logger
	anchorID := r.blocks[anchorHeight-1].blockID().Copy()
	anchorID.PartSetHeader.Total++
	pool := r.syncFrom(ctx, t, TrustAnchor{Height: anchorHeight, BlockID: anchorID})

	pool.connectAnchor(ctx, r.applier.State())
	require.True(t, pool.anchor.covers(anchorHeight), "the walk checks hashes and state IDs only")
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	bs := r.applier.store.(*store.BlockStore)
	require.Equal(t, int64(anchorHeight-1), bs.Height())
	for h := int64(1); h < anchorHeight; h++ {
		require.Equal(t, types.WitnessStatusOmitted, bs.LoadWitnessStatus(h), "height %d", h)
	}
	require.Contains(t, logs.String(), "witness trust anchor names the committed block with another part-set header")
	require.Contains(t, logs.String(), "witness-trust-anchor")
	require.False(t, pool.anchor.covers(anchorHeight))
	require.False(t, pool.anchor.holdsHandover(anchorHeight))
	idsLen, idsCap, rejected, _ := pool.anchor.snapshotState()
	require.Zero(t, idsLen)
	require.Zero(t, idsCap)
	require.True(t, rejected)
	require.Equal(t, []int64{anchorHeight}, pool.witnessHeights(), "the anchor block's sidecar is requested")

	wb := r.blocks[anchorHeight-1]
	reqID, _ := pool.reserveWitnessRequest(anchorHeight, "witness peer", nil)
	require.True(t, pool.addWitness(WitnessResponse{
		PeerID:    "witness peer",
		Height:    anchorHeight,
		Witness:   wb.sidecar,
		requestID: reqID,
	}))
	require.NoError(t, pool.applyPending(ctx, ctx))
	require.Equal(t, int64(anchorHeight), bs.Height())
	require.Equal(t, types.WitnessStatusValidated, bs.LoadWitnessStatus(anchorHeight))
	require.False(t, r.app.requests[len(r.app.requests)-1].WitnessesOmitted)
}

type syncBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.String()
}

// applyRangeWithWitnesses applies every block of r through pool with its
// normal witness sidecar, advancing the synchronizer past the anchor height.
func (r anchoredRange) applyAllWithWitnesses(ctx context.Context, t *testing.T, pool *Synchronizer) {
	t.Helper()
	for _, wb := range r.blocks {
		resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: wb.served, Commit: wb.commit.ToProto()},
			"block peer")
		require.NoError(t, err)
		require.NoError(t, pool.addBlock(*resp))
		reqID, _ := pool.reserveWitnessRequest(wb.block.Height, "witness peer", nil)
		require.True(t, pool.addWitness(WitnessResponse{
			PeerID:    "witness peer",
			Height:    wb.block.Height,
			Witness:   wb.sidecar,
			requestID: reqID,
		}))
	}
	require.NoError(t, pool.applyPending(ctx, ctx))
	require.Equal(t, int64(len(r.blocks)), r.applier.State().LastBlockHeight)
	height, _ := pool.GetStatus()
	require.Equal(t, int64(len(r.blocks))+1, height)
}

// newMismatchedAnchorSync builds a synchronizer over an anchoredRange with a
// mismatched anchor ID and a peer advertising its tip at anchorHeight.
func newMismatchedAnchorSync(
	ctx context.Context,
	t *testing.T,
	anchorHeight int64,
	mutate func(*types.BlockID),
) (anchoredRange, *Synchronizer, *clockwork.FakeClock, *syncBuffer) {
	t.Helper()
	r := newAnchoredRange(ctx, t, anchorHeight)
	badID := r.blocks[anchorHeight-1].blockID().Copy()
	mutate(&badID)
	clock := clockwork.NewFakeClock()
	logs := &syncBuffer{}
	logger, err := log.NewLogger(log.LogLevelError, logs)
	require.NoError(t, err)
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), r.applier,
		WithClock(clock),
		WithLogger(logger),
		WithTrustAnchor(TrustAnchor{Height: anchorHeight, BlockID: badID}, &fakeLightBlockFetcher{}))
	pool.lastAdvance = clock.Now()
	pool.lastBlockTime = clock.Now()
	pool.setWitnessParams(r.applier.State().ConsensusParams)
	// Peer advertises its tip at the anchor height, so the walker cannot fetch
	// the anchor light block and enters its retry wait.
	pool.AddPeer(newPeerData("peer", 1, anchorHeight))
	return r, pool, clock, logs
}

// When block sync reaches a mismatched anchor with normal witnesses while the
// walker is parked in its retry wait, normal handover compares the locally held
// block before sync is canceled and logs the mismatch once.
func TestWaitForSyncReportsHeldAnchorMismatchOnHandoverWhileWalkerWaits(t *testing.T) {
	const anchorHeight = 3
	const mismatchMsg = "witness trust anchor differs from the block this node holds at its height"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, pool, clock, logs := newMismatchedAnchorSync(ctx, t, anchorHeight, func(id *types.BlockID) {
		id.Hash[0] ^= 0xff
	})

	walkCtx, cancelWalk := context.WithCancel(ctx)
	walkDone := make(chan struct{})
	go func() {
		defer close(walkDone)
		pool.connectAnchor(walkCtx, r.applier.State())
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 1))

	r.applyAllWithWitnesses(ctx, t, pool)

	handoverDone := make(chan bool, 1)
	go func() {
		caughtUp, _ := pool.WaitForSync(ctx)
		handoverDone <- caughtUp
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 2))

	clock.Advance(switchToConsensusIntervalSeconds * time.Second)
	select {
	case caughtUp := <-handoverDone:
		require.True(t, caughtUp)
	case <-ctx.Done():
		t.Fatal("timed out waiting for handover")
	}

	// Cancel the walker after WaitForSync returns, as poolRoutine does via Stop.
	cancelWalk()
	<-walkDone

	require.Equal(t, 1, strings.Count(logs.String(), mismatchMsg))
	require.Contains(t, logs.String(), "witness-trust-anchor")
}

// Normal shutdown (context cancellation) does not trigger the handover anchor
// mismatch diagnostic while the walker is waiting to retry.
func TestWaitForSyncShutdownDoesNotEmitHandoverAnchorMismatch(t *testing.T) {
	const anchorHeight = 3
	const mismatchMsg = "witness trust anchor differs from the block this node holds at its height"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, pool, clock, logs := newMismatchedAnchorSync(ctx, t, anchorHeight, func(id *types.BlockID) {
		id.Hash[0] ^= 0xff
	})

	syncCtx, cancelSync := context.WithCancel(ctx)
	walkDone := make(chan struct{})
	go func() {
		defer close(walkDone)
		pool.connectAnchor(syncCtx, r.applier.State())
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 1))

	r.applyAllWithWitnesses(ctx, t, pool)

	handoverDone := make(chan struct{})
	go func() {
		defer close(handoverDone)
		pool.WaitForSync(syncCtx)
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 2))

	cancelSync()
	<-handoverDone
	<-walkDone

	require.Zero(t, strings.Count(logs.String(), mismatchMsg))
}

// The held-anchor mismatch diagnostic is emitted once across startup, walker
// completion, and handover, and is not emitted after the anchor was rejected.
func TestHeldAnchorMismatchDiagnosticEmittedOnce(t *testing.T) {
	const anchorHeight = 3
	const mismatchMsg = "witness trust anchor differs from the block this node holds at its height"

	cases := []struct {
		name      string
		mutate    func(*types.BlockID)
		before    func(context.Context, *Synchronizer, sm.State)
		wantCount int
	}{
		{
			name:   "startup check followed by handover",
			mutate: func(id *types.BlockID) { id.Hash[0] ^= 0xff },
			before: func(ctx context.Context, pool *Synchronizer, state sm.State) {
				pool.startAnchor(ctx, state)
			},
			wantCount: 1,
		},
		{
			name:   "walker errAnchorPassed followed by handover",
			mutate: func(id *types.BlockID) { id.Hash[0] ^= 0xff },
			before: func(ctx context.Context, pool *Synchronizer, state sm.State) {
				pool.connectAnchor(ctx, state)
			},
			wantCount: 1,
		},
		{
			name:   "rejected anchor does not emit held mismatch on handover",
			mutate: func(id *types.BlockID) { id.PartSetHeader.Total++ },
			before: func(_ context.Context, pool *Synchronizer, _ sm.State) {
				pool.anchor.reject()
			},
			wantCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r, pool, clock, logs := newMismatchedAnchorSync(ctx, t, anchorHeight, tc.mutate)
			r.applyAllWithWitnesses(ctx, t, pool)

			tc.before(ctx, pool, r.applier.State())

			done := make(chan bool, 1)
			go func() {
				caughtUp, _ := pool.WaitForSync(ctx)
				done <- caughtUp
			}()
			require.NoError(t, clock.BlockUntilContext(ctx, 1))
			clock.Advance(switchToConsensusIntervalSeconds * time.Second)
			select {
			case caughtUp := <-done:
				require.True(t, caughtUp)
			case <-ctx.Done():
				t.Fatal("timed out waiting for handover")
			}

			require.Equal(t, tc.wantCount, strings.Count(logs.String(), mismatchMsg))
		})
	}
}

func (c *anchorChain) snapshotState() (idsLen, idsCap int, rejected, heldChecked bool) {
	c.mtx.RLock()
	defer c.mtx.RUnlock()
	return len(c.ids), cap(c.ids), c.rejected, c.heldChecked
}

// Applying through the anchor height and handing over releases the established
// anchor-ID backing array without marking the anchor rejected, while subsequent
// blocks above the anchor validate witnesses normally.
func TestSynchronizerReleasesAnchorIDsAfterSyncAndHandover(t *testing.T) {
	const anchorHeight = 3
	const tipHeight = 5

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	r := newAnchoredRange(ctx, t, tipHeight)
	clock := clockwork.NewFakeClock()
	logs := &syncBuffer{}
	logger, err := log.NewLogger(log.LogLevelError, logs)
	require.NoError(t, err)

	releaseBlocks := make(chan struct{})
	releaseWitnesses := make(chan struct{})
	anchor := TrustAnchor{Height: anchorHeight, BlockID: r.blocks[anchorHeight-1].blockID()}
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"header peer": r.lightBlocks,
	}}
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("GetBlock", mock.Anything, mock.Anything, mock.Anything).
		Maybe().Return(func(reqCtx context.Context, height int64, _ types.NodeID) *promise.Promise[*bcproto.BlockResponse] {
		return promise.New(func(resolve func(*bcproto.BlockResponse), reject func(error)) {
			select {
			case <-releaseBlocks:
			case <-reqCtx.Done():
				reject(reqCtx.Err())
				return
			}
			if height < 1 || height > tipHeight {
				reject(&client.ErrBlockNotFound{Height: height})
				return
			}
			wb := r.blocks[height-1]
			resolve(&bcproto.BlockResponse{Block: wb.served, Commit: wb.commit.ToProto()})
		})
	}, nil)
	blockClient.On("GetWitness", mock.Anything, mock.Anything, mock.Anything).
		Maybe().Return(func(reqCtx context.Context, height int64, _ types.NodeID) *promise.Promise[*bcproto.WitnessResponse] {
		return promise.New(func(resolve func(*bcproto.WitnessResponse), reject func(error)) {
			select {
			case <-releaseWitnesses:
			case <-reqCtx.Done():
				reject(reqCtx.Err())
				return
			}
			if height < 1 || height > tipHeight {
				reject(&client.ErrWitnessNotFound{Height: height})
				return
			}
			wb := r.blocks[height-1]
			resolve(&bcproto.WitnessResponse{Height: height, Witness: wb.sidecar})
		})
	}, nil)

	pool := NewSynchronizer(1, blockClient, r.applier,
		WithClock(clock),
		WithLogger(logger),
		WithWorkerPool(workerpool.New(4)),
		WithTrustAnchor(anchor, fetcher))
	pool.AddPeer(peerWithWitnessBase("header peer", 1, tipHeight+1, 1))

	require.NoError(t, pool.Start(ctx))
	defer func() {
		pool.Stop()
		pool.Wait()
	}()

	// Wait until the background anchor walker establishes the table before any block is served.
	require.Eventually(t, func() bool {
		return pool.anchor.covers(anchorHeight)
	}, 5*time.Second, time.Millisecond)

	idsLen, idsCap, rejected, _ := pool.anchor.snapshotState()
	require.Equal(t, anchorHeight, idsLen)
	require.GreaterOrEqual(t, idsCap, anchorHeight)
	require.False(t, rejected)

	// Serve blocks: heights 1..anchorHeight apply without witnesses; higher blocks wait for sidecars.
	close(releaseBlocks)
	bs := r.applier.store.(*store.BlockStore)
	require.Eventually(t, func() bool {
		return bs.Height() == anchorHeight
	}, 5*time.Second, time.Millisecond)
	for h := int64(1); h <= anchorHeight; h++ {
		require.Equal(t, types.WitnessStatusOmitted, bs.LoadWitnessStatus(h), "height %d", h)
	}

	// Once the anchor height is committed, the established table is released while sync continues.
	require.Eventually(t, func() bool {
		n, c, _, _ := pool.anchor.snapshotState()
		return n == 0 && c == 0
	}, 5*time.Second, time.Millisecond)
	idsLen, idsCap, rejected, _ = pool.anchor.snapshotState()
	require.Zero(t, idsLen)
	require.Zero(t, idsCap)
	require.False(t, rejected)

	// Subsequent blocks above the anchor wait for witnesses and validate them once served.
	require.Equal(t, int64(anchorHeight), bs.Height())
	close(releaseWitnesses)
	require.Eventually(t, func() bool {
		return bs.Height() == tipHeight
	}, 5*time.Second, time.Millisecond)
	for h := int64(anchorHeight + 1); h <= tipHeight; h++ {
		require.Equal(t, types.WitnessStatusValidated, bs.LoadWitnessStatus(h), "height %d", h)
	}

	// Hand over via poolRoutine sequence: WaitForSync -> Stop -> Wait.
	pool.AddPeer(peerWithWitnessBase("header peer", 1, tipHeight, 1))
	handoverDone := make(chan bool, 1)
	go func() {
		caughtUp, _ := pool.WaitForSync(ctx)
		handoverDone <- caughtUp
	}()
	require.Eventually(t, func() bool {
		clock.Advance(switchToConsensusIntervalSeconds * time.Second)
		select {
		case caughtUp := <-handoverDone:
			require.True(t, caughtUp)
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)

	pool.Stop()
	pool.Wait()

	idsLen, idsCap, rejected, heldChecked := pool.anchor.snapshotState()
	require.Zero(t, idsLen)
	require.Zero(t, idsCap)
	require.False(t, rejected)
	require.True(t, heldChecked)
	applierLen, applierCap, _, _ := r.applier.anchor.snapshotState()
	require.Zero(t, applierLen)
	require.Zero(t, applierCap)
	require.Empty(t, logs.String())
}

// Stopping a synchronizer before the anchor height (e.g. shutdown) releases the
// established anchor-ID backing array once workers drain, without marking the
// anchor rejected or emitting a held-anchor mismatch diagnostic.
func TestSynchronizerDrainReleasesAnchorIDsOnShutdownBeforeAnchor(t *testing.T) {
	const anchorHeight = 3

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	r := newAnchoredRange(ctx, t, anchorHeight)
	clock := clockwork.NewFakeClock()
	logs := &syncBuffer{}
	logger, err := log.NewLogger(log.LogLevelError, logs)
	require.NoError(t, err)

	anchor := TrustAnchor{Height: anchorHeight, BlockID: r.blocks[anchorHeight-1].blockID()}
	fetcher := &fakeLightBlockFetcher{byPeer: map[types.NodeID]map[int64]*types.LightBlock{
		"header peer": r.lightBlocks,
	}}
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("GetBlock", mock.Anything, mock.Anything, mock.Anything).
		Maybe().Return(func(reqCtx context.Context, _ int64, _ types.NodeID) *promise.Promise[*bcproto.BlockResponse] {
		return promise.New(func(_ func(*bcproto.BlockResponse), reject func(error)) {
			<-reqCtx.Done()
			reject(reqCtx.Err())
		})
	}, nil)

	pool := NewSynchronizer(1, blockClient, r.applier,
		WithClock(clock),
		WithLogger(logger),
		WithWorkerPool(workerpool.New(2)),
		WithTrustAnchor(anchor, fetcher))
	pool.AddPeer(newPeerData("header peer", 1, anchorHeight+1))

	syncCtx, cancelSync := context.WithCancel(ctx)
	require.NoError(t, pool.Start(syncCtx))

	require.Eventually(t, func() bool {
		return pool.anchor.covers(anchorHeight)
	}, 5*time.Second, time.Millisecond)

	idsLen, idsCap, rejected, heldChecked := pool.anchor.snapshotState()
	require.Equal(t, anchorHeight, idsLen)
	require.GreaterOrEqual(t, idsCap, anchorHeight)
	require.False(t, rejected)
	require.False(t, heldChecked)

	cancelSync()
	pool.Wait()

	idsLen, idsCap, rejected, heldChecked = pool.anchor.snapshotState()
	require.Zero(t, idsLen)
	require.Zero(t, idsCap)
	require.False(t, rejected)
	require.False(t, heldChecked)
	require.Empty(t, logs.String())
}

// Handover with a still-running walker emits the final held-anchor mismatch
// diagnostic once, joins the walker, and leaves no anchor-ID table retained.
func TestSynchronizerHandoverJoinsWalkerAndPreservesMismatchDiagnostic(t *testing.T) {
	const anchorHeight = 3
	const mismatchMsg = "witness trust anchor differs from the block this node holds at its height"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	r := newAnchoredRange(ctx, t, anchorHeight)
	badID := r.blocks[anchorHeight-1].blockID().Copy()
	badID.Hash[0] ^= 0xff
	clock := clockwork.NewFakeClock()
	logs := &syncBuffer{}
	logger, err := log.NewLogger(log.LogLevelError, logs)
	require.NoError(t, err)

	releaseBlocks := make(chan struct{})
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("GetBlock", mock.Anything, mock.Anything, mock.Anything).
		Maybe().Return(func(reqCtx context.Context, height int64, _ types.NodeID) *promise.Promise[*bcproto.BlockResponse] {
		return promise.New(func(resolve func(*bcproto.BlockResponse), reject func(error)) {
			select {
			case <-releaseBlocks:
			case <-reqCtx.Done():
				reject(reqCtx.Err())
				return
			}
			if height < 1 || height > anchorHeight {
				reject(&client.ErrBlockNotFound{Height: height})
				return
			}
			wb := r.blocks[height-1]
			resolve(&bcproto.BlockResponse{Block: wb.served, Commit: wb.commit.ToProto()})
		})
	}, nil)
	blockClient.On("GetWitness", mock.Anything, mock.Anything, mock.Anything).
		Maybe().Return(func(reqCtx context.Context, height int64, _ types.NodeID) *promise.Promise[*bcproto.WitnessResponse] {
		return promise.New(func(resolve func(*bcproto.WitnessResponse), reject func(error)) {
			select {
			case <-releaseBlocks:
			case <-reqCtx.Done():
				reject(reqCtx.Err())
				return
			}
			if height < 1 || height > anchorHeight {
				reject(&client.ErrWitnessNotFound{Height: height})
				return
			}
			wb := r.blocks[height-1]
			resolve(&bcproto.WitnessResponse{Height: height, Witness: wb.sidecar})
		})
	}, nil)

	pool := NewSynchronizer(1, blockClient, r.applier,
		WithClock(clock),
		WithLogger(logger),
		WithWorkerPool(workerpool.New(4)),
		WithTrustAnchor(TrustAnchor{Height: anchorHeight, BlockID: badID}, &fakeLightBlockFetcher{}))
	pool.AddPeer(peerWithWitnessBase("peer", 1, anchorHeight, 1))

	require.NoError(t, pool.Start(ctx))
	defer func() {
		pool.Stop()
		pool.Wait()
	}()

	// Wait until the walker enters its retry sleep alongside the synchronizer loops.
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "no peer has reached the witness trust anchor height")
	}, 5*time.Second, time.Millisecond)

	close(releaseBlocks)
	bs := r.applier.store.(*store.BlockStore)
	require.Eventually(t, func() bool {
		return bs.Height() == anchorHeight
	}, 5*time.Second, time.Millisecond)

	handoverDone := make(chan bool, 1)
	go func() {
		caughtUp, _ := pool.WaitForSync(ctx)
		handoverDone <- caughtUp
	}()
	require.Eventually(t, func() bool {
		clock.Advance(switchToConsensusIntervalSeconds * time.Second)
		select {
		case caughtUp := <-handoverDone:
			require.True(t, caughtUp)
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)

	pool.Stop()
	pool.Wait()

	idsLen, idsCap, rejected, heldChecked := pool.anchor.snapshotState()
	require.Zero(t, idsLen)
	require.Zero(t, idsCap)
	require.False(t, rejected)
	require.True(t, heldChecked)
	require.Equal(t, 1, strings.Count(logs.String(), mismatchMsg))
}
