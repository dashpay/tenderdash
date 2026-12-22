package blocksync

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// blockSizeApp sets Block.MaxBytes in the blocks at the given heights.
type blockSizeApp struct {
	processProposalRecorder
	maxBytes map[int64]int64
}

func (app *blockSizeApp) ProcessProposal(
	ctx context.Context,
	req *abci.RequestProcessProposal,
) (*abci.ResponseProcessProposal, error) {
	resp, err := app.processProposalRecorder.ProcessProposal(ctx, req)
	if maxBytes, ok := app.maxBytes[req.Height]; ok && err == nil {
		resp.ConsensusParamUpdates = maxBytesUpdate(maxBytes)
	}
	return resp, err
}

func maxBytesUpdate(maxBytes int64) *tmproto.ConsensusParams {
	return &tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxBytes: maxBytes, MaxGas: -1}}
}

// The response size follows the parameters in force at the next height to apply,
// up and down.
func TestSynchronizerReportsResponseSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())
	updates := map[int64]int64{2: 30 << 20, 3: 2 << 20}
	app := func() *blockSizeApp { return &blockSizeApp{maxBytes: updates} }
	builder, _ := newRealApplier(ctx, t, genDoc, app())
	applier, _ := newRealApplier(ctx, t, genDoc, app())
	initial := builder.State().ConsensusParams.Block.MaxBytes

	var sizes []int
	pool := NewSynchronizer(1, nil, applier, WithResponseSizeSetter(func(bytes int) { sizes = append(sizes, bytes) }))
	pool.setConsensusParams(applier.State().ConsensusParams)
	pool.AddPeer(newPeerData("peer", 1, 4))
	commit := types.NewCommit(0, 0, types.BlockID{}, nil, nil)
	for h := int64(1); h <= 4; h++ {
		block, _, _, seenCommit := makeNextBlockWithBytes(ctx, t, builder.State(), privVals[0], h, commit,
			func(t *testing.T, block *types.Block) []byte {
				if maxBytes, ok := updates[h]; ok {
					next := builder.State().ConsensusParams.UpdateConsensusParams(maxBytesUpdate(maxBytes))
					block.NextConsensusHash = next.HashConsensusParams()
				}
				return blockBytes(t, block)
			})
		served := blockBytes(t, block)
		require.NoError(t, builder.ApplyBytes(ctx, served, seenCommit, nil))
		addServedBlock(t, pool, served, seenCommit)
		commit = seenCommit
	}
	require.NoError(t, pool.applyPending(ctx, ctx))
	want := func(maxBytes int64) int { return int(maxBytes) + maxCommitBytes }
	require.Equal(t, []int{want(initial), want(initial), want(30 << 20), want(2 << 20), want(2 << 20)}, sizes)
}

func TestSynchronizerResponseSizeCoversWitnesses(t *testing.T) {
	var got int
	pool := NewSynchronizer(1, nil, nil, WithResponseSizeSetter(func(bytes int) { got = bytes }))
	params := *types.DefaultConsensusParams()
	params.Block.MaxBytes, params.Block.MaxWitnessBytes = 2<<20, 20<<20
	pool.reportResponseSize(params)
	require.Equal(t, 20<<20, got, "a sidecar is a response of its own")
}

// A node that does not run block sync reports the size as well.
func TestReactorReportsResponseSizeAtStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg, err := config.ResetTestRoot(t.TempDir(), "block_sync_reactor_test")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)
	genDoc, privVals := factory.RandGenesisDoc(1, factory.ConsensusParams())

	size := 0
	updates := p2p.NewPeerUpdates(make(chan p2p.PeerUpdate), 1, "blocksync")
	reactor := makeReactor(ctx, t, cfg, nil, "", genDoc, privVals[0],
		func(context.Context, *p2p.ChannelDescriptor) (p2p.Channel, error) {
			return p2p.NewChannel(p2p.BlockSyncChannel, "test", make(chan p2p.Envelope), make(chan p2p.Envelope, 1),
				make(chan p2p.PeerError, 1)), nil
		},
		func(context.Context, string) *p2p.PeerUpdates { return updates },
		WithSynchronizerOptions(WithResponseSizeSetter(func(bytes int) { size = bytes })))
	reactor.blockSyncFlag.Store(false)
	require.NoError(t, reactor.Start(ctx))
	defer func() {
		reactor.Stop()
		reactor.Wait()
	}()
	require.Equal(t, int(genDoc.ConsensusParams.Block.MaxBytes)+maxCommitBytes, size)
}
