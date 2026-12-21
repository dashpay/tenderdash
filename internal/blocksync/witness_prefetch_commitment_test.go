package blocksync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/p2p/client"
	clientmocks "github.com/dashpay/tenderdash/internal/p2p/client/mocks"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// A NoWitnessResponse to a request made for a forged, unverified witness
// commitment must not hide an archive peer's sidecars of lower heights: the
// peer honestly holds no sidecar there because the real block has none.
// Spec: a NoWitnessResponse is not misbehavior; peers are not trusted to
// decide what a node validates, and a forged header is any peer's to make.
func TestForgedWitnessCommitmentDoesNotHideArchivePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var rotated []types.NodeID
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, resultCh := newWitnessPool(t, clientmocks.NewBlockClient(t), applier, log.NewNopLogger(),
		peerWithWitnessBase("archive", 1, 100, 1),
		peerWithWitnessBase("attacker", 1, 100, 0),
	)
	pool.segwit = true
	pool.rotator = rotatorFunc(func(peerID types.NodeID) bool {
		rotated = append(rotated, peerID)
		return true
	})

	// The honest block to apply, and a forged block above it whose witness
	// commitment the attacker made up; the real block at 10 has no sidecar.
	pool.pendingToApply[1] = pendingWitnessBlock(1, 1, false)
	forged := pendingWitnessBlock(10, 1, false)
	forged.PeerID = "attacker"
	pool.pendingToApply[10] = forged

	require.Contains(t, pool.witnessHeights(), int64(10), "the forged commitment is prefetched")
	peer, ok := pool.peerStore.reserveWitnessPeer(10, nil)
	require.True(t, ok)
	require.Equal(t, types.NodeID("archive"), peer.peerID)
	reqID, _ := pool.reserveWitnessRequest(10, peer.peerID, nil)
	resultCh <- witnessErrorResult(peer, 10, reqID, &client.ErrWitnessNotFound{Height: 10}, false)
	require.NoError(t, pool.consumeJobResult(ctx, ctx))

	// The forged block fails verification when reached; its peer is dropped.
	pool.RemovePeer("attacker")
	// The applier verifies the honest block at 1 and needs its sidecar.
	pool.markSidecarNeeded(pool.pendingToApply[1])

	assert.True(t, pool.peerStore.HasWitnessPeer(1),
		"the archive peer still holds the sidecar of height 1")
	pool.reportUnavailableSidecar(1)
	require.NotContains(t, rotated, types.NodeID("archive"),
		"an honest archive peer is rotated out because of a forged commitment")
}
