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

// A prefetched sidecar longer than its reservation was served by a peer that
// holds it: the parameters at its height may allow it. When its block is
// verified while the request is in flight, the peer must still not be recorded
// as lacking that sidecar, or every lower one; the sidecar is fetched again
// without a reservation.
func TestPrefetchAboveReservationVerifiedInFlightKeepsThePeer(t *testing.T) {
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

	require.Equal(t, []int64{2}, pool.witnessHeights())
	peer, ok := pool.peerStore.reserveWitnessPeer(2, nil)
	require.True(t, ok)
	reqID, limit := pool.reserveWitnessRequest(2, peer.peerID, nil)
	require.Equal(t, 2, limit, "a prefetch is limited to its reservation")
	res := witnessFetchJobHandler(blockClient, peer, 2, limit, reqID)(ctx)

	// Height 1 is applied and the applier verifies block 2 before the result
	// of the prefetch is consumed.
	pool.advance(time.Now(), defaultPrecision)
	pool.markSidecarNeeded(pool.pendingToApply[2])

	resultCh <- res
	require.NoError(t, pool.consumeJobResult(ctx, ctx))
	require.True(t, pool.peerStore.HasWitnessPeer(2),
		"a peer that served the sidecar is recorded as not holding it")
	require.Equal(t, []int64{2}, pool.witnessHeights(), "the verified block asks again")
}
