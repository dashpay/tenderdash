package e2e_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/rpc/coretypes"
	jsonrpcclient "github.com/dashpay/tenderdash/rpc/jsonrpc/client"
	e2e "github.com/dashpay/tenderdash/test/e2e/pkg"
)

// TestConsensusV3_ActivationAndSidecars checks CONSENSUS_VERSION_3 properties
// on networks that start at version 3 or upgrade into it:
//   - block hashes at activation height A and A+1 match across all nodes
//     (including nodes restarted across activation),
//   - archive nodes and non-pruning late joiners report witness_base == initial_height
//     and hold every sidecar for blocks that carry a WitnessPartSetHeader.
func TestConsensusV3_ActivationAndSidecars(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	testnet := loadTestnet(t)
	activationHeight := int64(0)
	if testnet.InitialConsensusVersion >= 3 {
		activationHeight = testnet.InitialHeight
	} else {
		for h, v := range testnet.ConsensusVersionUpdates {
			if v >= 3 && (activationHeight == 0 || h+1 < activationHeight) {
				// Update returned at height h takes effect at height h+1.
				activationHeight = h + 1
			}
		}
	}
	if activationHeight == 0 {
		t.Skip("testnet does not activate CONSENSUS_VERSION_3")
	}

	blocks := fetchBlockChain(ctx, t)
	hashesByHeight := make(map[int64][]byte, len(blocks))
	sidecarHeights := make([]int64, 0)
	for _, b := range blocks {
		hashesByHeight[b.Height] = b.Hash()
		if b.WitnessPartSetHeader != nil {
			sidecarHeights = append(sidecarHeights, b.Height)
		}
	}

	testNode(t, func(ctx context.Context, t *testing.T, node e2e.Node) {
		client, err := node.Client()
		require.NoError(t, err)
		status, err := client.Status(ctx)
		require.NoError(t, err)

		// Verify hashes at A-1, A, and A+1 match the canonical chain on every node
		// that retains those heights (covering restart across activation).
		for _, h := range []int64{activationHeight - 1, activationHeight, activationHeight + 1} {
			if h < status.SyncInfo.EarliestBlockHeight || h > status.SyncInfo.LatestBlockHeight {
				continue
			}
			wantHash, ok := hashesByHeight[h]
			if !ok {
				continue
			}
			resp, err := client.Block(ctx, &h)
			require.NoError(t, err, "height %d", h)
			require.Equal(t, wantHash, []byte(resp.Block.Hash()),
				"block hash mismatch at height %d on node %s", h, node.Name)
		}

		// Archive nodes and non-pruning late joiners must hold every sidecar
		// from initial_height without a trust anchor.
		if !node.SidecarPruning && node.RetainBlocks == 0 && node.StateSync == e2e.StateSyncDisabled {
			assert.Equal(t, testnet.InitialHeight, status.SyncInfo.WitnessBase,
				"archive/late-joiner node %s witness_base must equal initial_height", node.Name)
			assert.Equal(t, testnet.InitialHeight, status.SyncInfo.ValidatedBase,
				"archive/late-joiner node %s validated_base must equal initial_height", node.Name)

			rpcClient, err := jsonrpcclient.New(fmt.Sprintf("http://127.0.0.1:%v", node.ProxyPort))
			require.NoError(t, err)
			for _, h := range sidecarHeights {
				if h > status.SyncInfo.LatestBlockHeight {
					break
				}
				var res coretypes.ResultBlockWitness
				err := rpcClient.Call(ctx, "block_witness", map[string]any{"height": h}, &res)
				require.NoError(t, err, "node %s missing sidecar at height %d", node.Name, h)
				require.NotEmpty(t, res.Sidecar, "node %s returned empty sidecar at height %d", node.Name, h)
			}
		}
	})
}
