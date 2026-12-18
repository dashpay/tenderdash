package blocksync

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/dashpay/tenderdash/internal/p2p/client"
	"github.com/dashpay/tenderdash/libs/workerpool"
	"github.com/dashpay/tenderdash/types"
)

// maxSidecarBytes bounds a sidecar under any consensus parameters: while
// witnesses are allowed, a block and its sidecar together are at least 1 MiB
// below MaxBlockSizeBytes.
const maxSidecarBytes = types.MaxBlockSizeBytes - 1<<20

// errSidecarAboveReservation is a sidecar longer than the bytes its request
// reserved; the parameters at its height may allow it, so the peer is not blamed.
var errSidecarAboveReservation = errors.New("sidecar longer than its request reserved")

// WitnessResponse is a sidecar a peer served, held until its block is applied.
type WitnessResponse struct {
	PeerID types.NodeID
	// ConnID is the generation of the connection that delivered the sidecar.
	ConnID  uint64
	Height  int64
	Witness []byte
	// requestID identifies the in-flight assignment that produced this sidecar.
	requestID uint64
}

// errWitnessFetch is a witness request that did not bring a sidecar.
type errWitnessFetch struct {
	peerID    types.NodeID
	connID    uint64
	height    int64
	requestID uint64
	err       error
	// faulty marks a response that no honest peer sends.
	faulty bool
}

func (e *errWitnessFetch) Error() string {
	return e.err.Error()
}

func (e *errWitnessFetch) Unwrap() error {
	return e.err
}

func witnessErrorResult(peer PeerData, height int64, requestID uint64, err error, faulty bool) workerpool.Result {
	var missing *client.ErrWitnessNotFound
	if errors.As(err, &missing) && missing.Height != height {
		err = fmt.Errorf("peer reported no sidecar at height %d, requested height %d", missing.Height, height)
		faulty = true
	}
	return workerpool.Result{Err: &errWitnessFetch{
		peerID:    peer.peerID,
		connID:    peer.connID,
		height:    height,
		requestID: requestID,
		err:       err,
		faulty:    faulty,
	}}
}

// witnessFetchJobHandler requests the sidecar of the block at height from peer;
// a sidecar longer than limit is not kept. A response for another height, an
// empty one, or one longer than any sidecar can be, is the peer's fault; whether
// the sidecar is the committed one is decided when its block is applied.
func witnessFetchJobHandler(
	blockClient client.BlockClient,
	peer PeerData,
	height int64,
	limit int,
	requestID uint64,
) workerpool.JobHandler {
	return func(ctx context.Context) workerpool.Result {
		observation := peer.service.request()
		size := 0
		defer func() { observation.complete(size) }()
		if err := ctx.Err(); err != nil {
			return witnessErrorResult(peer, height, requestID, err, false)
		}
		ctx = client.WithBlockRequestObserver(ctx, observation)
		promise, err := blockClient.GetWitness(ctx, height, peer.peerID)
		if err != nil {
			return witnessErrorResult(peer, height, requestID, err, false)
		}
		resp, err := promise.Await()
		responder := peer
		responder.connID = attributedConn(peer.connID, observation, err)
		if err != nil {
			return witnessErrorResult(responder, height, requestID, err, false)
		}
		switch {
		case resp.Height != height:
			err = fmt.Errorf("peer sent the sidecar at height %d, requested height %d", resp.Height, height)
		case len(resp.Witness) == 0:
			err = errors.New("peer sent an empty sidecar")
		case len(resp.Witness) > maxSidecarBytes:
			err = fmt.Errorf("peer sent a sidecar of %d bytes, more than any sidecar may have", len(resp.Witness))
		}
		if err != nil {
			return witnessErrorResult(responder, height, requestID, err, true)
		}
		if len(resp.Witness) > limit {
			return witnessErrorResult(responder, height, requestID,
				fmt.Errorf("%w: %d bytes, reserved %d", errSidecarAboveReservation, len(resp.Witness), limit), false)
		}
		witness := resp.Witness
		// A repeated field leaves the allocation of its longest occurrence behind
		// the last one, and only the length is charged to the backlog.
		if cap(witness) > 2*len(witness) {
			witness = slices.Clone(witness)
		}
		size = len(witness)
		return workerpool.Result{Value: &WitnessResponse{
			PeerID:    peer.peerID,
			ConnID:    responder.connID,
			Height:    height,
			Witness:   witness,
			requestID: requestID,
		}}
	}
}
