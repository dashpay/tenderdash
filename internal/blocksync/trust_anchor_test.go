package blocksync

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/p2p"
	clientmocks "github.com/dashpay/tenderdash/internal/p2p/client/mocks"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/workerpool"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	"github.com/dashpay/tenderdash/types"
)

// anchoredRange is a chain of committed witness blocks from height 1 and an
// applier at genesis of the same chain.
type anchoredRange struct {
	applier *blockApplier
	app     *processProposalRecorder
	signer  types.PrivValidator
	blocks  []witnessBlock
}

func newAnchoredRange(ctx context.Context, t *testing.T, tip int64) *anchoredRange {
	t.Helper()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	builder, _ := newRealApplier(ctx, t, genDoc, &processProposalRecorder{}, enableWitnesses())
	r := &anchoredRange{app: &processProposalRecorder{}, signer: privVals[0]}
	r.applier, _ = newRealApplier(ctx, t, genDoc, r.app, enableWitnesses())
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for h := int64(1); h <= tip; h++ {
		wb := makeWitnessBlock(ctx, t, builder.State(), r.signer, h, lastCommit, []byte{byte(h)})
		require.NoError(t, builder.ApplyBytes(ctx, wb.served, wb.commit, wb.sidecar))
		r.blocks = append(r.blocks, wb)
		lastCommit = wb.commit
	}
	return r
}

// anchor returns the trust anchor that names r's block at height.
func (r *anchoredRange) anchor(height int64) TrustAnchor {
	return TrustAnchor{Height: height, Hash: bytes.Clone(r.blocks[height-1].block.Header.Hash())}
}

// wrongAnchor returns a trust anchor at height that names no block.
func (r *anchoredRange) wrongAnchor(height int64) TrustAnchor {
	anchor := r.anchor(height)
	anchor.Hash[0] ^= 0xff
	return anchor
}

func (r *anchoredRange) blockStore() *store.BlockStore {
	return r.applier.store.(*store.BlockStore)
}

// restart replaces the applier with one that starts from what the node saved.
func (r *anchoredRange) restart(t *testing.T) {
	t.Helper()
	blockExec := r.applier.blockExec.(*sm.BlockExecutor)
	state, err := blockExec.Store().Load()
	require.NoError(t, err)
	r.applier = newBlockApplier(blockExec, r.applier.store, applierWithState(state))
}

// syncTo returns a synchronizer over r's applier that holds the blocks above
// the last applied one up to tip, served by one peer.
func (r *anchoredRange) syncTo(t *testing.T, tip int64, opts ...OptionFunc) (*Synchronizer, *clientmocks.BlockClient) {
	t.Helper()
	state := r.applier.State()
	blockClient := clientmocks.NewBlockClient(t)
	pool := NewSynchronizer(state.LastBlockHeight+1, blockClient, r.applier, opts...)
	pool.setWitnessParams(state.ConsensusParams)
	pool.AddPeer(peerWithWitnessBase("peer", 1, tip, 1))
	for _, wb := range r.blocks[state.LastBlockHeight:tip] {
		addServedBlock(t, pool, wb.served, wb.commit)
	}
	return pool, blockClient
}

func addServedBlock(t *testing.T, pool *Synchronizer, served []byte, commit *types.Commit) {
	t.Helper()
	resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: served, Commit: commit.ToProto()}, "peer")
	require.NoError(t, err)
	require.NoError(t, pool.addBlock(*resp))
}

// Block sync omits the witnesses of every block up to and including the anchor
// height, without requesting a sidecar, and of none above it.
func TestSynchronizerOmitsWitnessesUpToTheAnchorOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const anchorHeight, tip = 3, 5
	r := newAnchoredRange(ctx, t, tip)
	pool, _ := r.syncTo(t, tip, WithTrustAnchor(r.anchor(anchorHeight)))
	require.Equal(t, []int64{4, 5}, pool.witnessHeights())

	require.NoError(t, pool.applyPending(ctx, ctx))

	height, _ := pool.GetStatus()
	require.Equal(t, int64(anchorHeight+1), height, "the block above the anchor waits for its sidecar")
	require.True(t, pool.stallSnapshot().awaitingSidecar)
	require.Equal(t, r.blocks[anchorHeight-1].commit.BlockID, r.applier.State().LastBlockID)
	require.Len(t, r.app.requests, anchorHeight)

	for h := int64(anchorHeight + 1); h <= tip; h++ {
		reqID, _ := pool.reserveWitnessRequest(h, "peer", nil)
		require.True(t, pool.addWitness(
			WitnessResponse{PeerID: "peer", Height: h, Witness: r.blocks[h-1].sidecar, requestID: reqID}))
	}
	require.NoError(t, pool.applyPending(ctx, ctx))

	require.Len(t, r.app.requests, tip)
	for h := int64(1); h <= tip; h++ {
		want := types.WitnessStatusOmitted
		if h > anchorHeight {
			want = types.WitnessStatusValidated
		}
		require.Equal(t, want, r.blockStore().LoadWitnessStatus(h), "height %d", h)
		require.Equal(t, h <= anchorHeight, r.app.requests[h-1].WitnessesOmitted, "height %d", h)
	}
}

// A block whose witnesses are omitted is saved with the status omitted, so the
// validated and witness bases lie above it and sidecar pruning has nothing to
// delete there. A sidecar given for it anyway is not used.
func TestApplyOmitsTheWitnessesOfAnAnchoredBlock(t *testing.T) {
	for _, sidecarGiven := range []bool{false, true} {
		t.Run(fmt.Sprintf("sidecar given %t", sidecarGiven), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newAnchoredRange(ctx, t, 1)
			r.syncTo(t, 1, WithTrustAnchor(r.anchor(1)))
			var sidecar []byte
			if sidecarGiven {
				sidecar = r.blocks[0].sidecar
			}

			require.NoError(t, r.applier.ApplyBytes(ctx, r.blocks[0].served, r.blocks[0].commit, sidecar))

			bs := r.blockStore()
			require.Equal(t, types.WitnessStatusOmitted, bs.LoadWitnessStatus(1))
			require.Nil(t, bs.LoadWitnessData(1))
			require.Len(t, r.app.requests, 1)
			require.True(t, r.app.requests[0].WitnessesOmitted)
			require.Empty(t, r.app.requests[0].Witnesses)
			require.NotNil(t, r.app.requests[0].WitnessPartSetHeader)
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
		})
	}
}

// Block sync stops the node when the block committed at the anchor height has
// another hash, before that block is processed or saved, and again after each
// restart, whether or not its sidecar is held.
func TestAnchorMismatchPanicsAgainAfterEveryRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const anchorHeight = 3
	r := newAnchoredRange(ctx, t, anchorHeight+1)
	anchor := r.wrongAnchor(anchorHeight)
	committed := r.blocks[anchorHeight-1]

	for run := range 3 {
		pool, _ := r.syncTo(t, anchorHeight+1, WithTrustAnchor(anchor))
		if run == 2 {
			pool.pendingWitness[anchorHeight] = WitnessResponse{Height: anchorHeight, Witness: committed.sidecar}
		}

		var message string
		func() {
			defer func() { message = fmt.Sprint(recover()) }()
			_ = pool.applyPending(ctx, ctx)
		}()

		require.Contains(t, message, fmt.Sprintf("witness trust anchor mismatch at height %d", anchorHeight))
		require.Contains(t, message, fmt.Sprintf("configured hash %X", anchor.Hash))
		require.Contains(t, message, fmt.Sprintf("committed hash %X", []byte(committed.block.Header.Hash())))
		require.Regexp(t, "first check the height and hash .* against a trusted source and correct them if they are wrong"+
			".* then wipe this node's data.* resync", message)
		require.Equal(t, int64(anchorHeight-1), r.blockStore().Height(), "run %d", run)
		require.Len(t, r.app.requests, anchorHeight-1, "run %d", run)

		r.restart(t)
		require.Equal(t, int64(anchorHeight-1), r.applier.State().LastBlockHeight)
	}
}

// A block without a witness commitment is compared with the anchor too, and has
// no witnesses to omit.
func TestAnchorIsComparedForABlockWithoutWitnesses(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	app := &processProposalRecorder{}
	applier, bs := newRealApplier(ctx, t, genDoc, app, enableWitnesses())
	block, _, _, commit := makeNextBlockWithBytes(ctx, t, applier.State(), privVals[0], 1,
		types.NewCommit(0, 0, types.BlockID{}, nil, nil), blockBytes)
	served := blockBytes(t, block)

	applier.anchor = &TrustAnchor{Height: 1, Hash: crypto.Checksum([]byte("other"))}
	require.Panics(t, func() { _ = applier.ApplyBytes(ctx, served, commit, nil) })
	require.Zero(t, bs.Height())

	applier.anchor = &TrustAnchor{Height: 1, Hash: block.Header.Hash()}
	require.NoError(t, applier.ApplyBytes(ctx, served, commit, nil))
	require.Equal(t, types.WitnessStatusNone, bs.LoadWitnessStatus(1))
	require.Len(t, app.requests, 1)
	require.False(t, app.requests[0].WitnessesOmitted)
}

// A block a peer serves for the anchor height that is not committed, or does not
// link to the block below, is refused and charged to the peer. It never stops
// the node, although its hash is not the anchor's.
func TestUnverifiedBlockAtTheAnchorHeightDoesNotPanic(t *testing.T) {
	const anchorHeight = 2
	testCases := []struct {
		name    string
		serve   func(context.Context, *testing.T, *anchoredRange) ([]byte, *types.Commit)
		wantErr string
	}{
		{
			name: "other parts than committed",
			serve: func(_ context.Context, t *testing.T, r *anchoredRange) ([]byte, *types.Commit) {
				wb := r.blocks[anchorHeight-1]
				return withUnknownField(t, wb.block), wb.commit
			},
			wantErr: "wrong block ID",
		},
		{
			name: "another block than committed",
			serve: func(ctx context.Context, t *testing.T, r *anchoredRange) ([]byte, *types.Commit) {
				other := makeWitnessBlock(ctx, t, r.applier.State(), r.signer, anchorHeight, r.blocks[0].commit, []byte("other"))
				return other.served, r.blocks[anchorHeight-1].commit
			},
			wantErr: "wrong block ID",
		},
		{
			name: "commit with an invalid signature",
			serve: func(_ context.Context, _ *testing.T, r *anchoredRange) ([]byte, *types.Commit) {
				wb := r.blocks[anchorHeight-1]
				forged := *wb.commit
				forged.ThresholdBlockSignature = r.blocks[0].commit.ThresholdBlockSignature
				return wb.served, &forged
			},
			wantErr: "invalid a commit",
		},
		{
			name: "committed block that does not link to the one below",
			serve: func(ctx context.Context, t *testing.T, r *anchoredRange) ([]byte, *types.Commit) {
				unlinked := r.blocks[anchorHeight-1].block
				unlinked.LastBlockID = unlinked.LastBlockID.Copy()
				unlinked.LastBlockID.PartSetHeader.Total++
				served := blockBytes(t, unlinked)
				_, commit := commitBlock(ctx, t, r.applier.State(), r.signer, unlinked,
					types.NewPartSetFromData(served, types.BlockPartSizeBytes))
				return served, commit
			},
			wantErr: "invalid block",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newAnchoredRange(ctx, t, anchorHeight)
			pool, blockClient := r.syncTo(t, anchorHeight-1, WithTrustAnchor(r.wrongAnchor(anchorHeight)))
			require.NoError(t, pool.applyPending(ctx, ctx))
			served, commit := tc.serve(ctx, t, r)
			addServedBlock(t, pool, served, commit)
			var peerErr p2p.PeerError
			blockClient.On("Send", mock.Anything, mock.AnythingOfType("p2p.PeerError")).Once().
				Run(func(args mock.Arguments) { peerErr = args.Get(1).(p2p.PeerError) }).Return(nil)

			require.NotPanics(t, func() { require.NoError(t, pool.applyPending(ctx, ctx)) })

			require.Equal(t, types.NodeID("peer"), peerErr.NodeID)
			require.ErrorContains(t, peerErr.Err, tc.wantErr)
			require.Equal(t, int64(anchorHeight-1), r.blockStore().Height())
			require.Len(t, r.app.requests, anchorHeight-1)
		})
	}
}

// heldHandoverLogger passes on the errors that report an anchor above every peer.
type heldHandoverLogger struct {
	log.Logger
	held chan []any
}

func (l heldHandoverLogger) Error(msg string, keyvals ...any) {
	if strings.Contains(msg, "no peer has reached the witness trust anchor height") {
		l.held <- keyvals
	}
}

// Block sync that has caught up with its peers hands over to consensus only
// once it applied the anchor's block and its hash matched. Until then it reports
// the hold every anchorReportInterval.
func TestWaitForSyncHoldsUntilTheAnchorIsApplied(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const anchorHeight = 2
	r := newAnchoredRange(ctx, t, anchorHeight)
	clock := clockwork.NewFakeClock()
	logger := heldHandoverLogger{Logger: log.NewNopLogger(), held: make(chan []any, 10)}
	pool, _ := r.syncTo(t, anchorHeight-1, WithClock(clock), WithLogger(logger), WithTrustAnchor(r.anchor(anchorHeight)))
	pool.lastAdvance = clock.Now()
	require.NoError(t, pool.applyPending(ctx, ctx))
	require.True(t, pool.IsCaughtUp(), "only the anchor keeps the node in block sync")

	done := make(chan bool, 1)
	go func() {
		caughtUp, _ := pool.WaitForSync(ctx)
		done <- caughtUp
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 1))
	for range 2 {
		clock.Advance(anchorReportInterval)
		select {
		case keyvals := <-logger.held:
			require.Subset(t, keyvals, []any{"anchor_height", int64(anchorHeight), "max_peer_height", int64(anchorHeight - 1)})
		case <-done:
			t.Fatal("handed over before the anchor's block was applied")
		case <-ctx.Done():
			t.Fatal("the held handover was not reported")
		}
	}

	addServedBlock(t, pool, r.blocks[anchorHeight-1].served, r.blocks[anchorHeight-1].commit)
	require.NoError(t, pool.applyPending(ctx, ctx))
	require.Equal(t, types.WitnessStatusOmitted, r.blockStore().LoadWitnessStatus(anchorHeight))
	clock.Advance(switchToConsensusIntervalSeconds * time.Second)
	select {
	case caughtUp := <-done:
		require.True(t, caughtUp)
	case <-ctx.Done():
		t.Fatal("block sync did not hand over after the anchor's block was applied")
	}
}

// The anchor holds every way block sync hands over to consensus, up to its own
// height; one below the height to apply holds none.
func (suite *SynchronizerTestSuite) TestAnchorHoldsEveryHandover() {
	const height = int64(100)
	testCases := []struct {
		name     string
		peer     PeerData
		oldBlock bool
		limit    time.Duration
	}{
		{"caught up", newPeerData("level", 1, height), false, time.Minute},
		{"at the tip", newPeerData("claims more", 1, height+1000), false, tipGrace + time.Minute},
		{"nothing to fetch", newPeerData("out of range", height+2, height+1000), true, syncTimeout + time.Minute},
		{"stalled too long", newPeerData("in range", 1, height+maxCatchupGap), true, maxSyncStall + time.Minute},
	}
	for _, tc := range testCases {
		for _, anchorHeight := range []int64{height - 1, height} {
			suite.Run(fmt.Sprintf("%s, anchor at %d", tc.name, anchorHeight), func() {
				h := suite.newWaitForSyncHarness(height, tc.peer)
				defer h.cancel()
				h.sync.anchor = &TrustAnchor{Height: anchorHeight}
				if tc.oldBlock {
					h.setLastBlockTime(h.clock.Now().Add(-2 * staleBlockAge))
				}

				elapsed, _, ended := h.run(tc.limit, nil)
				suite.Require().Equal(anchorHeight < height, ended, "after %s", elapsed)
			})
		}
	}
}

// A held handover is an error only while no peer has reached the anchor height
// or once blocks stopped arriving.
func TestReportHeldHandover(t *testing.T) {
	for name, tc := range map[string]struct {
		st   stallState
		want string
	}{
		"syncing":            {st: stallState{hasPeers: true, maxPeerHeight: 10}},
		"no peers yet":       {st: stallState{}},
		"stalled":            {st: stallState{hasPeers: true, maxPeerHeight: 10, stalledFor: syncTimeout + 1}, want: "before it applies"},
		"anchor above peers": {st: stallState{hasPeers: true, maxPeerHeight: 9}, want: "no peer has reached"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger, err := log.NewLogger(log.LogLevelError, &logs)
			require.NoError(t, err)
			pool := NewSynchronizer(1, nil, nil, WithLogger(logger), WithTrustAnchor(TrustAnchor{Height: 10}))

			pool.reportHeldHandover(tc.st)

			if tc.want == "" {
				require.Empty(t, logs.String())
				return
			}
			require.Contains(t, logs.String(), tc.want)
		})
	}
}

// A node that starts at or above the anchor compares it with the block it holds,
// and stops on every start with an anchor that names another one.
func TestStartAtOrAboveTheAnchorPanicsOnAMismatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newAnchoredRange(ctx, t, 2)
	for _, wb := range r.blocks {
		require.NoError(t, r.applier.ApplyBytes(ctx, wb.served, wb.commit, wb.sidecar))
	}
	start := func(anchor TrustAnchor) (panicked any) {
		pool, _ := r.syncTo(t, 2, WithTrustAnchor(anchor), WithWorkerPool(workerpool.New(1)))
		require.False(t, pool.anchor.covers(3))
		defer func() { panicked = recover() }()
		require.NoError(t, pool.Start(ctx))
		pool.Stop()
		pool.Wait()
		return nil
	}
	for height := int64(1); height <= 2; height++ {
		wrong := r.wrongAnchor(height)
		for run := range 2 {
			message := fmt.Sprint(start(wrong))
			require.Contains(t, message, fmt.Sprintf("witness trust anchor mismatch at height %d", height), "run %d", run)
			require.Contains(t, message, fmt.Sprintf("configured hash %X", wrong.Hash))
			require.Contains(t, message, fmt.Sprintf("held hash %X", []byte(r.blocks[height-1].block.Header.Hash())))
			require.Regexp(t, "check the height and hash .* against a trusted source.* correct or remove the anchor", message)
			require.NotContains(t, message, "wipe")
			r.restart(t)
		}
		require.Nil(t, start(r.anchor(height)), "the node starts again once the anchor is corrected")
	}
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
	noLastBlockID := state
	noLastBlockID.LastBlockID = types.BlockID{}

	testCases := []struct {
		name     string
		state    sm.State
		store    sm.BlockStore
		anchor   TrustAnchor
		mismatch bool
	}{
		{"at the last height, equal", state, bs, TrustAnchor{3, blockIDs[3].Hash}, false},
		{"at the last height, another hash", state, bs, TrustAnchor{3, blockIDs[1].Hash}, true},
		{"below the last height, equal", state, bs, TrustAnchor{1, blockIDs[1].Hash}, false},
		{"below the last height, another hash", state, bs, TrustAnchor{1, blockIDs[3].Hash}, true},
		{"below the last height, block not held", state, store.NewBlockStore(dbm.NewMemDB()),
			TrustAnchor{1, blockIDs[3].Hash}, false},
		{"at the last height, no last block ID", noLastBlockID, bs, TrustAnchor{3, blockIDs[1].Hash}, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := heldAnchorMismatch(tc.state, tc.store, tc.anchor)
			if tc.mismatch {
				require.ErrorContains(t, err, "witness trust anchor mismatch at height")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
