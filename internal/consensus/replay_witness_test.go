package consensus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	"github.com/dashpay/tenderdash/abci/example/kvstore"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/proxy"
	"github.com/dashpay/tenderdash/internal/pubsub"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// replayApp is a kvstore application that records the ProcessProposal and
// FinalizeBlock requests it receives and can rewrite ProcessProposal responses.
type replayApp struct {
	*kvstore.Application
	mtx       sync.Mutex
	processed []*abci.RequestProcessProposal
	finalized []*abci.RequestFinalizeBlock
	respond   func(*abci.RequestProcessProposal, *abci.ResponseProcessProposal)
}

func newReplayApp(t *testing.T, opts ...kvstore.OptFunc) *replayApp {
	t.Helper()
	app, err := kvstore.NewMemoryApp(opts...)
	require.NoError(t, err)
	return &replayApp{Application: app}
}

func (a *replayApp) ProcessProposal(
	ctx context.Context,
	req *abci.RequestProcessProposal,
) (*abci.ResponseProcessProposal, error) {
	a.mtx.Lock()
	a.processed = append(a.processed, req)
	a.mtx.Unlock()
	resp, err := a.Application.ProcessProposal(ctx, req)
	if err == nil && a.respond != nil {
		a.respond(req, resp)
	}
	return resp, err
}

func (a *replayApp) FinalizeBlock(
	ctx context.Context,
	req *abci.RequestFinalizeBlock,
) (*abci.ResponseFinalizeBlock, error) {
	a.mtx.Lock()
	a.finalized = append(a.finalized, req)
	a.mtx.Unlock()
	return a.Application.FinalizeBlock(ctx, req)
}

// requestBytes returns the encoded ProcessProposal and FinalizeBlock requests
// in the order received.
func (a *replayApp) requestBytes(t *testing.T) (processed, finalized [][]byte) {
	t.Helper()
	a.mtx.Lock()
	defer a.mtx.Unlock()
	for _, req := range a.processed {
		bz, err := req.Marshal()
		require.NoError(t, err)
		processed = append(processed, bz)
	}
	for _, req := range a.finalized {
		bz, err := req.Marshal()
		require.NoError(t, err)
		finalized = append(finalized, bz)
	}
	return processed, finalized
}

// finalizedHeights returns the heights of the FinalizeBlock requests received.
func (a *replayApp) finalizedHeights() []int64 {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	heights := make([]int64, 0, len(a.finalized))
	for _, req := range a.finalized {
		heights = append(heights, req.Height)
	}
	return heights
}

// replayNode is what a restarted node replays from.
type replayNode struct {
	genDoc     *types.GenesisDoc
	genesis    sm.State
	stateStore sm.Store
	blockStore sm.BlockStore
	// eventBus receives the replay's events; a new one when nil.
	eventBus *eventbus.EventBus
}

// replay runs the handshake replay of n into app from appHeight, whose app
// hash is appHash, with state as the node's persisted state.
func (n replayNode) replay(
	t *testing.T,
	app abci.Application,
	state sm.State,
	appHeight int64,
	appHash []byte,
) (*BlockReplayer, []byte, error) {
	t.Helper()
	ctx := t.Context()
	logger := log.NewNopLogger()
	proxyApp := proxy.New(abciclient.NewLocalClient(logger, app), logger, proxy.NopMetrics())
	eventBus := n.eventBus
	if eventBus == nil {
		eventBus = eventbus.NewDefault(logger)
		require.NoError(t, eventBus.Start(ctx))
	}
	replayer := newBlockReplayer(n.stateStore, n.blockStore, n.genDoc, eventBus, proxyApp,
		n.genesis.Validators.GetByIndex(0).ProTxHash)
	got, err := replayer.Replay(ctx, state, appHash, appHeight)
	return replayer, got, err
}

// version2Chain builds a CONSENSUS_VERSION_2 chain of size blocks.
func version2Chain(t *testing.T, size int64) (replayNode, []sm.State) {
	t.Helper()
	params := factory.ConsensusParams()
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	genDoc, genesis, node, states := buildChain(t, params, size)
	return replayNode{genDoc: genDoc, genesis: genesis, stateStore: node.stateStore, blockStore: node.blockStore}, states
}

// Before CONSENSUS_VERSION_3, replay sends the same ProcessProposal and
// FinalizeBlock requests for stored blocks that carry a witness part set
// header (field 6) as for the same blocks without it.
func TestReplayRequestsUnchangedBeforeActivation(t *testing.T) {
	const chainSize = 4
	node, states := version2Chain(t, chainSize)

	withField := store.NewBlockStore(dbm.NewMemDB())
	for h := int64(1); h <= chainSize; h++ {
		block := node.blockStore.LoadBlock(h)
		if h == 2 || h == chainSize {
			block.WitnessPartSetHeader = newTestWitnessHeader()
		}
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		withField.SaveBlock(block, parts, node.blockStore.LoadSeenCommitAt(h))
	}
	require.NotNil(t, withField.LoadBlock(2).WitnessPartSetHeader, "the stored block keeps field 6")

	requests := func(t *testing.T, blockStore sm.BlockStore, state sm.State) (processed, finalized [][]byte) {
		t.Helper()
		updateStateStoreWithState(state, node.stateStore)
		n := node
		n.blockStore = blockStore
		app := newReplayApp(t)
		_, got, err := n.replay(t, app, state, 0, make([]byte, crypto.DefaultAppHashSize))
		require.NoError(t, err)
		require.Equal(t, states[chainSize-1].LastAppHash, tmbytes.HexBytes(got))
		for _, req := range app.processed {
			assert.Empty(t, req.Witnesses)
			assert.False(t, req.WitnessesOmitted)
			assert.Nil(t, req.WitnessPartSetHeader)
		}
		for _, req := range app.finalized {
			assert.Nil(t, req.Block.WitnessPartSetHeader)
		}
		return app.requestBytes(t)
	}

	for _, tc := range []struct {
		name  string
		state sm.State
	}{
		{"state at the store height", states[chainSize-1]},
		{"store one block ahead of the state", states[chainSize-2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantProcessed, wantFinalized := requests(t, node.blockStore, tc.state)
			gotProcessed, gotFinalized := requests(t, withField, tc.state)
			require.Len(t, wantFinalized, chainSize)
			assert.Equal(t, wantProcessed, gotProcessed)
			assert.Equal(t, wantFinalized, gotFinalized)
		})
	}
}

// Before CONSENSUS_VERSION_3, replay checks a replayed block's app hash only
// after FinalizeBlock.
func TestReplayChecksAppHashAfterFinalizeBeforeActivation(t *testing.T) {
	const chainSize = 3
	node, states := version2Chain(t, chainSize)
	app := newReplayApp(t)
	app.respond = func(req *abci.RequestProcessProposal, resp *abci.ResponseProcessProposal) {
		if req.Height == 2 {
			resp.AppHash = crypto.Checksum([]byte("another app hash"))
		}
	}
	_, _, err := node.replay(t, app, states[chainSize-1], 0, make([]byte, crypto.DefaultAppHashSize))
	require.ErrorContains(t, err, "block.AppHash does not match AppHash after replay")
	assert.Equal(t, []int64{1, 2}, app.finalizedHeights())
}

// witnessChain is a single-validator CONSENSUS_VERSION_3 chain that allows
// witnesses; every block has a sidecar.
type witnessChain struct {
	replayNode
	states    []sm.State
	blocks    []*types.Block
	parts     []*types.PartSet
	witnesses []*types.PartSet
	commits   []*types.Commit
}

func buildWitnessChain(t *testing.T, size int64) *witnessChain {
	t.Helper()
	ctx := t.Context()
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams(version3Params))
	genesis, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	// Parameter validation still refuses witness parameters in a genesis document.
	genesis.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
	genesis.ConsensusParams.Block.WitnessRetention = 10
	proposer := newChainNode(t, genesis, kvstore.WithPrepareTxsFunc(prepareWithEnvelope(testWitnessSize)))
	validator := newChainNode(t, genesis)

	c := &witnessChain{replayNode: replayNode{
		genDoc: genDoc, genesis: genesis, stateStore: validator.stateStore, blockStore: validator.blockStore,
	}}
	lastCommit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for height := int64(1); height <= size; height++ {
		proTxHash := proposer.state.GetProposerFromState(height, 0).ProTxHash
		block, witnessParts, proposed, err := proposer.exec.CreateProposalBlock(ctx, height, 0, proposer.state,
			lastCommit, proTxHash, kvstore.ProtocolVersion)
		require.NoError(t, err)
		require.NotNil(t, witnessParts, "height %d", height)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		blockID := block.BlockID(parts)
		processed, err := validator.exec.ProcessProposal(ctx, block, sm.BlockWitnesses{Parts: witnessParts}, 0,
			validator.state, true, types.VerifiedCommit{})
		require.NoError(t, err, "height %d", height)

		vals := proposer.state.Validators
		commit, err := factory.MakeCommit(ctx, blockID, height, 0,
			types.NewVoteSet(genDoc.ChainID, height, 0, tmproto.PrecommitType, vals), vals, privVals)
		require.NoError(t, err)
		for _, step := range []struct {
			node    *chainNode
			changes sm.CurrentRoundState
		}{{proposer, proposed}, {validator, processed}} {
			require.NoError(t, step.node.blockStore.SaveBlockWithWitness(block, parts, commit, witnessParts,
				types.WitnessStatusValidated))
			step.node.state, _, err = step.node.exec.FinalizeBlock(ctx, step.node.state, step.changes, blockID, block,
				commit, types.VerifiedCommit{})
			require.NoError(t, err, "height %d", height)
		}
		c.states = append(c.states, validator.state)
		c.blocks = append(c.blocks, block)
		c.parts = append(c.parts, parts)
		c.witnesses = append(c.witnesses, witnessParts)
		c.commits = append(c.commits, commit)
		lastCommit = commit
	}
	return c
}

// sidecarSave is how a test stores a block of a witnessChain.
type sidecarSave int

const (
	savedValidated   sidecarSave = iota // sidecar held, status validated
	savedOmitted                        // sidecar not held, status omitted
	savedOmittedHeld                    // sidecar held, status omitted
	savedLegacy                         // SaveBlock: no sidecar, no status
)

// store returns a new block store holding the chain's blocks, each saved as
// save returns for its height.
func (c *witnessChain) store(t *testing.T, save func(height int64) sidecarSave) *store.BlockStore {
	t.Helper()
	bs := store.NewBlockStore(dbm.NewMemDB())
	for i, block := range c.blocks {
		h := int64(i + 1)
		var err error
		switch save(h) {
		case savedValidated:
			err = bs.SaveBlockWithWitness(block, c.parts[i], c.commits[i], c.witnesses[i], types.WitnessStatusValidated)
		case savedOmitted:
			err = bs.SaveBlockWithWitness(block, c.parts[i], c.commits[i], nil, types.WitnessStatusOmitted)
		case savedOmittedHeld:
			err = bs.SaveBlockWithWitness(block, c.parts[i], c.commits[i], c.witnesses[i], types.WitnessStatusOmitted)
		case savedLegacy:
			bs.SaveBlock(block, c.parts[i], c.commits[i])
		}
		require.NoError(t, err)
	}
	return bs
}

// with returns the chain's replay node reading blocks from bs.
func (c *witnessChain) with(bs sm.BlockStore) replayNode {
	n := c.replayNode
	n.blockStore = bs
	return n
}

// sidecar returns the stored sidecar bytes of the block at height.
func (c *witnessChain) sidecar(t *testing.T, height int64) []byte {
	t.Helper()
	bz, err := io.ReadAll(c.witnesses[height-1].GetReader())
	require.NoError(t, err)
	return bz
}

func allValidated(int64) sidecarSave { return savedValidated }

// sidecarStore changes what a block store reports about sidecars: hidden
// heights hold none, as after pruning; tampered heights return other bytes;
// statuses override the recorded status. It counts sidecar reads.
type sidecarStore struct {
	*store.BlockStore
	hidden   map[int64]bool
	tampered map[int64]bool
	statuses map[int64]types.WitnessStatus
	reads    *int
}

func (s sidecarStore) ReadWitnessData(height int64) ([]byte, error) {
	if s.reads != nil {
		*s.reads++
	}
	if s.hidden[height] {
		return nil, nil
	}
	bz, err := s.BlockStore.ReadWitnessData(height)
	if s.tampered[height] && len(bz) > 0 {
		bz[len(bz)-1] ^= 0xff
	}
	return bz, err
}

func (s sidecarStore) ReadWitnessStatus(height int64) (types.WitnessStatus, error) {
	if s.reads != nil {
		*s.reads++
	}
	if status, ok := s.statuses[height]; ok {
		return status, nil
	}
	return s.BlockStore.ReadWitnessStatus(height)
}

// The witness mode of each replayed block follows S "ABCI handshake": the
// sidecar when held, witnesses omitted for an applied block with a recorded
// status or a block whose status is omitted, and a stop otherwise.
func TestReplayWitnessMode(t *testing.T) {
	c := buildWitnessChain(t, 1)
	block := c.blocks[0]
	params := c.genesis.ConsensusParams
	const (
		withParts = "witnesses"
		omitted   = "omitted"
		stops     = "stops"
	)
	none, validated, omit := types.WitnessStatusNone, types.WitnessStatusValidated, types.WitnessStatusOmitted
	for _, tc := range []struct {
		name    string
		save    sidecarSave
		hidden  bool
		status  *types.WitnessStatus
		applied bool
		want    string
	}{
		{"W1 held, validated, applied", savedValidated, false, nil, true, withParts},
		{"W1 held, omitted, applied", savedOmittedHeld, false, nil, true, withParts},
		{"W1 held, no status, applied", savedValidated, false, &none, true, withParts},
		{"W2 held, validated, not applied", savedValidated, false, nil, false, withParts},
		{"W2 held, no status, not applied", savedValidated, false, &none, false, withParts},
		{"W3 held, omitted, not applied", savedOmittedHeld, false, nil, false, omitted},
		{"W4 pruned, validated, applied", savedValidated, true, nil, true, omitted},
		{"W4 not held, omitted, applied", savedOmitted, false, nil, true, omitted},
		{"W5 not held, omitted, not applied", savedOmitted, false, nil, false, omitted},
		{"W6 no status, applied", savedLegacy, false, nil, true, stops},
		{"W6 no status, not applied", savedLegacy, false, nil, false, stops},
		{"W7 validated, missing, not applied", savedValidated, true, nil, false, stops},
		{"W7 status validated without the sidecar, not applied", savedOmitted, false, &validated, false, stops},
		{"W4 status validated without the sidecar, applied", savedOmitted, false, &validated, true, omitted},
		{"W5 status omitted, missing, not applied", savedValidated, true, &omit, false, omitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sidecarStore{
				BlockStore: c.store(t, func(int64) sidecarSave { return tc.save }),
				hidden:     map[int64]bool{1: tc.hidden},
			}
			if tc.status != nil {
				s.statuses = map[int64]types.WitnessStatus{1: *tc.status}
			}
			r := &BlockReplayer{store: s, logger: log.NewNopLogger()}
			w, err := r.replayWitnesses(block, 1, params, tc.applied)
			switch tc.want {
			case withParts:
				require.NoError(t, err)
				assert.False(t, w.Omitted)
				require.NotNil(t, w.Parts)
				assert.True(t, w.Parts.HasHeader(*block.WitnessPartSetHeader))
			case omitted:
				require.NoError(t, err)
				assert.Equal(t, sm.BlockWitnesses{Omitted: true}, w)
			case stops:
				require.Error(t, err)
				assert.ErrorContains(t, err, "height 1")
				assert.ErrorContains(t, err, "witness status")
				assert.ErrorContains(t, err, "re-sync")
			}
		})
	}

	t.Run("no store read below version 3 or without a sidecar", func(t *testing.T) {
		reads := 0
		r := &BlockReplayer{store: sidecarStore{BlockStore: c.store(t, allValidated), reads: &reads},
			logger: log.NewNopLogger()}
		v2 := params
		v2.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		w, err := r.replayWitnesses(block, 1, v2, true)
		require.NoError(t, err)
		assert.Equal(t, sm.BlockWitnesses{}, w)

		noSidecar := &types.Block{Header: block.Header, Data: block.Data}
		w, err = r.replayWitnesses(noSidecar, 1, params, false)
		require.NoError(t, err)
		assert.Equal(t, sm.BlockWitnesses{}, w)
		assert.Zero(t, reads)
	})
}

// assertWitnessRequests checks that the ProcessProposal requests app received
// for heights carry the stored sidecar of c, or omit it.
func assertWitnessRequests(t *testing.T, c *witnessChain, app *replayApp, omittedAt map[int64]bool) {
	t.Helper()
	app.mtx.Lock()
	defer app.mtx.Unlock()
	require.NotEmpty(t, app.processed)
	for _, req := range app.processed {
		header := c.blocks[req.Height-1].WitnessPartSetHeader.ToProto()
		require.NotNil(t, req.WitnessPartSetHeader, "height %d", req.Height)
		assert.Equal(t, header, *req.WitnessPartSetHeader, "height %d", req.Height)
		if omittedAt[req.Height] {
			assert.True(t, req.WitnessesOmitted, "height %d", req.Height)
			assert.Empty(t, req.Witnesses, "height %d", req.Height)
			continue
		}
		assert.False(t, req.WitnessesOmitted, "height %d", req.Height)
		assert.Equal(t, c.sidecar(t, req.Height), types.WitnessData(req.Witnesses).Encode(), "height %d", req.Height)
	}
}

// Acceptance: replay of applied blocks with a held, a pruned and a status-less
// sidecar.
func TestReplayAppliedBlocksWithSidecars(t *testing.T) {
	const chainSize = 3
	c := buildWitnessChain(t, chainSize)
	final := c.states[chainSize-1]
	zero := make([]byte, crypto.DefaultAppHashSize)

	t.Run("held", func(t *testing.T) {
		app := newReplayApp(t)
		replayer, got, err := c.with(c.store(t, allValidated)).replay(t, app, final, 0, zero)
		require.NoError(t, err)
		assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
		assert.Equal(t, chainSize, replayer.nBlocks)
		assertWitnessRequests(t, c, app, nil)
	})
	t.Run("pruned", func(t *testing.T) {
		app := newReplayApp(t)
		bs := sidecarStore{BlockStore: c.store(t, allValidated), hidden: map[int64]bool{1: true, 2: true}}
		_, got, err := c.with(bs).replay(t, app, final, 0, zero)
		require.NoError(t, err)
		assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
		assertWitnessRequests(t, c, app, map[int64]bool{1: true, 2: true})
	})
	t.Run("omitted when synced", func(t *testing.T) {
		app := newReplayApp(t)
		bs := c.store(t, func(h int64) sidecarSave {
			if h == 2 {
				return savedOmitted
			}
			return savedValidated
		})
		_, got, err := c.with(bs).replay(t, app, final, 0, zero)
		require.NoError(t, err)
		assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
		assertWitnessRequests(t, c, app, map[int64]bool{2: true})
	})
	t.Run("status-less stops", func(t *testing.T) {
		app := newReplayApp(t)
		bs := c.store(t, func(h int64) sidecarSave {
			if h == 2 {
				return savedLegacy
			}
			return savedValidated
		})
		_, _, err := c.with(bs).replay(t, app, final, 0, zero)
		require.ErrorContains(t, err, "height 2")
		assert.ErrorContains(t, err, "witness status")
		assert.Len(t, app.processed, 1, "no ProcessProposal for the block without a status")
		assert.Equal(t, []int64{1}, app.finalizedHeights())
	})
}

// A block saved and not yet applied is replayed with its sidecar unless its
// status is omitted; with status validated and no sidecar the node stops.
func TestReplaySavedBlockWithSidecar(t *testing.T) {
	const chainSize = 3
	c := buildWitnessChain(t, chainSize)
	final, previous := c.states[chainSize-1], c.states[chainSize-2]
	zero := make([]byte, crypto.DefaultAppHashSize)
	lastOnly := func(save sidecarSave) func(int64) sidecarSave {
		return func(h int64) sidecarSave {
			if h == chainSize {
				return save
			}
			return savedValidated
		}
	}
	for _, tc := range []struct {
		name      string
		appHeight int64
	}{
		{"real application", 0},
		{"real application at the state height", chainSize - 1},
		{"mock application at the store height", chainSize},
	} {
		appHash := zero
		var opts []kvstore.OptFunc
		if tc.appHeight > 0 {
			appHash = c.states[tc.appHeight-1].LastAppHash
			opts = append(opts, kvstore.WithState(tc.appHeight, appHash),
				kvstore.WithValidatorSetUpdates(map[int64]abci.ValidatorSetUpdate{
					0: types.TM2PB.ValidatorUpdates(c.genesis.Validators),
				}))
		}
		replay := func(t *testing.T, bs sm.BlockStore) (*replayApp, []byte, error) {
			t.Helper()
			updateStateStoreWithState(previous, c.stateStore)
			app := newReplayApp(t, opts...)
			_, got, err := c.with(bs).replay(t, app, previous, tc.appHeight, appHash)
			return app, got, err
		}
		t.Run(tc.name+", validated and held", func(t *testing.T) {
			app, got, err := replay(t, c.store(t, allValidated))
			require.NoError(t, err)
			assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
			if tc.appHeight < chainSize {
				assertWitnessRequests(t, c, app, nil)
			}
			restarted, err := c.stateStore.Load()
			require.NoError(t, err)
			assert.Equal(t, final.LastBlockID, restarted.LastBlockID)
		})
		t.Run(tc.name+", omitted", func(t *testing.T) {
			app, got, err := replay(t, c.store(t, lastOnly(savedOmittedHeld)))
			require.NoError(t, err)
			assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
			if tc.appHeight < chainSize {
				assertWitnessRequests(t, c, app, map[int64]bool{chainSize: true})
			}
		})
		t.Run(tc.name+", validated and missing stops", func(t *testing.T) {
			bs := sidecarStore{BlockStore: c.store(t, allValidated), hidden: map[int64]bool{chainSize: true}}
			app, _, err := replay(t, bs)
			require.ErrorContains(t, err, fmt.Sprintf("height %d", chainSize))
			assert.ErrorContains(t, err, "witness status")
			assert.NotContains(t, app.finalizedHeights(), int64(chainSize))
			restarted, err := c.stateStore.Load()
			require.NoError(t, err)
			assert.Equal(t, previous.LastBlockHeight, restarted.LastBlockHeight)
		})
	}
}

// A stored sidecar that does not match the block, or a ProcessProposal REJECT
// with the witnesses supplied, stops replay before FinalizeBlock; replay never
// falls back to omitting the witnesses.
func TestReplayStopsOnInvalidSidecar(t *testing.T) {
	const chainSize = 3
	c := buildWitnessChain(t, chainSize)
	final := c.states[chainSize-1]
	zero := make([]byte, crypto.DefaultAppHashSize)

	t.Run("tampered sidecar", func(t *testing.T) {
		app := newReplayApp(t)
		bs := sidecarStore{BlockStore: c.store(t, allValidated), tampered: map[int64]bool{2: true}}
		_, _, err := c.with(bs).replay(t, app, final, 0, zero)
		require.ErrorContains(t, err, "height 2")
		assert.Len(t, app.processed, 1, "the application never sees the tampered sidecar")
		assert.Equal(t, []int64{1}, app.finalizedHeights())
	})
	t.Run("rejected with witnesses", func(t *testing.T) {
		app := newReplayApp(t)
		app.respond = func(req *abci.RequestProcessProposal, resp *abci.ResponseProcessProposal) {
			if req.Height == 2 {
				resp.Status = abci.ResponseProcessProposal_REJECT
			}
		}
		_, _, err := c.with(c.store(t, allValidated)).replay(t, app, final, 0, zero)
		require.ErrorIs(t, err, sm.ErrBlockRejected)
		assert.ErrorContains(t, err, "height 2")
		assert.Len(t, app.processed, 2, "no retry with witnesses omitted")
		assert.Equal(t, []int64{1}, app.finalizedHeights())
	})
}

// Acceptance: from CONSENSUS_VERSION_3, a ProcessProposal result that does not
// match the stored header stops replay before FinalizeBlock.
func TestReplayStopsOnHeaderMismatch(t *testing.T) {
	const chainSize = 3
	c := buildWitnessChain(t, chainSize)
	final := c.states[chainSize-1]
	zero := make([]byte, crypto.DefaultAppHashSize)
	otherVals, _ := types.RandValidatorSet(1)
	otherUpdate := types.TM2PB.ValidatorUpdates(otherVals)

	for _, tc := range []struct {
		name    string
		mutate  func(*abci.ResponseProcessProposal)
		wantErr string
	}{
		{"app hash", func(r *abci.ResponseProcessProposal) {
			r.AppHash = crypto.Checksum([]byte("another app hash"))
		}, "AppHash of the block at height 2"},
		{"results", func(r *abci.ResponseProcessProposal) {
			r.TxResults[0].Data = []byte("other result")
		}, "ResultsHash"},
		{"validator update", func(r *abci.ResponseProcessProposal) {
			r.ValidatorSetUpdate = &otherUpdate
		}, "NextValidatorsHash"},
		{"parameter update", func(r *abci.ResponseProcessProposal) {
			r.ConsensusParamUpdates = &tmproto.ConsensusParams{
				Block: &tmproto.BlockParams{MaxBytes: types.MaxBlockSizeBytes - 1, MaxGas: -1},
			}
		}, "NextConsensusHash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newReplayApp(t)
			app.respond = func(req *abci.RequestProcessProposal, resp *abci.ResponseProcessProposal) {
				if req.Height == 2 {
					tc.mutate(resp)
				}
			}
			_, _, err := c.with(c.store(t, allValidated)).replay(t, app, final, 0, zero)
			require.ErrorContains(t, err, tc.wantErr)
			assert.ErrorContains(t, err, "height 2")
			assert.Equal(t, []int64{1}, app.finalizedHeights(), "no FinalizeBlock for the mismatching block")
		})
	}
}

// Below CONSENSUS_VERSION_3 a replayed block is read without its witness part
// set header (field 6), as consensus reads it, in the events replay publishes.
func TestReplayFiltersWitnessFieldsBeforeActivation(t *testing.T) {
	const chainSize = 2
	node, states := version2Chain(t, chainSize)
	withField := store.NewBlockStore(dbm.NewMemDB())
	for h := int64(1); h <= chainSize; h++ {
		block := node.blockStore.LoadBlock(h)
		block.WitnessPartSetHeader = newTestWitnessHeader()
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		withField.SaveBlock(block, parts, node.blockStore.LoadSeenCommitAt(h))
	}
	for _, tc := range []struct {
		name  string
		state sm.State
	}{
		{"state at the store height", states[chainSize-1]},
		{"store one block ahead of the state", states[chainSize-2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			updateStateStoreWithState(tc.state, node.stateStore)
			n := node
			n.blockStore = withField
			n.eventBus = eventbus.NewDefault(log.NewNopLogger())
			require.NoError(t, n.eventBus.Start(ctx))
			sub, err := n.eventBus.SubscribeWithArgs(ctx, pubsub.SubscribeArgs{
				ClientID: testSubscriber,
				Query:    types.EventQueryNewBlock,
			})
			require.NoError(t, err)
			_, _, err = n.replay(t, newReplayApp(t), tc.state, 0, make([]byte, crypto.DefaultAppHashSize))
			require.NoError(t, err)
			msg, err := sub.Next(ctx)
			require.NoError(t, err)
			block := msg.Data().(types.EventDataNewBlock).Block
			require.EqualValues(t, chainSize, block.Height)
			assert.Nil(t, block.WitnessPartSetHeader)
		})
	}
}

// From CONSENSUS_VERSION_3 the header check uses the validator set of the
// replayed height, also when the persisted state names the same quorum.
func TestReplayChecksHeaderWithValidatorsOfTheHeight(t *testing.T) {
	const chainSize = 2
	c := buildWitnessChain(t, chainSize)
	final := c.states[chainSize-1]
	state := final.Copy()
	other, _ := types.RandValidatorSet(1)
	state.Validators.ThresholdPublicKey = other.ThresholdPublicKey
	require.Equal(t, final.Validators.QuorumHash, state.Validators.QuorumHash)
	require.NotEqual(t, final.Validators.Hash(), state.Validators.Hash())

	_, got, err := c.with(c.store(t, allValidated)).replay(t, newReplayApp(t), state, 0,
		make([]byte, crypto.DefaultAppHashSize))
	require.NoError(t, err)
	assert.Equal(t, final.LastAppHash, tmbytes.HexBytes(got))
}

// witnessKeys returns the keys that saving block h of c with its sidecar adds
// to a store, beside the keys SaveBlock writes.
func witnessKeys(t *testing.T, c *witnessChain, h int64) map[string][]byte {
	t.Helper()
	keys := func(save sidecarSave) map[string][]byte {
		db := dbm.NewMemDB()
		bs := store.NewBlockStore(db)
		i := h - 1
		if save == savedLegacy {
			bs.SaveBlock(c.blocks[i], c.parts[i], c.commits[i])
		} else {
			require.NoError(t, bs.SaveBlockWithWitness(c.blocks[i], c.parts[i], c.commits[i], c.witnesses[i],
				types.WitnessStatusValidated))
		}
		itr, err := db.Iterator(nil, nil)
		require.NoError(t, err)
		defer itr.Close()
		kv := map[string][]byte{}
		for ; itr.Valid(); itr.Next() {
			kv[string(itr.Key())] = append([]byte(nil), itr.Value()...)
		}
		return kv
	}
	legacy, full := keys(savedLegacy), keys(savedValidated)
	for k := range legacy {
		delete(full, k)
	}
	return full
}

// A corrupt witness status or sidecar part stops replay with an error that
// names the height, instead of a panic.
func TestReplayStopsOnCorruptWitnessRecords(t *testing.T) {
	const chainSize = 2
	c := buildWitnessChain(t, chainSize)
	final := c.states[chainSize-1]
	extra := witnessKeys(t, c, chainSize)
	require.Len(t, extra, 1+int(c.witnesses[chainSize-1].Total()), "the status and the sidecar parts")

	for _, tc := range []struct {
		name    string
		corrupt func(key, value []byte) []byte // nil keeps the record
	}{
		{"witness status", func(_, v []byte) []byte {
			if len(v) == 1 {
				return []byte{9}
			}
			return nil
		}},
		{"sidecar part", func(_, v []byte) []byte {
			if len(v) > 1 {
				return []byte{0xff, 0xff, 0xff}
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dbm.NewMemDB()
			bs := store.NewBlockStore(db)
			for i := range c.blocks {
				require.NoError(t, bs.SaveBlockWithWitness(c.blocks[i], c.parts[i], c.commits[i], c.witnesses[i],
					types.WitnessStatusValidated))
			}
			corrupted := 0
			for k, v := range extra {
				if bad := tc.corrupt([]byte(k), v); bad != nil && corrupted == 0 {
					require.NoError(t, db.Set([]byte(k), bad))
					corrupted++
				}
			}
			require.Equal(t, 1, corrupted)

			app := newReplayApp(t)
			var err error
			require.NotPanics(t, func() {
				_, _, err = c.with(bs).replay(t, app, final, 0, make([]byte, crypto.DefaultAppHashSize))
			})
			require.ErrorContains(t, err, fmt.Sprintf("height %d", chainSize))
			assert.ErrorIs(t, err, store.ErrCorruptRecord)
			assert.ErrorContains(t, err, "re-sync")
			assert.Equal(t, []int64{1}, app.finalizedHeights())
		})
	}

	// A failed database read is not reported as a corrupt record.
	for key := range extra {
		db := dbm.NewMemDB()
		bs := store.NewBlockStore(db)
		for i := range c.blocks {
			require.NoError(t, bs.SaveBlockWithWitness(c.blocks[i], c.parts[i], c.commits[i], c.witnesses[i],
				types.WitnessStatusValidated))
		}
		t.Run(fmt.Sprintf("read error on key %X", key), func(t *testing.T) {
			failing := store.NewBlockStore(getFailingDB{DB: db, fail: key})
			app := newReplayApp(t)
			var err error
			require.NotPanics(t, func() {
				_, _, err = c.with(failing).replay(t, app, final, 0, make([]byte, crypto.DefaultAppHashSize))
			})
			require.ErrorIs(t, err, errGetFailed)
			assert.NotErrorIs(t, err, store.ErrCorruptRecord)
			assert.ErrorContains(t, err, fmt.Sprintf("height %d", chainSize))
			assert.ErrorContains(t, err, "check the node's database and disk")
			assert.NotContains(t, err.Error(), "re-sync")
			assert.Equal(t, []int64{1}, app.finalizedHeights())
		})
	}
}

var errGetFailed = errors.New("disk read failed")

// getFailingDB fails every Get of the key fail with errGetFailed.
type getFailingDB struct {
	dbm.DB
	fail string
}

func (db getFailingDB) Get(key []byte) ([]byte, error) {
	if string(key) == db.fail {
		return nil, errGetFailed
	}
	return db.DB.Get(key)
}
