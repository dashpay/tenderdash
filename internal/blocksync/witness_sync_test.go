package blocksync

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/promise"
	"github.com/dashpay/tenderdash/libs/workerpool"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const testMaxWitnessBytes = 1 << 20

// enableWitnesses puts CONSENSUS_VERSION_3 in force with witnesses allowed.
func enableWitnesses(t *testing.T) func(*sm.State) {
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	return func(state *sm.State) {
		zero := uint64(0)
		state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
		state.ConsensusParams.Validator.VotingPowerThreshold = &zero
		state.ConsensusParams.Timeout.ProposerHeartbeat, state.ConsensusParams.Timeout.ProposerSilence =
			2*time.Second, 9*time.Second
		state.ConsensusParams.Block.MaxWitnessBytes = testMaxWitnessBytes
	}
}

// witnessEnvelope returns a version-1 envelope that commits to witness.
func witnessEnvelope(witness []byte) types.Tx {
	hash := sha256.Sum256(witness)
	tx := append([]byte{types.EnvelopeMarker, types.EnvelopeVersion1}, hash[:]...)
	return append(tx, "body"...)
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
	block := state.MakeBlock(height, types.Txs{witnessEnvelope(witness), types.Tx("plain")}, lastCommit, nil,
		proposer.ProTxHash, 0)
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
	applier, _ := newRealApplier(ctx, t, genDoc, app, enableWitnesses(t))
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
	blockClient.On("Send", mock.Anything, mock.MatchedBy(func(peerErr p2p.PeerError) bool {
		return peerErr.NodeID == "bad" && errors.Is(peerErr.Err, errWrongSidecar)
	})).Once().Return(nil)

	resultCh <- workerpool.Result{Value: &WitnessResponse{
		PeerID:  "bad",
		Height:  1,
		Witness: types.WitnessData{[]byte("other"), nil}.Encode(),
	}}
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	require.Zero(t, applier.store.Height())
	require.Contains(t, pool.pendingToApply, int64(1), "the block is not the peer's fault")
	require.Empty(t, pool.pendingWitness)
	_, found := pool.peerStore.Get("bad")
	require.False(t, found)
	require.Equal(t, []int64{1}, pool.witnessHeights())
	peer, ok := pool.peerStore.reserveWitnessPeer(1, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("good"), peer.peerID)

	resultCh <- workerpool.Result{Value: &WitnessResponse{PeerID: "good", Height: 1, Witness: wb.sidecar}}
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

	pool.witnessInFlight[1] = true
	require.Empty(t, pool.witnessHeights(), "one request per height")
	pool.witnessInFlight[1] = false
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
	pool.witnessInFlight[1] = true

	resultCh <- witnessErrorResult(PeerData{peerID: "a"}, 1, &client.ErrWitnessNotFound{Height: 1}, false)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	_, found := pool.peerStore.Get("a")
	require.True(t, found)
	require.Equal(t, []int64{1}, pool.witnessHeights())
	peer, ok := pool.peerStore.reserveWitnessPeer(1, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("b"), peer.peerID)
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
			res := witnessFetchJobHandler(blockClient, newPeerData("peer", 1, 10), 7, maxSidecarBytes)(context.Background())
			if !tc.faulty {
				require.NoError(t, res.Err)
				require.Equal(t, &WitnessResponse{PeerID: "peer", Height: 7, Witness: []byte{1}}, res.Value)
				return
			}
			var wErr *errWitnessFetch
			require.ErrorAs(t, res.Err, &wErr)
			require.True(t, wErr.faulty)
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

	resultCh <- witnessErrorResult(PeerData{peerID: "a"}, 1, errors.New("other height"), true)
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

// A height whose sidecar no peer serves does not end block sync, however long
// it waits and whatever peers advertise.
func (suite *SynchronizerTestSuite) TestWaitForSyncKeepsSyncingWhileASidecarIsMissing() {
	for name, peers := range map[string][]PeerData{
		"block servable":   {newPeerData("peer in range", 1, 100+maxCatchupGap)},
		"nothing to fetch": nil,
	} {
		suite.Run(name, func() {
			const height = int64(100)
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

// The witness of a block pending above the height to apply comes back with the
// sidecar's peer; a straggler for an applied height is dropped.
func TestAddWitness(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(5, clientmocks.NewBlockClient(t), applier)
	pool.witnessInFlight[4] = true
	pool.witnessInFlight[6] = true

	pool.addWitness(WitnessResponse{PeerID: "a", Height: 4, Witness: []byte{1}})
	pool.addWitness(WitnessResponse{PeerID: "a", Height: 6, Witness: []byte{1}})
	pool.addWitness(WitnessResponse{PeerID: "b", Height: 6, Witness: []byte{2}})

	require.Equal(t, map[int64]WitnessResponse{6: {PeerID: "a", Height: 6, Witness: []byte{1}}}, pool.pendingWitness)
	require.Empty(t, pool.witnessInFlight)
	_, pendingBytes := pool.backlog()
	require.Equal(t, 1, pendingBytes, "sidecars count against the backlog")

	pool.RemovePeer("a")
	require.Empty(t, pool.pendingWitness)
}

// rotatorFunc is a PeerRotator.
type rotatorFunc func(peerID types.NodeID) bool

func (f rotatorFunc) RotatePeer(peerID types.NodeID) bool { return f(peerID) }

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

// A listed archive peer whose witness base is the initial height is preferred
// for history; one with another witness base is not.
func TestArchivePeerPreferredForHistory(t *testing.T) {
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier, WithArchivePeers([]types.NodeID{"archive", "partial"}))
	pool.initialHeight.Store(1)
	for _, peer := range []PeerData{
		peerWithWitnessBase("other", 1, 100, 1),
		peerWithWitnessBase("partial", 1, 100, 5),
		peerWithWitnessBase("archive", 1, 100, 1),
	} {
		pool.AddPeer(peer)
	}
	for range 5 {
		peer, ok := pool.peerStore.reserveWitnessPeer(10, pool.preferredForHistory)
		require.True(t, ok)
		require.Equal(t, types.NodeID("archive"), peer.peerID)
		pool.peerStore.Update(peer.peerID, AddNumPending(-1))
	}
	pool.peerStore.Delete("archive")
	peer, ok := pool.peerStore.reserveWitnessPeer(10, pool.preferredForHistory)
	require.True(t, ok)
	require.Contains(t, []types.NodeID{"other", "partial"}, peer.peerID)
}

// A listed archive peer whose witness base is not the initial height is
// reported to the operator, once, after activation only.
func TestArchivePeerWithAnotherWitnessBaseIsReported(t *testing.T) {
	var logs bytes.Buffer
	logger, err := log.NewLogger(config.DefaultLogLevel, &logs)
	require.NoError(t, err)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool := NewSynchronizer(1, clientmocks.NewBlockClient(t), applier, WithLogger(logger),
		WithArchivePeers([]types.NodeID{"archive"}))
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
	pool.setWitnessInFlight(2, true)
	resultCh <- witnessErrorResult(peer, 2, &client.ErrWitnessNotFound{Height: 2}, false)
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

	pool.setWitnessInFlight(2, true)
	resultCh <- witnessErrorResult(peer, 2, &client.ErrWitnessNotFound{Height: 2}, false)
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

	require.Equal(t, maxSidecarBytes, pool.reserveWitnessRequest(1), "the block to apply has no reservation")
	require.Equal(t, maxPendingApplyBytes/4, pool.reserveWitnessRequest(2))
	require.Equal(t, maxPendingApplyBytes/4, pool.reserveWitnessRequest(3))
	_, pendingBytes := pool.backlog()
	require.Equal(t, 10+2*maxPendingApplyBytes/4, pendingBytes, "reservations count against the backlog")
	require.Equal(t, []int64{4}, pool.witnessHeights())

	pool.addWitness(WitnessResponse{PeerID: "a", Height: 2, Witness: []byte{1}})
	pool.setWitnessInFlight(3, false)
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

	res := witnessFetchJobHandler(blockClient, archive, 2, 2)(ctx)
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
			applier, blockStore := newRealApplier(ctx, t, genDoc, app, enableWitnesses(t))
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
