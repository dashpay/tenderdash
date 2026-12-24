package e2e_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/rpc/coretypes"
	jsonrpcclient "github.com/dashpay/tenderdash/rpc/jsonrpc/client"
	e2e "github.com/dashpay/tenderdash/test/e2e/pkg"
	"github.com/dashpay/tenderdash/types"
)

// TestBlockSeeds checks that every node holds the seeds the application asked
// for: a block carries the seed of the one before it exactly where that is due,
// it verifies for the quorum that committed that block, and the block_seed
// method returns the same.
func TestBlockSeeds(t *testing.T) {
	testnet := loadTestnet(t)
	if testnet.BlockSeedInterval == 0 {
		t.Skip("testnet uses no block seeds")
	}
	first := testnet.InitialHeight
	if testnet.InitialConsensusVersion < 4 {
		first = 0
		for h, v := range testnet.ConsensusVersionUpdates {
			if v >= 4 {
				first = h + 1
			}
		}
	}
	require.NotZero(t, first, "testnet does not activate CONSENSUS_VERSION_4")
	due := func(height int64) bool {
		_, changesQuorum := testnet.ValidatorUpdates[height]
		return height >= first && height%testnet.BlockSeedInterval == 0 && (!changesQuorum || height <= testnet.InitialHeight)
	}

	blocks := make(map[int64]*types.Block)
	var seeds int
	for _, block := range fetchBlockChain(t.Context(), t) {
		blocks[block.Height] = block
		require.Equal(t, due(block.Height-1), block.LastBlockSeed != nil, "height %d", block.Height)
		if block.LastBlockSeed != nil {
			seeds++
			require.Equal(t, block.Height-1, block.LastBlockSeed.Height)
		}
	}
	withQuorum := true
	require.Greater(t, seeds, 10)
	t.Logf("%d blocks, %d of them with a seed", len(blocks), seeds)

	testNode(t, func(ctx context.Context, t *testing.T, node e2e.Node) {
		client, err := node.Client()
		require.NoError(t, err)
		status, err := client.Status(ctx)
		require.NoError(t, err)
		rpcClient, err := jsonrpcclient.New(fmt.Sprintf("http://127.0.0.1:%v", node.ProxyPort))
		require.NoError(t, err)
		for height, next := range blocks {
			height--
			last := blocks[height]
			if last == nil || height < status.SyncInfo.EarliestBlockHeight || height >= status.SyncInfo.LatestBlockHeight {
				continue
			}
			resp, err := client.Block(ctx, &next.Height)
			require.NoError(t, err)
			if resp.Block == nil {
				continue // a node that state synced holds only the header of older blocks
			}
			require.True(t, next.LastBlockSeed.Equals(resp.Block.LastBlockSeed), "block %d", next.Height)

			var got coretypes.ResultBlockSeed
			err = rpcClient.Call(ctx, "block_seed", map[string]any{"height": height}, &got)
			if !due(height) {
				require.Error(t, err, "height %d has no seed", height)
				continue
			}
			require.NoError(t, err, "height %d", height)
			require.Equal(t, next.LastBlockSeed.Signature, got.Signature)
			require.Equal(t, next.LastCommit.QuorumHash, got.QuorumHash)

			validators, err := client.Validators(ctx, &height, nil, nil, &withQuorum)
			if err != nil {
				continue // below the first height of a node that state synced
			}
			quorum := &types.ValidatorSet{
				ThresholdPublicKey: *validators.ThresholdPublicKey,
				QuorumType:         validators.QuorumType,
				QuorumHash:         *validators.QuorumHash,
			}
			require.NoError(t, next.LastBlockSeed.Verify(next.ChainID, next.LastBlockID, quorum), "height %d", height)
		}
	})
}
