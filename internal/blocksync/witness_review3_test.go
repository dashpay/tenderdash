package blocksync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "github.com/dashpay/tenderdash/internal/p2p/client/mocks"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/libs/promise"
	bcproto "github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	"github.com/dashpay/tenderdash/types"
)

// A sidecar above its reservation, for a block verified while the request was
// in flight, releases the peer's pending slot, and the request made again is
// limited only by maxSidecarBytes, so the same sidecar cannot be refused again.
func TestPrefetchAboveReservationVerifiedInFlightReleasesAndAsksUnreserved(t *testing.T) {
	ctx := context.Background()
	blockClient := clientmocks.NewBlockClient(t)
	blockClient.On("GetWitness", mock.Anything, int64(2), types.NodeID("archive")).Once().
		Return(promise.New(func(resolve func(*bcproto.WitnessResponse), _ func(error)) {
			resolve(&bcproto.WitnessResponse{Height: 2, Witness: []byte{1, 2, 3}})
		}), nil)
	applier := newBlockApplier(mocks.NewExecutor(t), mocks.NewBlockStore(t))
	pool, resultCh := newWitnessPool(t, blockClient, applier, log.NewNopLogger(),
		peerWithWitnessBase("archive", 1, 100, 1))
	pool.segwit = true
	pool.maxWitnessBytes = 2
	pool.pendingToApply[1] = BlockResponse{PeerID: "block peer", Height: 1, Size: 1}
	pool.pendingToApply[2] = pendingWitnessBlock(2, 1, false)

	peer, ok := pool.peerStore.reserveWitnessPeer(2, nil)
	require.True(t, ok)
	reqID, limit := pool.reserveWitnessRequest(2, peer.peerID, nil)
	res := witnessFetchJobHandler(blockClient, peer, 2, limit, reqID)(ctx)
	pool.advance(time.Now(), defaultPrecision)
	pool.markSidecarNeeded(pool.pendingToApply[2])

	resultCh <- res
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	archive, ok := pool.peerStore.Get("archive")
	require.True(t, ok)
	require.Zero(t, archive.numPending, "the refused request still holds the peer's pending slot")
	require.Zero(t, archive.numFailures, "a sidecar above its reservation counts as a failure")
	require.Empty(t, pool.witnessReserved, "the refused request still holds its reservation")
	require.False(t, pool.pendingToApply[2].prefetchRefused, "a verified block is deferred")
	require.Equal(t, []int64{2}, pool.witnessHeights())
	_, limit = pool.reserveWitnessRequest(2, peer.peerID, nil)
	require.Equal(t, maxSidecarBytes, limit,
		"the verified block to apply is asked again with a reservation")
}
