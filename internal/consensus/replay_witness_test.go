package consensus

import (
	"context"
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
	eventBus := eventbus.NewDefault(logger)
	require.NoError(t, eventBus.Start(ctx))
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
