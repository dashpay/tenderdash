package blocksync

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/client"
	clientmocks "github.com/dashpay/tenderdash/internal/p2p/client/mocks"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/promise"
	"github.com/dashpay/tenderdash/libs/workerpool"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const testMaxWitnessBytes = 1 << 20

// HasWitnessPeer reports whether a peer reports holding the sidecar of the
// block at height, busy or not.
func (p *InMemPeerStore) HasWitnessPeer(height int64) bool {
	return len(p.Query(witnessHeldBy(height), 1)) > 0
}

// reserveWitnessRequest marks the sidecar of height requested from peerID and
// returns its assignment ID and the longest sidecar the request may bring: any
// sidecar for the block to apply, otherwise the reservation it holds in the
// backlog.
func (s *Synchronizer) reserveWitnessRequest(
	height int64,
	peerID types.NodeID,
	cancel context.CancelFunc,
) (uint64, int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.reserveWitnessRequestLocked(height, peerID, cancel)
}

// enableWitnesses puts CONSENSUS_VERSION_3 in force with witnesses allowed.
func enableWitnesses() func(*sm.State) {
	return func(state *sm.State) {
		zero := uint64(0)
		state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
		state.ConsensusParams.Validator.VotingPowerThreshold = &zero
		state.ConsensusParams.Timeout.ProposerHeartbeat, state.ConsensusParams.Timeout.ProposerSilence =
			2*time.Second, 9*time.Second
		state.ConsensusParams.Block.MaxWitnessBytes = testMaxWitnessBytes
	}
}

// witnessBlock is a committed block with a witness commitment.
type witnessBlock struct {
	block   *types.Block
	served  []byte
	sidecar []byte
	commit  *types.Commit
}

// makeWitnessBlock returns the block at height on state, holding an envelope for
// witness and a plain transaction, committed by signer.
func makeWitnessBlock(
	ctx context.Context,
	t *testing.T,
	state sm.State,
	signer types.PrivValidator,
	height int64,
	lastCommit *types.Commit,
	witness []byte,
) witnessBlock {
	t.Helper()
	proposer := state.GetProposerFromState(height, 0)
	txs := types.Txs{types.NewWitnessEnvelope(witness, []byte("body")), types.Tx("plain")}
	block := state.MakeBlock(height, txs, lastCommit, nil, proposer.ProTxHash, 0)
	block.CoreChainLockedHeight = state.LastCoreChainLockedBlockHeight
	block.AppHash = make([]byte, crypto.DefaultAppHashSize)
	var err error
	block.ResultsHash, err = abci.TxResultsHash(factory.ExecTxResults(block.Txs))
	require.NoError(t, err)
	block.Version.App = kvstore.ProtocolVersion
	sidecar := types.WitnessData{witness, nil}.Encode()
	witnessParts, err := types.MakeWitnessPartSet(sidecar)
	require.NoError(t, err)
	header := witnessParts.Header()
	block.WitnessPartSetHeader = &header
	served := blockBytes(t, block)
	_, commit := commitBlock(ctx, t, state, signer, block, types.NewPartSetFromData(served, types.BlockPartSizeBytes))
	return witnessBlock{block: block, served: served, sidecar: sidecar, commit: commit}
}

// newWitnessApplier returns an applier at genesis with witnesses allowed, and the
// first block of its chain.
func newWitnessApplier(ctx context.Context, t *testing.T) (*blockApplier, witnessBlock, *processProposalRecorder) {
	t.Helper()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	app := &processProposalRecorder{}
	applier, _ := newRealApplier(ctx, t, genDoc, app, enableWitnesses())
	wb := makeWitnessBlock(ctx, t, applier.State(), privVals[0], 1,
		types.NewCommit(0, 0, types.BlockID{}, nil, nil), []byte("witness"))
	return applier, wb, app
}

func TestApplyWitnessBlockWithItsSidecar(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	applier, wb, app := newWitnessApplier(ctx, t)
	blockStore := applier.store

	require.NoError(t, applier.ApplyBytes(ctx, wb.served, wb.commit, wb.sidecar))

	require.Equal(t, int64(1), blockStore.Height())
	require.Equal(t, wb.served, loadBlockBytes(blockStore, 1))
	require.Equal(t, wb.sidecar, blockStore.LoadWitnessData(1))
	require.Equal(t, types.WitnessStatusValidated, blockStore.(*store.BlockStore).LoadWitnessStatus(1))
	require.Len(t, app.requests, 1)
	require.Len(t, app.requests[0].Witnesses, 2)
	require.Equal(t, []byte("witness"), app.requests[0].Witnesses[0])
	require.Empty(t, app.requests[0].Witnesses[1])
	require.NotNil(t, app.requests[0].WitnessPartSetHeader)
	require.False(t, app.requests[0].WitnessesOmitted)
}

// A verified block with a witness commitment is never applied without its
// sidecar: the applier asks for it instead.
func TestApplyWitnessBlockWithoutSidecarAsksForIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	applier, wb, app := newWitnessApplier(ctx, t)

	require.ErrorIs(t, applier.ApplyBytes(ctx, wb.served, wb.commit, nil), errSidecarNeeded)
	require.Zero(t, applier.store.Height())
	require.Empty(t, app.requests)
}

// A sidecar that is not the one the block commits to is refused before the block
// is processed, and blamed on whoever served it.
func TestApplyWitnessBlockRefusesAWrongSidecar(t *testing.T) {
	testCases := []struct {
		name    string
		sidecar func(wb witnessBlock) []byte
	}{
		{
			name:    "other witness",
			sidecar: func(witnessBlock) []byte { return types.WitnessData{[]byte("other"), nil}.Encode() },
		},
		{
			name:    "longer than max witness bytes",
			sidecar: func(wb witnessBlock) []byte { return append(wb.sidecar, make([]byte, testMaxWitnessBytes)...) },
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			applier, wb, app := newWitnessApplier(ctx, t)

			require.ErrorIs(t, applier.ApplyBytes(ctx, wb.served, wb.commit, tc.sidecar(wb)), errWrongSidecar)
			require.Zero(t, applier.store.Height())
			require.Empty(t, app.requests)
		})
	}
}

// From activation the served block bytes are checked against Block.MaxBytes
// before the commit is verified.
func TestApplyRefusesABlockAboveMaxBytesBeforeVerifyingIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	applier, wb, _ := newWitnessApplier(ctx, t)
	state := applier.State()
	state.ConsensusParams.Block.MaxBytes = int64(len(wb.served)) - 1
	// strict mocks: verifying or saving the block fails the test
	strict := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t), applierWithState(state))

	err := strict.ApplyBytes(ctx, wb.served, wb.commit, wb.sidecar)
	require.ErrorContains(t, err, "exceeds")
	require.NotErrorIs(t, err, errWrongSidecar)
}

// newWitnessPool returns a synchronizer at height 1 over applier whose job
// results come from resultCh, with the given peers.
func newWitnessPool(
	t *testing.T,
	blockClient client.BlockClient,
	applier *blockApplier,
	logger log.Logger,
	peers ...PeerData,
) (*Synchronizer, chan workerpool.Result) {
	t.Helper()
	resultCh := make(chan workerpool.Result, 1)
	pool := NewSynchronizer(1, blockClient, applier, WithWorkerPool(workerpool.New(1, workerpool.WithResultCh(resultCh))),
		WithLogger(logger))
	pool.segwit = applier.State().ConsensusParams.Version.SegregatedWitnessEnabled()
	pool.maxWitnessBytes = testMaxWitnessBytes
	for _, peer := range peers {
		pool.AddPeer(peer)
	}
	return pool, resultCh
}

func peerWithWitnessBase(peerID types.NodeID, base, height, witnessBase int64) PeerData {
	peer := newPeerData(peerID, base, height)
	peer.witnessBase = witnessBase
	return peer
}

// Acceptance: a peer that serves a sidecar the verified block does not commit
// to is faulty; the block stays, and its sidecar is fetched from another peer.
func TestWrongSidecarMarksItsPeerFaulty(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	applier, wb, _ := newWitnessApplier(ctx, t)
	blockClient := clientmocks.NewBlockClient(t)
	pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
		peerWithWitnessBase("block peer", 1, 10, 0),
		peerWithWitnessBase("bad", 1, 10, 1),
		peerWithWitnessBase("good", 1, 10, 1),
	)
	resp, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: wb.served, Commit: wb.commit.ToProto()}, "block peer")
	require.NoError(t, err)
	require.NoError(t, pool.addBlock(*resp))
	require.False(t, pool.awaitsSidecar(1))
	blockClient.On("Send", mock.Anything, mock.MatchedBy(func(peerErr p2p.PeerError) bool {
		return peerErr.NodeID == "bad" && errors.Is(peerErr.Err, errWrongSidecar)
	})).Once().Return(nil)

	badReqID, _ := pool.reserveWitnessRequest(1, "bad", nil)
	resultCh <- workerpool.Result{Value: &WitnessResponse{
		PeerID:    "bad",
		Height:    1,
		Witness:   types.WitnessData{[]byte("other"), nil}.Encode(),
		requestID: badReqID,
	}}
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	require.Zero(t, applier.store.Height())
	require.Contains(t, pool.pendingToApply, int64(1), "the block is not the peer's fault")
	require.True(t, pool.pendingToApply[1].sidecarNeeded, "the verified block awaits its sidecar")
	require.True(t, pool.awaitsSidecar(1))
	require.True(t, pool.stallSnapshot().awaitingSidecar)
	require.Empty(t, pool.pendingWitness)
	_, found := pool.peerStore.Get("bad")
	require.False(t, found)
	require.Equal(t, []int64{1}, pool.witnessHeights())
	peer, ok := pool.peerStore.reserveWitnessPeer(1, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("good"), peer.peerID)

	goodReqID, _ := pool.reserveWitnessRequest(1, peer.peerID, nil)
	resultCh <- workerpool.Result{Value: &WitnessResponse{
		PeerID:    "good",
		Height:    1,
		Witness:   wb.sidecar,
		requestID: goodReqID,
	}}
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.Equal(t, int64(1), applier.store.Height())
	height, _ := pool.GetStatus()
	require.Equal(t, int64(2), height)
}

// pendingWitnessBlock returns a held block response with a witness commitment.
func pendingWitnessBlock(height int64, size int, needed bool) BlockResponse {
	return BlockResponse{
		PeerID:        "block peer",
		Height:        height,
		Size:          size,
		WitnessHeader: &types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{1}, 32)},
		sidecarNeeded: needed,
	}
}

// Acceptance: the witness request for the lowest height not applied is always
// allowed; others wait while the backlog is at its byte budget.
func TestLowestHeightWitnessRequestIgnoresTheByteBudget(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier)
	pool.segwit = true
	pool.maxWitnessBytes = testMaxWitnessBytes
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
	pool.pendingToApply[3] = BlockResponse{Height: 3, Size: 1}
	require.Equal(t, []int64{1, 2}, pool.witnessHeights())

	pool.pendingToApply[3] = BlockResponse{Height: 3, Size: maxPendingApplyBytes}
	require.Equal(t, []int64{1}, pool.witnessHeights())

	reqID, _ := pool.reserveWitnessRequest(1, "peer", nil)
	require.Empty(t, pool.witnessHeights(), "one request per height")
	pool.releaseUnsentWitnessRequest(1, reqID)
	pool.pendingWitness[1] = WitnessResponse{Height: 1, Witness: []byte{1}}
	require.Empty(t, pool.witnessHeights(), "a held sidecar is not requested again")
}

// No witness request is sent for a height below activation: before it, only a
// block the applier verified at an activated height asks for its sidecar.
func TestNoWitnessRequestBeforeActivation(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier)
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
	require.Empty(t, pool.witnessHeights())

	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	require.Equal(t, []int64{1}, pool.witnessHeights(), "the applier asked for it at an activated height")

	pool.segwit = true
	pool.maxWitnessBytes = testMaxWitnessBytes
	require.Equal(t, []int64{1, 2}, pool.witnessHeights())
}

func TestReserveWitnessPeer(t *testing.T) {
	peers := NewInMemPeerStore(
		peerWithWitnessBase("old release", 1, 100, 0),
		peerWithWitnessBase("pruned", 1, 100, 50),
		peerWithWitnessBase("behind", 1, 9, 1),
	)
	_, ok := peers.reserveWitnessPeer(10, nil)
	require.False(t, ok)
	require.False(t, peers.HasWitnessPeer(10))

	peers.Upsert(peerWithWitnessBase("holder", 1, 100, 5))
	require.True(t, peers.HasWitnessPeer(10))
	peer, ok := peers.reserveWitnessPeer(10, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("holder"), peer.peerID)

	peers.RecordMissingWitness("holder", 10)
	require.False(t, peers.HasWitnessPeer(10), "a peer that answered NoWitnessResponse is not asked again")
	require.True(t, peers.HasWitnessPeer(11))
}

// NoWitnessResponse is not misbehavior: the peer is kept and another is asked.
func TestNoWitnessResponseAsksAnotherPeer(t *testing.T) {
	ctx := context.Background()
	blockClient := clientmocks.NewBlockClient(t) // no Send expectation: reporting the peer fails
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
		peerWithWitnessBase("a", 1, 10, 1), peerWithWitnessBase("b", 1, 10, 1))
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	reqID, _ := pool.reserveWitnessRequest(1, "a", nil)

	resultCh <- witnessErrorResult(PeerData{peerID: "a"}, 1, reqID, &client.ErrWitnessNotFound{Height: 1}, false)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	_, found := pool.peerStore.Get("a")
	require.True(t, found)
	require.Equal(t, []int64{1}, pool.witnessHeights())
	peer, ok := pool.peerStore.reserveWitnessPeer(1, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("b"), peer.peerID)
}

func TestNoWitnessResponseHeightMismatch(t *testing.T) {
	ctx := context.Background()
	const height int64 = 7
	peer := peerWithWitnessBase("archive", 1, 10, 1)
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("GetWitness", mock.Anything, height, peer.peerID).Once().
		Return(promise.New(func(_ func(*bcproto.WitnessResponse), reject func(error)) {
			reject(&client.ErrWitnessNotFound{Height: height - 1})
		}), nil)
	blockClient.On("Send", mock.Anything, mock.MatchedBy(func(err p2p.PeerError) bool {
		return err.NodeID == peer.peerID
	})).Once().Return(nil)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, results := newWitnessPool(t, blockClient, applier, log.NewNopLogger(), peer)
	pool.pendingToApply[height] = pendingWitnessBlock(height, 1, true)
	id, limit := pool.reserveWitnessRequest(height, peer.peerID, nil)

	result := witnessFetchJobHandler(blockClient, peer, height, limit, id)(ctx)
	var missing *client.ErrWitnessNotFound
	require.NotErrorAs(t, result.Err, &missing, "the response cannot establish a missing range")
	results <- result
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	_, present := pool.peerStore.Get(peer.peerID)
	require.False(t, present, "a malformed response drops the peer")
	pool.AddPeer(peer)
	require.True(t, pool.peerStore.HasWitnessPeer(height))
	require.True(t, pool.peerStore.HasWitnessPeer(height-1))
}

func TestWitnessFetchJobRefusesMalformedResponses(t *testing.T) {
	testCases := []struct {
		name   string
		resp   *bcproto.WitnessResponse
		faulty bool
	}{
		{name: "valid", resp: &bcproto.WitnessResponse{Height: 7, Witness: []byte{1}}},
		{name: "other height", resp: &bcproto.WitnessResponse{Height: 8, Witness: []byte{1}}, faulty: true},
		{name: "empty", resp: &bcproto.WitnessResponse{Height: 7}, faulty: true},
		{
			name:   "beyond any sidecar",
			resp:   &bcproto.WitnessResponse{Height: 7, Witness: make([]byte, maxSidecarBytes+1)},
			faulty: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			blockClient := clientmocks.NewBlockClient(t)
			blockClient.On("GetWitness", mock.Anything, int64(7), types.NodeID("peer")).Once().
				Return(promise.New(func(resolve func(*bcproto.WitnessResponse), _ func(error)) {
					resolve(tc.resp)
				}), nil)
			res := witnessFetchJobHandler(blockClient, newPeerData("peer", 1, 10), 7, maxSidecarBytes, 1)(context.Background())
			if !tc.faulty {
				require.NoError(t, res.Err)
				require.Equal(t, &WitnessResponse{PeerID: "peer", Height: 7, Witness: []byte{1}, requestID: 1}, res.Value)
				return
			}
			var wErr *errWitnessFetch
			require.ErrorAs(t, res.Err, &wErr)
			require.True(t, wErr.faulty)
			require.Equal(t, uint64(1), wErr.requestID)
		})
	}
}

// A peer that serves a malformed witness response is faulty.
func TestMalformedWitnessResponseMarksThePeerFaulty(t *testing.T) {
	ctx := context.Background()
	blockClient := clientmocks.NewBlockClient(t)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(), peerWithWitnessBase("a", 1, 10, 1))
	blockClient.On("Send", mock.Anything, mock.MatchedBy(func(peerErr p2p.PeerError) bool {
		return peerErr.NodeID == "a"
	})).Once().Return(nil)

	reqID, _ := pool.reserveWitnessRequest(1, "a", nil)
	resultCh <- witnessErrorResult(PeerData{peerID: "a"}, 1, reqID, errors.New("other height"), true)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	_, found := pool.peerStore.Get("a")
	require.False(t, found)
}

// Acceptance: with no peer holding the sidecar the node reports the named error,
// naming witness-archive-peers.
func TestUnavailableSidecarIsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	logger, err := log.NewLogger(config.DefaultLogLevel, &logs)
	require.NoError(t, err)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, _ := newWitnessPool(t, clientmocks.NewBlockClient(t), applier, logger,
		peerWithWitnessBase("pruned", 1, 10, 5))
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)

	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))

	require.Contains(t, logs.String(), "sidecar unavailable: no archive peer")
	require.Contains(t, logs.String(), "witness-archive-peers")
}

// While syncing history, the node waits for a missing sidecar even if rotation
// leaves only peers at or below the height to apply.
func (suite *SynchronizerTestSuite) TestWaitForSyncKeepsSyncingWhileASidecarIsMissing() {
	const height = int64(100)
	for name, peers := range map[string][]PeerData{
		"block servable":   {newPeerData("peer in range", 1, height+maxCatchupGap)},
		"nothing to fetch": nil,
		"empty peer":       {newPeerData("starting", 0, 0)},
		"level peer":       {newPeerData("level", 1, height)},
	} {
		suite.Run(name, func() {
			h := suite.newWaitForSyncHarness(height, peers...)
			defer h.cancel()
			h.setLastBlockTime(h.clock.Now().Add(-2 * staleBlockAge))
			h.sync.mtx.Lock()
			h.sync.pendingToApply[height] = pendingWitnessBlock(height, 1, true)
			h.sync.mtx.Unlock()

			elapsed, _, ended := h.run(maxSyncStall+time.Minute, nil)
			suite.Require().False(ended, "block sync ended after %s waiting for a sidecar", elapsed)
		})
	}
}

func (suite *SynchronizerTestSuite) TestWaitForSyncHandsOverWithRecentBlockAndMissingSidecar() {
	const height = int64(100)
	h := suite.newWaitForSyncHarness(height, newPeerData("level", 1, height))
	defer h.cancel()
	h.sync.mtx.Lock()
	h.sync.pendingToApply[height] = pendingWitnessBlock(height, 1, true)
	h.sync.mtx.Unlock()

	h.clock.Advance(switchToConsensusIntervalSeconds * time.Second)
	caughtUp, ended := h.result(2 * time.Second)
	suite.Require().True(ended, "a recent block allows immediate handover at the tip")
	suite.Require().True(caughtUp)
	suite.Require().Equal(height, h.target)
}

// The witness of a block pending above the height to apply comes back with the
// sidecar's peer; a straggler for an applied height is dropped.
func TestAddWitness(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(5, clientmocks.NewBlockClient(t), applier)
	req4, _ := pool.reserveWitnessRequest(4, "a", nil)
	req6, _ := pool.reserveWitnessRequest(6, "a", nil)

	require.True(t, pool.addWitness(WitnessResponse{PeerID: "a", Height: 4, Witness: []byte{1}, requestID: req4}))
	require.True(t, pool.addWitness(WitnessResponse{PeerID: "a", Height: 6, Witness: []byte{1}, requestID: req6}))
	require.False(t, pool.addWitness(WitnessResponse{PeerID: "b", Height: 6, Witness: []byte{2}}))

	require.Equal(t, map[int64]WitnessResponse{6: {PeerID: "a", Height: 6, Witness: []byte{1}, requestID: req6}}, pool.pendingWitness)
	require.Empty(t, pool.witnessInFlight)
	_, pendingBytes := pool.backlog()
	require.Equal(t, 1, pendingBytes, "sidecars count against the backlog")

	pool.RemovePeer("a")
	require.Empty(t, pool.pendingWitness)
}

// rotatorFunc is a PeerRotator.
type rotatorFunc func(peerID types.NodeID) bool

func (f rotatorFunc) RotatePeer(peerID types.NodeID) bool { return f(peerID) }

type sidecarReportLogger struct {
	log.Logger
	onReport func()
}

func (l sidecarReportLogger) Error(msg string, _ ...any) {
	if msg == errSidecarUnavailable.Error() {
		l.onReport()
	}
}

func TestUnavailableSidecarSparesPeerJoiningDuringReport(t *testing.T) {
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), nil)
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.logger = sidecarReportLogger{log.NewNopLogger(), func() {
		pool.AddPeer(peerWithWitnessBase("archive", 1, 10, 1))
	}}
	pool.rotator = rotatorFunc(func(peerID types.NodeID) bool {
		t.Errorf("rotated newly available peer %q", peerID)
		return true
	})

	pool.reportUnavailableSidecar(1)
	require.True(t, pool.peerStore.HasWitnessPeer(1))
}

// Acceptance: while no peer holds the sidecar of the block to apply, the node
// rotates out one peer that does not hold it per report.
func TestUnavailableSidecarRotatesAPeerWithoutIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := clockwork.NewFakeClock()
	var rotated []types.NodeID
	rotator := rotatorFunc(func(peerID types.NodeID) bool {
		rotated = append(rotated, peerID)
		return peerID != "reserved"
	})
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier, WithClock(clock), WithPeerRotator(rotator))
	for _, peer := range []PeerData{
		peerWithWitnessBase("reserved", 1, 10, 0),
		peerWithWitnessBase("pruned", 1, 10, 5),
	} {
		pool.AddPeer(peer)
	}
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)

	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	require.Contains(t, rotated, types.NodeID("pruned"))
	require.Equal(t, types.NodeID("pruned"), rotated[len(rotated)-1], "one peer is rotated out per report")

	rotated = nil
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	require.Empty(t, rotated, "no rotation before the next report")

	clock.Advance(sidecarReportInterval)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	require.NotEmpty(t, rotated)
}

func TestArchivePeerFallbackAfterMissingWitness(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier,
		WithArchivePeers([]types.NodeID{"archive", "partial"}, nil))
	pool.initialHeight.Store(1)
	for _, peer := range []PeerData{
		peerWithWitnessBase("other", 1, 100, 1),
		peerWithWitnessBase("partial", 1, 100, 5),
		peerWithWitnessBase("archive", 1, 100, 1),
	} {
		if peer.peerID == "archive" {
			peer.service.probation = true // a recovery probe is due
		}
		pool.AddPeer(peer)
	}
	pool.peerStore.Update("other", AddNumPending(maxPendingRequestsPerPeer))
	_, available := pool.peerStore.reserveWitnessPeer(10, pool.ordinaryPeer)
	require.False(t, available, "wait for the ordinary holder to have capacity")
	pool.peerStore.Update("other", AddNumPending(-maxPendingRequestsPerPeer))
	peer, ok := pool.peerStore.reserveWitnessPeer(10, pool.ordinaryPeer)
	require.True(t, ok)
	require.Equal(t, types.NodeID("other"), peer.peerID)
	pool.peerStore.RecordMissingWitness(peer.peerID, 10)
	pool.AddPeer(peerWithWitnessBase("other", 1, 101, 1))
	peer, ok = pool.peerStore.reserveWitnessPeer(10, pool.ordinaryPeer)
	require.True(t, ok)
	require.Contains(t, []types.NodeID{"archive", "partial"}, peer.peerID)
}

func newArchivePeerManager(t *testing.T, opts p2p.PeerManagerOptions) (*p2p.PeerManager, p2p.NodeAddress) {
	t.Helper()
	archive := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	opts.OnDemandPeers = append(opts.OnDemandPeers, archive)
	manager, err := p2p.NewPeerManager(t.Context(), "self", dbm.NewMemDB(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	return manager, archive
}

func newArchiveSync(t *testing.T) (*Synchronizer, *p2p.PeerManager, p2p.NodeAddress) {
	t.Helper()
	manager, archive := newArchivePeerManager(t, p2p.PeerManagerOptions{})
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), nil,
		WithArchivePeers([]types.NodeID{archive.NodeID}, manager))
	return pool, manager, archive
}

func TestArchiveDialOnlyForVerifiedGap(t *testing.T) {
	ctx := t.Context()
	pool, manager, archive := newArchiveSync(t)
	pool.segwit = true
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, false)
	run := func() {
		pool.wakeWitnessRequests()
		require.NoError(t, pool.produceWitnessJobs(ctx))
	}
	run()
	require.Empty(t, manager.TryDialNext())
	pool.markSidecarNeeded(pool.pendingToApply[1])
	run()
	require.Equal(t, archive, manager.TryDialNext())
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(ctx, archive.NodeID, nil)
	pool.pendingWitness[1] = WitnessResponse{PeerID: archive.NodeID}
	run()
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "the sidecar must survive until application")
	pool.pendingWitness[3] = WitnessResponse{PeerID: archive.NodeID}
	pool.advance(time.Now(), 0)
	run()
	id, err = manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "the next block body has not arrived yet")
	require.Contains(t, pool.pendingWitness, int64(3))
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, true)
	run()
	require.Empty(t, manager.TryDialNext())
	pool.AddPeer(peerWithWitnessBase("ordinary", 1, 100, 2))
	require.True(t, pool.needsArchive(), "advertised coverage may be stale")
	assignment, _, cancel, unavailable := pool.reserveWitnessJob(ctx, 2)
	require.False(t, unavailable)
	require.Equal(t, types.NodeID("ordinary"), assignment.peer.peerID)
	defer cancel()
	clock := clockwork.NewFakeClockAt(time.Now().Add(2 * sidecarReportInterval))
	pool.clock = clock
	run()
	id, err = manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "wait for the ordinary request even after grace expires")
	pool.consumeWitnessError(ctx, &errWitnessFetch{
		peerID: assignment.peer.peerID, height: 2, requestID: assignment.id, err: &client.ErrWitnessNotFound{Height: 2},
	})
	pool.AddPeer(peerWithWitnessBase("ordinary", 1, 101, 2))
	run()
	id, err = manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "a stale status must not trigger archive turnover")
	pool.pendingWitness[2] = WitnessResponse{PeerID: "ordinary"}
	require.True(t, pool.needsArchive(), "the sidecar has not been applied")
	clock.Advance(2 * sidecarReportInterval)
	run()
	id, err = manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id)
	manager.Disconnected(ctx, id)
	require.NotContains(t, manager.Peers(), id, "the addressless archive must not occupy peer-store capacity")
	require.Empty(t, manager.TryDialNext())
}

func TestAppliedArchivePrefetchExtendsDemand(t *testing.T) {
	ctx := t.Context()
	pool, manager, archive := newArchiveSync(t)
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.segwit = true
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.Equal(t, archive, manager.TryDialNext())
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(ctx, archive.NodeID, nil)
	clock.Advance(sidecarReportInterval - time.Second)
	applier, wb, _ := newWitnessApplier(ctx, t)
	pool.applier = applier
	pool.pendingToApply[1] = BlockResponse{
		Height: 1, BlockBytes: wb.served, Commit: wb.commit, WitnessHeader: wb.block.WitnessPartSetHeader,
	}
	pool.pendingWitness[1] = WitnessResponse{PeerID: archive.NodeID, Witness: wb.sidecar}
	_, err := pool.applyBlock(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), pool.height)
	clock.Advance(2 * time.Second)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id)
}

func TestArchiveReleasedAfterOrdinarySidecarApplied(t *testing.T) {
	ctx := t.Context()
	pool, manager, archive := newArchiveSync(t)
	pool.segwit = true
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.Equal(t, archive, manager.TryDialNext())
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(ctx, archive.NodeID, nil)
	applier, wb, _ := newWitnessApplier(ctx, t)
	pool.applier = applier
	pool.pendingToApply[1] = BlockResponse{
		Height: 1, BlockBytes: wb.served, Commit: wb.commit, WitnessHeader: wb.block.WitnessPartSetHeader,
	}
	pool.pendingWitness[1] = WitnessResponse{PeerID: "ordinary", Witness: wb.sidecar}
	_, err := pool.applyBlock(ctx)
	require.NoError(t, err)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id)
}

func TestArchiveReleasedForPersistentArchive(t *testing.T) {
	ctx := t.Context()
	persistent := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	manager, archive := newArchivePeerManager(t, p2p.PeerManagerOptions{
		PersistentPeers: []types.NodeID{persistent.NodeID},
	})
	applier, wb, _ := newWitnessApplier(ctx, t)
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier,
		WithArchivePeers([]types.NodeID{archive.NodeID, persistent.NodeID}, manager))
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.segwit = true
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.Equal(t, archive, manager.TryDialNext())
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(ctx, archive.NodeID, nil)

	_, err := manager.Add(persistent)
	require.NoError(t, err)
	require.Equal(t, persistent, manager.TryDialNext())
	require.NoError(t, manager.Dialed(persistent))
	manager.Ready(ctx, persistent.NodeID, nil)
	holder := peerWithWitnessBase(persistent.NodeID, 1, 100, 1)
	pool.AddPeer(holder)
	require.False(t, pool.ordinaryPeer(holder), "persistent archives remain fallback sources")
	require.True(t, pool.needsArchive(), "allow the existing grace period")
	clock.Advance(sidecarReportInterval)
	require.False(t, pool.needsArchive(), "the persistent archive holds the sidecar")
	pool.pendingWitness[1] = WitnessResponse{PeerID: persistent.NodeID, Witness: wb.sidecar}
	require.False(t, pool.needsArchive(), "the pending sidecar has an independent source")
	pool.pendingToApply[1] = BlockResponse{
		Height: 1, BlockBytes: wb.served, Commit: wb.commit, WitnessHeader: wb.block.WitnessPartSetHeader,
	}
	_, err = pool.applyBlock(ctx)
	require.NoError(t, err)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id)
	require.Equal(t, p2p.PeerStatusUp, manager.Status(persistent.NodeID))
}

func TestArchiveReleasedForInboundArchive(t *testing.T) {
	ctx := t.Context()
	inbound := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	manager, archive := newArchivePeerManager(t, p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{inbound},
	})
	applier, wb, _ := newWitnessApplier(ctx, t)
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier,
		WithArchivePeers([]types.NodeID{archive.NodeID, inbound.NodeID}, manager))
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.segwit = true
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.NoError(t, manager.Accepted(inbound.NodeID))
	manager.Ready(ctx, inbound.NodeID, nil)
	pool.AddPeer(peerWithWitnessBase(inbound.NodeID, 1, 100, 2))
	require.Equal(t, archive, manager.TryDialNext(), "inbound peer lacks the needed sidecar")
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(ctx, archive.NodeID, nil)

	pool.AddPeer(peerWithWitnessBase(inbound.NodeID, 1, 101, 1))
	clock.Advance(sidecarReportInterval)
	require.False(t, pool.needsArchive(), "the inbound peer now covers the gap")
	pool.pendingWitness[1] = WitnessResponse{PeerID: inbound.NodeID, Witness: wb.sidecar}
	require.False(t, pool.needsArchive())
	pool.pendingToApply[1] = BlockResponse{
		Height: 1, BlockBytes: wb.served, Commit: wb.commit, WitnessHeader: wb.block.WitnessPartSetHeader,
	}
	_, err := pool.applyBlock(ctx)
	require.NoError(t, err)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id)
	require.Equal(t, p2p.PeerStatusUp, manager.Status(inbound.NodeID))
}

func TestArchiveUnavailableReport(t *testing.T) {
	t.Run("full", func(t *testing.T) { testArchiveUnavailableReport(t, 1) })
	t.Run("spare after release", func(t *testing.T) { testArchiveUnavailableReport(t, 2) })
}

func testArchiveUnavailableReport(t *testing.T, maxOutgoing uint16) {
	t.Helper()
	ctx := t.Context()
	manager, archive := newArchivePeerManager(t, p2p.PeerManagerOptions{
		MaxConnected: 2, MaxOutgoingConnections: maxOutgoing, MinRetryTime: time.Minute,
	})
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), nil,
		WithArchivePeers([]types.NodeID{archive.NodeID}, manager), WithPeerRotator(manager))
	var logs bytes.Buffer
	logger, err := log.NewLogger(config.DefaultLogLevel, &logs)
	require.NoError(t, err)
	pool.logger = logger
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.Equal(t, archive, manager.TryDialNext())
	require.NoError(t, manager.DialFailed(ctx, archive))
	if maxOutgoing > 1 {
		pool.releaseArchive()
	}
	ordinary := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	_, err = manager.Add(ordinary)
	require.NoError(t, err)
	require.NoError(t, manager.Dialed(manager.TryDialNext()))
	pool.AddPeer(peerWithWitnessBase(ordinary.NodeID, 1, 100, 2))
	clock.Advance(sidecarReportInterval)
	pool.reportUnavailableSidecar(1)
	require.Contains(t, logs.String(), "no connected peer reports holding the required sidecar")
	require.Contains(t, logs.String(), "witness-archive-peers")
	require.NotContains(t, logs.String(), "list archive nodes")
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, ordinary.NodeID, id)
}

func TestArchiveBlockedByReservedSlotStillRotatesInboundPeer(t *testing.T) {
	ctx := t.Context()
	persistent := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	inbound := types.NodeID(strings.Repeat("c", 40))
	manager, archive := newArchivePeerManager(t, p2p.PeerManagerOptions{
		PersistentPeers: []types.NodeID{persistent.NodeID},
		MaxConnected:    2, MaxOutgoingConnections: 1,
	})
	_, err := manager.Add(persistent)
	require.NoError(t, err)
	require.NoError(t, manager.Dialed(manager.TryDialNext()))
	require.NoError(t, manager.Accepted(inbound))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), nil,
		WithArchivePeers([]types.NodeID{archive.NodeID}, manager), WithPeerRotator(manager))
	for _, id := range []types.NodeID{persistent.NodeID, inbound} {
		manager.Ready(ctx, id, nil)
		pool.AddPeer(peerWithWitnessBase(id, 1, 100, 2))
	}
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, inbound, id)
	manager.Disconnected(ctx, id)
	require.Empty(t, manager.TryDialNext(), "the persistent peer still occupies the outgoing slot")
	manager.Disconnected(ctx, persistent.NodeID)
	require.Equal(t, persistent, manager.TryDialNext(), "the persistent peer reconnects first")
	require.NoError(t, manager.DialFailed(ctx, persistent))
	require.Equal(t, archive, manager.TryDialNext(), "the archive request remains pending")
}

func TestArchiveEarlyRequestKeepsRotationCadence(t *testing.T) {
	manager, archive := newArchivePeerManager(t, p2p.PeerManagerOptions{
		MaxConnected: 2, MaxOutgoingConnections: 1,
	})
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), nil,
		WithArchivePeers([]types.NodeID{archive.NodeID}, manager))
	var logs bytes.Buffer
	logger, err := log.NewLogger(config.DefaultLogLevel, &logs)
	require.NoError(t, err)
	manager.SetLogger(logger)
	ordinary := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	_, err = manager.Add(ordinary)
	require.NoError(t, err)
	require.NoError(t, manager.Dialed(manager.TryDialNext()))
	pool.AddPeer(peerWithWitnessBase(ordinary.NodeID, 1, 100, 2))
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.lastUnavailableReport = clock.Now()
	clock.Advance(sidecarReportInterval - time.Millisecond)
	pool.reportUnavailableSidecar(1)
	require.NotContains(t, logs.String(), "waiting for an outgoing slot")
	clock.Advance(time.Millisecond)
	pool.reportUnavailableSidecar(1)
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, ordinary.NodeID, id)
}

func TestArchiveWaitsForStatusBeforeRotation(t *testing.T) {
	pool, manager, archive := newArchiveSync(t)
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.Equal(t, archive, manager.TryDialNext())
	clock.Advance(sidecarReportInterval - time.Millisecond)
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(t.Context(), archive.NodeID, nil)
	clock.Advance(time.Millisecond)
	pool.reportUnavailableSidecar(1)
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "give the new connection a full interval for status")
	clock.Advance(sidecarReportInterval)
	pool.reportUnavailableSidecar(1)
	id, err = manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id, "a silent peer must eventually rotate")
}

func TestArchivePrefetchCannotKeepConnectionOpen(t *testing.T) {
	pool, manager, archive := newArchiveSync(t)
	clock := clockwork.NewFakeClock()
	pool.clock = clock
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.reportUnavailableSidecar(1)
	require.Equal(t, archive, manager.TryDialNext())
	require.NoError(t, manager.Dialed(archive))
	manager.Ready(t.Context(), archive.NodeID, nil)
	pool.advance(clock.Now(), 0)
	pool.pendingWitness[3] = WitnessResponse{PeerID: archive.NodeID}
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(t.Context()))
	id, err := manager.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id)
	clock.Advance(sidecarReportInterval)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(t.Context()))
	id, err = manager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id)
}

func TestArchiveDialEndsWithBlockSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pool, manager, _ := newArchiveSync(t)
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.wakeWitnessRequests()
	require.NoError(t, pool.Start(ctx))
	address, err := manager.DialNext(ctx)
	require.NoError(t, err)
	pool.Stop()
	pool.Wait()
	require.Error(t, manager.Dialed(address))
	require.Empty(t, manager.TryDialNext())
}

// A listed archive peer whose witness base is not the initial height is
// reported to the operator, once, after activation only.
func TestArchivePeerWithAnotherWitnessBaseIsReported(t *testing.T) {
	var logs bytes.Buffer
	logger, err := log.NewLogger(config.DefaultLogLevel, &logs)
	require.NoError(t, err)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier, WithLogger(logger),
		WithArchivePeers([]types.NodeID{"archive"}, nil))
	pool.initialHeight.Store(1)

	pool.AddPeer(peerWithWitnessBase("archive", 1, 100, 0))
	require.Empty(t, logs.String(), "nothing is reported before activation")

	pool.segwit = true
	pool.AddPeer(peerWithWitnessBase("archive", 1, 100, 5))
	pool.AddPeer(peerWithWitnessBase("archive", 1, 101, 5))
	pool.AddPeer(peerWithWitnessBase("archive", 1, 101, 1))
	require.Equal(t, 1, strings.Count(logs.String(), "witness-archive-peers"))
}

// A witness commitment the applier has not verified, which any peer can forge,
// never causes a report or a rotation.
func TestUnverifiedWitnessCommitmentCausesNoRotation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rotator := rotatorFunc(func(types.NodeID) bool {
		require.FailNow(t, "a peer was rotated out for an unverified commitment")
		return false
	})
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier, WithPeerRotator(rotator))
	pool.segwit = true
	pool.AddPeer(peerWithWitnessBase("pruned", 1, 10, 5))
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, false)

	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
}

// A NoWitnessResponse for a block not verified yet is not asked again before
// the block is verified, and hides nothing; once the applier verifies the block
// and needs its sidecar, the peer is asked again. A NoWitnessResponse for a
// verified block means the peer pruned it, and every lower sidecar too.
func TestPrefetchRefusalIsAskedAgainOnceVerified(t *testing.T) {
	ctx := context.Background()
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, resultCh := newWitnessPool(t, clientmocks.NewBlockClient(t), applier, log.NewNopLogger(),
		peerWithWitnessBase("archive", 1, 100, 1))
	pool.segwit = true
	pool.pendingToApply[1] = BlockResponse{PeerID: "block peer", Height: 1, Size: 1}
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)

	require.Equal(t, []int64{2}, pool.witnessHeights())
	peer, ok := pool.peerStore.reserveWitnessPeer(2, nil)
	require.True(t, ok)
	reqID, _ := pool.reserveWitnessRequest(2, peer.peerID, nil)
	resultCh <- witnessErrorResult(peer, 2, reqID, &client.ErrWitnessNotFound{Height: 2}, false)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	require.Empty(t, pool.witnessHeights(), "a refused prefetch is not repeated")
	require.True(t, pool.peerStore.HasWitnessPeer(2))
	archive, _ := pool.peerStore.Get("archive")
	require.Zero(t, archive.numPending)

	pool.advance(time.Now(), defaultPrecision)
	pool.markSidecarNeeded(pool.pendingToApply[2])
	require.Equal(t, []int64{2}, pool.witnessHeights(), "the verified block asks again")
	peer, ok = pool.peerStore.reserveWitnessPeer(2, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("archive"), peer.peerID)

	reqID, _ = pool.reserveWitnessRequest(2, peer.peerID, nil)
	resultCh <- witnessErrorResult(peer, 2, reqID, &client.ErrWitnessNotFound{Height: 2}, false)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.False(t, pool.peerStore.HasWitnessPeer(2), "a verified commitment the peer lacks")
	require.False(t, pool.peerStore.HasWitnessPeer(1))
}

// Sidecars requested ahead of the block to apply reserve the largest sidecar in
// force in the byte budget while in flight; the block to apply is always
// allowed.
func TestPrefetchedSidecarsStayWithinTheByteBudget(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier)
	pool.segwit = true
	pool.maxWitnessBytes = maxPendingApplyBytes / 4
	for height := int64(1); height <= 10; height++ {
		pool.pendingToApply[height] = pendingWitnessBlock(height, 1, false)
	}
	require.Equal(t, []int64{1, 2, 3, 4}, pool.witnessHeights(),
		"three reservations of a quarter fit beside the held blocks")

	_, limit1 := pool.reserveWitnessRequest(1, "a", nil)
	require.Equal(t, maxSidecarBytes, limit1, "the block to apply has no reservation")
	req2, limit2 := pool.reserveWitnessRequest(2, "a", nil)
	require.Equal(t, maxPendingApplyBytes/4, limit2)
	req3, limit3 := pool.reserveWitnessRequest(3, "a", nil)
	require.Equal(t, maxPendingApplyBytes/4, limit3)
	_, pendingBytes := pool.backlog()
	require.Equal(t, 10+2*maxPendingApplyBytes/4, pendingBytes, "reservations count against the backlog")
	require.Equal(t, []int64{4}, pool.witnessHeights())

	require.True(t, pool.addWitness(WitnessResponse{PeerID: "a", Height: 2, Witness: []byte{1}, requestID: req2}))
	pool.consumeWitnessError(context.Background(), &errWitnessFetch{
		peerID:    "a",
		height:    3,
		requestID: req3,
		err:       errors.New("failed"),
	})
	_, pendingBytes = pool.backlog()
	require.Equal(t, 11, pendingBytes, "a reservation ends with its request")
}

// A prefetched sidecar longer than its reservation is not held and not blamed:
// the parameters may allow it at its height. It is fetched again once its block
// is verified, without a reservation.
func TestPrefetchedSidecarAboveItsReservation(t *testing.T) {
	ctx := context.Background()
	blockClient := clientmocks.NewBlockClient(t) // no Send expectation: reporting the peer fails
	blockClient.On("GetWitness", mock.Anything, int64(2), types.NodeID("archive")).Once().
		Return(promise.New(func(resolve func(*bcproto.WitnessResponse), _ func(error)) {
			resolve(&bcproto.WitnessResponse{Height: 2, Witness: []byte{1, 2, 3}})
		}), nil)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
		peerWithWitnessBase("archive", 1, 100, 1))
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
	archive, _ := pool.peerStore.Get("archive")
	reqID, _ := pool.reserveWitnessRequest(2, archive.peerID, nil)

	res := witnessFetchJobHandler(blockClient, archive, 2, 2, reqID)(ctx)
	var wErr *errWitnessFetch
	require.ErrorAs(t, res.Err, &wErr)
	require.False(t, wErr.faulty)

	resultCh <- res
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.Empty(t, pool.pendingWitness)
	require.True(t, pool.pendingToApply[2].prefetchRefused)
	require.True(t, pool.peerStore.HasWitnessPeer(2))
}

// From activation a block whose field 6 does not decode as a witness part set
// header does not decode, so it is refused before it is processed.
func TestMalformedWitnessFieldRefusedFromActivation(t *testing.T) {
	for name, field := range malformedWitnessFields {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
			app := &processProposalRecorder{}
			applier, blockStore := newRealApplier(ctx, t, genDoc, app, enableWitnesses())
			wb := makeWitnessBlock(ctx, t, applier.State(), privVals[0], 1,
				types.NewCommit(0, 0, types.BlockID{}, nil, nil), []byte("witness"))
			served := append(slices.Clone(wb.served), field...)
			_, commit := commitBlock(ctx, t, applier.State(), privVals[0], wb.block,
				types.NewPartSetFromData(served, types.BlockPartSizeBytes))

			require.Error(t, applier.ApplyBytes(ctx, served, commit, wb.sidecar))
			require.Zero(t, blockStore.Height())
			require.Empty(t, app.requests)
		})
	}
}

// Removing a peer releases its in-flight witness requests and byte
// reservations, cancels its request contexts, wakes the witness scheduler, and
// preserves unrelated live requests on other peers.
func TestRemovePeerReleasesWitnessRequestReservationAndWakesScheduler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier, WithClock(clockwork.NewFakeClock()))
	pool.segwit = true
	pool.maxWitnessBytes = maxPendingApplyBytes / 2
	pool.AddPeer(peerWithWitnessBase("peer-a", 1, 10, 1))
	pool.AddPeer(peerWithWitnessBase("peer-b", 1, 10, 1))
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, true)
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
	pool.pendingToApply[3] = pendingWitnessBlock(3, 1, false)

	ctxA1, cancelA1 := context.WithCancel(ctx)
	defer cancelA1()
	ctxA2, cancelA2 := context.WithCancel(ctx)
	defer cancelA2()
	ctxB3, cancelB3 := context.WithCancel(ctx)
	defer cancelB3()

	pool.reserveWitnessRequest(1, "peer-a", cancelA1)
	_, resA2 := pool.reserveWitnessRequest(2, "peer-a", cancelA2)
	reqB3, resB3 := pool.reserveWitnessRequest(3, "peer-b", cancelB3)
	require.Equal(t, maxSidecarBytes, resA2)
	require.Equal(t, maxSidecarBytes, resB3)

	// Drain any earlier wakeup so RemovePeer itself must signal witnessWake.
	select {
	case <-pool.witnessWake:
	default:
	}

	pool.RemovePeer("peer-a")

	require.ErrorIs(t, ctxA1.Err(), context.Canceled, "height 1 request for dropped peer must be canceled")
	require.ErrorIs(t, ctxA2.Err(), context.Canceled, "height 2 request for dropped peer must be canceled")
	require.NoError(t, ctxB3.Err(), "unrelated live request on peer-b must not be canceled")

	require.NotContains(t, pool.witnessInFlight, int64(1))
	require.NotContains(t, pool.witnessInFlight, int64(2))
	require.NotContains(t, pool.witnessReserved, int64(2))
	require.Equal(t, reqB3, pool.witnessInFlight[3].id)
	require.Equal(t, types.NodeID("peer-b"), pool.witnessInFlight[3].peerID)
	require.Equal(t, resB3, pool.witnessReserved[3])

	_, pendingBytes := pool.backlog()
	require.Equal(t, 3+resB3, pendingBytes, "dropped peer's reservation is freed while peer-b's stays")
	require.Equal(t, []int64{1, 2}, pool.witnessHeights(), "released heights become eligible immediately")

	select {
	case <-pool.witnessWake:
	default:
		require.FailNow(t, "RemovePeer did not wake the witness request scheduler")
	}
}

// Stale worker completions from a released witness assignment are fenced by
// assignment identity: they never clear a live replacement request or its
// reservation, never populate pendingWitness, and never mutate peer accounting
// or evict a reconnected peer.
func TestStaleWitnessCompletionsAreFencedByAssignmentIdentity(t *testing.T) {
	t.Run("stale errors preserve replacement peer assignment", func(t *testing.T) {
		testCases := []struct {
			name   string
			err    error
			faulty bool
		}{
			{name: "canceled", err: context.Canceled},
			{name: "timeout", err: client.ErrPeerNotResponded},
			{name: "not found", err: &client.ErrWitnessNotFound{Height: 2}},
			{name: "above reservation", err: errSidecarAboveReservation},
			{name: "faulty", err: errors.New("malformed"), faulty: true},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				blockClient := clientmocks.NewBlockClient(t) // strict mock: no PeerError Send expected
				applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
				pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
					peerWithWitnessBase("peer-a", 1, 100, 1),
				)
				pool.segwit = true
				pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
				require.Equal(t, []int64{2}, pool.witnessHeights())

				peerA, ok := pool.peerStore.reserveWitnessPeer(2, nil)
				require.True(t, ok)
				require.Equal(t, types.NodeID("peer-a"), peerA.peerID)
				reqA, _ := pool.reserveWitnessRequest(2, peerA.peerID, nil)

				pool.AddPeer(peerWithWitnessBase("peer-b", 1, 100, 1))
				pool.RemovePeer("peer-a")

				peerB, ok := pool.peerStore.reserveWitnessPeer(2, nil)
				require.True(t, ok)
				require.Equal(t, types.NodeID("peer-b"), peerB.peerID)
				reqB, resB := pool.reserveWitnessRequest(2, peerB.peerID, nil)
				require.NotEqual(t, reqA, reqB)

				resultCh <- witnessErrorResult(peerA, 2, reqA, tc.err, tc.faulty)
				require.NoError(t, pool.consumeJobResult(ctx, ctx))

				require.Equal(t, reqB, pool.witnessInFlight[2].id)
				require.Equal(t, types.NodeID("peer-b"), pool.witnessInFlight[2].peerID)
				require.Equal(t, resB, pool.witnessReserved[2])
				require.False(t, pool.pendingToApply[2].prefetchRefused)
				storedB, found := pool.peerStore.Get("peer-b")
				require.True(t, found)
				require.Equal(t, int32(1), storedB.numPending)
				require.Zero(t, storedB.numFailures)
				require.Zero(t, storedB.witnessMissingThrough)

				resultCh <- workerpool.Result{Value: &WitnessResponse{
					PeerID:    "peer-b",
					Height:    2,
					Witness:   []byte("live"),
					requestID: reqB,
				}}
				require.NoError(t, pool.consumeJobResult(ctx, ctx))
				require.Empty(t, pool.witnessInFlight)
				require.Empty(t, pool.witnessReserved)
				require.Equal(t, []byte("live"), pool.pendingWitness[2].Witness)
				storedB, found = pool.peerStore.Get("peer-b")
				require.True(t, found)
				require.Zero(t, storedB.numPending)
			})
		}
	})

	t.Run("stale response preserves replacement peer assignment", func(t *testing.T) {
		ctx := context.Background()
		applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
		pool, resultCh := newWitnessPool(t, clientmocks.NewBlockClient(t), applier, log.NewNopLogger(),
			peerWithWitnessBase("peer-a", 1, 100, 1),
			peerWithWitnessBase("peer-b", 1, 100, 1),
		)
		pool.segwit = true
		pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
		require.Equal(t, []int64{2}, pool.witnessHeights())

		reqA, _ := pool.reserveWitnessRequest(2, "peer-a", nil)
		pool.RemovePeer("peer-a")

		peerB, ok := pool.peerStore.reserveWitnessPeer(2, nil)
		require.True(t, ok)
		require.Equal(t, types.NodeID("peer-b"), peerB.peerID)
		reqB, resB := pool.reserveWitnessRequest(2, peerB.peerID, nil)

		resultCh <- workerpool.Result{Value: &WitnessResponse{
			PeerID:    "peer-a",
			Height:    2,
			Witness:   []byte("stale"),
			requestID: reqA,
		}}
		require.NoError(t, pool.consumeJobResult(ctx, ctx))

		require.Empty(t, pool.pendingWitness)
		require.Equal(t, reqB, pool.witnessInFlight[2].id)
		require.Equal(t, types.NodeID("peer-b"), pool.witnessInFlight[2].peerID)
		require.Equal(t, resB, pool.witnessReserved[2])
		storedB, found := pool.peerStore.Get("peer-b")
		require.True(t, found)
		require.Equal(t, int32(1), storedB.numPending)

		resultCh <- workerpool.Result{Value: &WitnessResponse{
			PeerID:    "peer-b",
			Height:    2,
			Witness:   []byte("fresh"),
			requestID: reqB,
		}}
		require.NoError(t, pool.consumeJobResult(ctx, ctx))
		require.Equal(t, []byte("fresh"), pool.pendingWitness[2].Witness)
		require.Equal(t, types.NodeID("peer-b"), pool.pendingWitness[2].PeerID)
	})

	t.Run("stale completions do not corrupt same reconnected peer", func(t *testing.T) {
		ctx := context.Background()
		blockClient := clientmocks.NewBlockClient(t) // strict mock: no PeerError Send expected
		applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
		pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
			peerWithWitnessBase("peer-a", 1, 100, 1),
		)
		pool.segwit = true
		pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)
		pool.pendingToApply[3] = pendingWitnessBlock(3, 1, false)
		require.Equal(t, []int64{2, 3}, pool.witnessHeights())

		stalePeer, ok := pool.peerStore.reserveWitnessPeer(2, nil)
		require.True(t, ok)
		reqOld, _ := pool.reserveWitnessRequest(2, stalePeer.peerID, nil)

		pool.RemovePeer("peer-a")
		pool.AddPeer(peerWithWitnessBase("peer-a", 1, 100, 1))

		reconnected, ok := pool.peerStore.reserveWitnessPeer(2, nil)
		require.True(t, ok)
		reqNew, resNew := pool.reserveWitnessRequest(2, reconnected.peerID, nil)
		require.NotEqual(t, reqOld, reqNew)
		_, ok = pool.peerStore.reserveWitnessPeer(3, nil)
		require.True(t, ok)
		reqOther, resOther := pool.reserveWitnessRequest(3, reconnected.peerID, nil)

		// Deliver stale faulty error and stale response carrying the old assignment ID.
		resultCh <- witnessErrorResult(stalePeer, 2, reqOld, errors.New("stale malformed"), true)
		require.NoError(t, pool.consumeJobResult(ctx, ctx))
		resultCh <- witnessErrorResult(stalePeer, 2, reqOld, &client.ErrWitnessNotFound{Height: 2}, false)
		require.NoError(t, pool.consumeJobResult(ctx, ctx))
		resultCh <- workerpool.Result{Value: &WitnessResponse{
			PeerID:    "peer-a",
			Height:    2,
			Witness:   []byte("stale"),
			requestID: reqOld,
		}}
		require.NoError(t, pool.consumeJobResult(ctx, ctx))

		storedA, found := pool.peerStore.Get("peer-a")
		require.True(t, found, "reconnected peer must not be evicted by stale completion")
		require.Equal(t, int32(2), storedA.numPending)
		require.Zero(t, storedA.numFailures)
		require.Zero(t, storedA.witnessMissingThrough)
		require.Equal(t, reqNew, pool.witnessInFlight[2].id)
		require.Equal(t, resNew, pool.witnessReserved[2])
		require.Equal(t, reqOther, pool.witnessInFlight[3].id)
		require.Equal(t, resOther, pool.witnessReserved[3])
		require.Empty(t, pool.pendingWitness)
		require.False(t, pool.pendingToApply[2].prefetchRefused)

		resultCh <- workerpool.Result{Value: &WitnessResponse{
			PeerID:    "peer-a",
			Height:    2,
			Witness:   []byte("reconnected-live"),
			requestID: reqNew,
		}}
		require.NoError(t, pool.consumeJobResult(ctx, ctx))
		require.Equal(t, []byte("reconnected-live"), pool.pendingWitness[2].Witness)
		require.Equal(t, reqOther, pool.witnessInFlight[3].id)
		require.Equal(t, resOther, pool.witnessReserved[3])
	})
}

// End-to-end local scheduler test: disconnecting a peer with an in-flight
// witness request cancels its worker, wakes the witness scheduler without
// waiting for the fallback timer, lets another eligible peer complete the
// height, fences the stale canceled worker completion, and preserves an
// unrelated live witness request on another peer.
func TestRemovePeerWitnessFailoverPreservesUnrelatedLiveRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	applier, wb, _ := newWitnessApplier(ctx, t)
	blockClient := clientmocks.NewBlockClient(t)

	peerAStarted := make(chan struct{})
	peerACanceled := make(chan struct{})
	peerBStarted := make(chan struct{})
	peerCStarted := make(chan struct{})
	peerCRelease := make(chan struct{})
	peerCCtxCh := make(chan context.Context, 1)

	blockClient.On("GetWitness", mock.Anything, int64(1), types.NodeID("peer-a")).Once().
		Return(func(reqCtx context.Context, _ int64, _ types.NodeID) *promise.Promise[*bcproto.WitnessResponse] {
			close(peerAStarted)
			return promise.New(func(_ func(*bcproto.WitnessResponse), reject func(error)) {
				<-reqCtx.Done()
				close(peerACanceled)
				reject(reqCtx.Err())
			})
		}, nil)
	blockClient.On("GetWitness", mock.Anything, int64(1), types.NodeID("peer-b")).Once().
		Return(func(_ context.Context, _ int64, _ types.NodeID) *promise.Promise[*bcproto.WitnessResponse] {
			close(peerBStarted)
			return promise.New(func(resolve func(*bcproto.WitnessResponse), _ func(error)) {
				resolve(&bcproto.WitnessResponse{Height: 1, Witness: wb.sidecar})
			})
		}, nil)
	blockClient.On("GetWitness", mock.Anything, int64(3), types.NodeID("peer-c")).Once().
		Return(func(reqCtx context.Context, _ int64, _ types.NodeID) *promise.Promise[*bcproto.WitnessResponse] {
			peerCCtxCh <- reqCtx
			close(peerCStarted)
			return promise.New(func(resolve func(*bcproto.WitnessResponse), reject func(error)) {
				select {
				case <-reqCtx.Done():
					reject(reqCtx.Err())
				case <-peerCRelease:
					resolve(&bcproto.WitnessResponse{Height: 3, Witness: []byte("sidecar-3")})
				}
			})
		}, nil)

	wp := workerpool.New(4)
	pool := NewSynchronizer(1, blockClient, applier,
		WithClock(clockwork.NewFakeClock()),
		WithWorkerPool(wp),
	)
	pool.segwit = true
	pool.maxWitnessBytes = testMaxWitnessBytes
	wp.Run(ctx)
	t.Cleanup(func() {
		cancel()
		wp.Stop(context.Background())
	})

	resp1, err := BlockResponseFromProto(&bcproto.BlockResponse{Block: wb.served, Commit: wb.commit.ToProto()}, "block-peer")
	require.NoError(t, err)
	require.NoError(t, pool.addBlock(*resp1))
	pool.AddPeer(peerWithWitnessBase("peer-a", 1, 2, 1))

	// Schedule height 1 on peer-a.
	require.NoError(t, pool.produceWitnessJobs(ctx))
	select {
	case <-peerAStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "peer-a witness request did not start")
	}

	// Schedule an unrelated prefetch at height 3 on peer-c (witnessBase 3 cannot serve height 1).
	pool.AddPeer(peerWithWitnessBase("peer-c", 1, 10, 3))
	pool.mtx.Lock()
	pool.pendingToApply[3] = pendingWitnessBlock(3, 1, false)
	pool.mtx.Unlock()
	pool.wakeWitnessRequests()
	require.NoError(t, pool.produceWitnessJobs(ctx))
	select {
	case <-peerCStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "peer-c witness request did not start")
	}
	peerCCtx := <-peerCCtxCh

	// Add eligible fallback peer-b for height 1 and drain any pending wakeup.
	pool.AddPeer(peerWithWitnessBase("peer-b", 1, 2, 1))
	select {
	case <-pool.witnessWake:
	default:
	}

	// Disconnect peer-a: its request cancels, height 1 releases, witnessWake fires,
	// and peer-c's height 3 request stays live.
	pool.RemovePeer("peer-a")
	select {
	case <-peerACanceled:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "peer-a witness request context was not canceled on disconnect")
	}
	select {
	case <-peerCCtx.Done():
		require.FailNow(t, "unrelated live request on peer-c was canceled")
	default:
	}

	// Scheduler wakes immediately from RemovePeer's signal (fake clock is frozen).
	require.NoError(t, pool.produceWitnessJobs(ctx))
	select {
	case <-peerBStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "peer-b did not receive reassigned witness request")
	}

	// Consume both peer-a's stale canceled error and peer-b's live sidecar in either order.
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	require.Equal(t, int64(1), applier.store.Height())
	height, inProgress := pool.GetStatus()
	require.Equal(t, int64(2), height)
	require.Equal(t, int32(1), inProgress, "only peer-c's live request remains in progress")
	pool.mtx.RLock()
	require.Contains(t, pool.witnessInFlight, int64(3))
	require.Equal(t, types.NodeID("peer-c"), pool.witnessInFlight[3].peerID)
	require.Equal(t, testMaxWitnessBytes, pool.witnessReserved[3])
	pool.mtx.RUnlock()

	// Release peer-c's live request and verify it completes cleanly.
	close(peerCRelease)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	_, inProgress = pool.GetStatus()
	require.Zero(t, inProgress)
	pool.mtx.RLock()
	require.Empty(t, pool.witnessInFlight)
	require.Empty(t, pool.witnessReserved)
	require.Equal(t, []byte("sidecar-3"), pool.pendingWitness[3].Witness)
	require.Equal(t, types.NodeID("peer-c"), pool.pendingWitness[3].PeerID)
	pool.mtx.RUnlock()
}

// A verified block awaiting its sidecar survives peer rotation disconnecting
// its provider through RemovePeer, while unverified blocks from that provider
// are still removed and requeued; sync continues beyond syncTimeout and applies
// the surviving block once another peer supplies its sidecar.
func TestVerifiedBlockAwaitingSidecarSurvivesProviderRotation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	applier, wb, _ := newWitnessApplier(ctx, t)
	blockClient := clientmocks.NewBlockClient(t)
	clock := clockwork.NewFakeClock()

	const (
		providerID types.NodeID = "provider"
		archiveID  types.NodeID = "archive"
	)

	archiveStarted := make(chan struct{})
	blockClient.On("GetWitness", mock.Anything, int64(1), archiveID).Once().
		Return(func(_ context.Context, _ int64, _ types.NodeID) *promise.Promise[*bcproto.WitnessResponse] {
			close(archiveStarted)
			return promise.New(func(resolve func(*bcproto.WitnessResponse), _ func(error)) {
				resolve(&bcproto.WitnessResponse{Height: 1, Witness: wb.sidecar})
			})
		}, nil)

	wp := workerpool.New(2)
	var pool *Synchronizer
	var rotated []types.NodeID
	rotator := rotatorFunc(func(peerID types.NodeID) bool {
		rotated = append(rotated, peerID)
		pool.RemovePeer(peerID)
		return true
	})

	pool = NewSynchronizer(1, blockClient, applier,
		WithClock(clock),
		WithWorkerPool(wp),
		WithPeerRotator(rotator),
	)
	pool.segwit = true
	pool.maxWitnessBytes = testMaxWitnessBytes
	pool.lastAdvance = clock.Now()
	pool.lastBlockTime = clock.Now().Add(-2 * staleBlockAge)
	pool.precision = applier.State().ConsensusParams.Synchrony.SynchronyParamsOrDefaults().Precision
	wp.Run(ctx)

	waitDone := make(chan bool, 1)
	waitFinished := make(chan struct{})
	go func() {
		defer close(waitFinished)
		caughtUp, _ := pool.WaitForSync(ctx)
		waitDone <- caughtUp
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 1))
	t.Cleanup(func() {
		cancel()
		wp.Stop(context.Background())
		<-waitFinished
	})

	// Provider holds blocks 1..10 but pruned sidecars below height 5.
	pool.AddPeer(peerWithWitnessBase(providerID, 1, 10, 5))

	resp1, err := BlockResponseFromProto(&bcproto.BlockResponse{
		Block:  wb.served,
		Commit: wb.commit.ToProto(),
	}, providerID)
	require.NoError(t, err)
	require.NoError(t, pool.addBlock(BlockResponse{
		PeerID: providerID,
		Height: 2,
		Size:   1,
	}))

	// Deliver block 1 through the normal result path so the applier verifies it
	// and marks it awaiting its sidecar.
	pool.jobProgressCounter.Add(1)
	require.NoError(t, wp.Send(ctx, workerpool.NewJob(func(context.Context) workerpool.Result {
		return workerpool.Result{Value: resp1}
	})))
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.Zero(t, applier.store.Height())
	require.True(t, pool.awaitsSidecar(1), "applier must verify block 1 and mark it awaiting its sidecar")

	// Witness scheduler wakes from markSidecarNeeded and rotates out provider
	// through the real RemovePeer path.
	require.NoError(t, pool.produceWitnessJobs(ctx))
	require.Equal(t, []types.NodeID{providerID}, rotated)
	_, providerPresent := pool.peerStore.Get(providerID)
	require.False(t, providerPresent, "rotated provider must be removed from peer store")

	pool.mtx.RLock()
	kept, ok := pool.pendingToApply[1]
	_, unverifiedStillPending := pool.pendingToApply[2]
	pool.mtx.RUnlock()
	require.True(t, ok, "verified block awaiting its sidecar must survive provider removal")
	require.True(t, kept.sidecarNeeded)
	require.False(t, unverifiedStillPending, "unverified block from removed provider must be dropped")

	pool.jobGen.mtx.RLock()
	pushedBack := slices.Clone(pool.jobGen.pushedBack)
	pool.jobGen.mtx.RUnlock()
	require.Equal(t, []int64{2}, pushedBack, "only unverified height 2 must be requeued")
	require.True(t, pool.awaitsSidecar(1))
	require.Equal(t, []int64{1}, pool.witnessHeights())

	// Advance the mock clock past syncTimeout with no connected peers: sync must
	// keep waiting for the sidecar instead of handing over with nothing to fetch.
	for elapsed := time.Duration(0); elapsed <= syncTimeout+5*time.Second; elapsed += time.Second {
		select {
		case caughtUp := <-waitDone:
			require.FailNowf(t, "WaitForSync ended prematurely",
				"ended after %s (caughtUp=%v) while awaiting sidecar after provider rotation", elapsed, caughtUp)
		default:
		}
		clock.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	select {
	case caughtUp := <-waitDone:
		require.FailNowf(t, "WaitForSync ended prematurely",
			"ended (caughtUp=%v) while awaiting sidecar after provider rotation", caughtUp)
	default:
	}
	st := pool.stallSnapshot()
	require.True(t, st.awaitingSidecar)
	require.False(t, st.hasPeers)
	require.Greater(t, st.stalledFor, syncTimeout)

	// Another peer connects holding the sidecar for height 1 and supplies it.
	pool.AddPeer(peerWithWitnessBase(archiveID, 1, 2, 1))
	prodErr := make(chan error, 1)
	go func() {
		prodErr <- pool.produceWitnessJobs(ctx)
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 2))
	clock.Advance(time.Second)
	require.NoError(t, <-prodErr)

	select {
	case <-archiveStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "archive peer did not receive sidecar request")
	}

	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.Equal(t, int64(1), applier.store.Height())
	require.Equal(t, wb.sidecar, applier.store.LoadWitnessData(1))
	height, _ := pool.GetStatus()
	require.Equal(t, int64(2), height)

	clock.Advance(time.Second)
	select {
	case caughtUp := <-waitDone:
		require.True(t, caughtUp)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "WaitForSync did not complete after applying the surviving block")
	}
}

// Near the tip, WaitForSync still hands over to consensus after tipGrace even
// when a verified block survived provider rotation and awaits its sidecar.
func TestWaitForSyncHandsOverAtTipWhileAwaitingSidecarAfterProviderRotation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	applier, wb, _ := newWitnessApplier(ctx, t)
	blockClient := clientmocks.NewBlockClient(t)
	clock := clockwork.NewFakeClock()

	const providerID types.NodeID = "provider"

	wp := workerpool.New(1)
	var pool *Synchronizer
	rotator := rotatorFunc(func(peerID types.NodeID) bool {
		pool.RemovePeer(peerID)
		return true
	})
	pool = NewSynchronizer(1, blockClient, applier,
		WithClock(clock),
		WithWorkerPool(wp),
		WithPeerRotator(rotator),
	)
	pool.segwit = true
	pool.maxWitnessBytes = testMaxWitnessBytes
	pool.lastAdvance = clock.Now()
	pool.lastBlockTime = clock.Now()
	pool.precision = applier.State().ConsensusParams.Synchrony.SynchronyParamsOrDefaults().Precision
	wp.Run(ctx)

	waitDone := make(chan bool, 1)
	waitFinished := make(chan struct{})
	go func() {
		defer close(waitFinished)
		caughtUp, _ := pool.WaitForSync(ctx)
		waitDone <- caughtUp
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 1))
	t.Cleanup(func() {
		cancel()
		wp.Stop(context.Background())
		<-waitFinished
	})

	pool.AddPeer(peerWithWitnessBase(providerID, 1, 10, 5))
	resp1, err := BlockResponseFromProto(&bcproto.BlockResponse{
		Block:  wb.served,
		Commit: wb.commit.ToProto(),
	}, providerID)
	require.NoError(t, err)
	pool.jobProgressCounter.Add(1)
	require.NoError(t, wp.Send(ctx, workerpool.NewJob(func(context.Context) workerpool.Result {
		return workerpool.Result{Value: resp1}
	})))
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.True(t, pool.awaitsSidecar(1))

	require.NoError(t, pool.produceWitnessJobs(ctx))
	require.True(t, pool.awaitsSidecar(1), "verified block must survive provider rotation")

	var (
		ended    bool
		caughtUp bool
		elapsed  time.Duration
	)
	for ; elapsed <= tipGrace+5*time.Second; elapsed += time.Second {
		select {
		case caughtUp = <-waitDone:
			ended = true
		default:
		}
		if ended {
			break
		}
		clock.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	if !ended {
		select {
		case caughtUp = <-waitDone:
			ended = true
		case <-time.After(2 * time.Second):
		}
	}
	require.True(t, ended, "WaitForSync must still hand over near tip after tipGrace")
	require.False(t, caughtUp)
	require.Greater(t, elapsed, tipGrace, "must not terminate early on stopNothingToFetch before tipGrace")
}

// If a verified block that survived its provider disconnecting later fails
// commit-extension verification once its sidecar arrives, it is dropped and
// requeued rather than wedging block sync.
func TestVerifiedBlockFailedCommitExtensionsIsDroppedAndRequeued(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	realApplier, wb, _ := newWitnessApplier(ctx, t)
	state := realApplier.State()
	exec := mocks.NewExecutor(t)
	blockStore := mocks.NewBlockStore(t)
	exec.On("VerifyCommit", state, mock.Anything, int64(1), mock.Anything).Twice().Return(types.VerifiedCommit{}, nil)
	exec.On("ValidateBlock", mock.Anything, state, mock.Anything, types.VerifiedCommit{}).Twice().Return(nil)
	exec.On("ProcessProposal", mock.Anything, mock.Anything, mock.Anything, wb.commit.Round, state, true, types.VerifiedCommit{}).
		Once().Return(processedState(state, wb.block, wb.commit.Round), nil)
	exec.On("VerifyVoteExtension", mock.Anything, mock.Anything).Once().Return(errors.New("invalid vote extension"))

	applier := newBlockApplier(exec, blockStore, applierWithState(state))
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("Send", mock.Anything, mock.MatchedBy(func(peerErr p2p.PeerError) bool {
		return peerErr.NodeID == "provider" && errors.Is(peerErr.Err, sm.ErrCommitExtensionsRejected)
	})).Once().Return(nil)

	pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
		peerWithWitnessBase("provider", 1, 10, 5),
		peerWithWitnessBase("archive", 1, 10, 1),
	)

	resp1, err := BlockResponseFromProto(&bcproto.BlockResponse{
		Block:  wb.served,
		Commit: wb.commit.ToProto(),
	}, "provider")
	require.NoError(t, err)
	resultCh <- workerpool.Result{Value: resp1}
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.True(t, pool.awaitsSidecar(1))

	// Provider disconnects while block 1 awaits its sidecar: block 1 survives.
	pool.RemovePeer("provider")
	require.Contains(t, pool.pendingToApply, int64(1))
	require.Empty(t, pool.jobGen.pushedBack)

	// Archive supplies the valid sidecar; VerifyCommitExtensions fails and drops block 1.
	reqID, _ := pool.reserveWitnessRequest(1, "archive", nil)
	resultCh <- workerpool.Result{Value: &WitnessResponse{
		PeerID:    "archive",
		Height:    1,
		Witness:   wb.sidecar,
		requestID: reqID,
	}}
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	require.NotContains(t, pool.pendingToApply, int64(1), "failing block must be dropped")
	require.Equal(t, []int64{1}, pool.jobGen.pushedBack, "failing block height must be requeued")
}
