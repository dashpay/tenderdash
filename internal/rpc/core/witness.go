package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/dashpay/tenderdash/internal/store"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

// witnessStore is the part of the block store that serves witness sidecars.
// A block store that does not implement it holds no sidecar.
type witnessStore interface {
	LoadWitnessData(height int64) []byte
	WitnessBase() (int64, bool)
	ValidatedBase() (int64, bool)
}

// witnessBasesAtStore is an optional block store interface that computes both
// witness bases as of a given height from a single consistent snapshot.
type witnessBasesAtStore interface {
	WitnessBasesAt(maxHeight int64) (witnessBase, validatedBase int64, ok bool)
}

var (
	_ witnessStore        = (*store.BlockStore)(nil)
	_ witnessBasesAtStore = (*store.BlockStore)(nil)
)

// RPCWitness defines the routes that serve witnesses from the block store.
type RPCWitness interface {
	BlockWitness(ctx context.Context, req *coretypes.RequestBlockInfo) (*coretypes.ResultBlockWitness, error)
}

// witnessesInForce reports whether the segregated witness rules apply, or may
// apply, to the block at height. Pruning a block prunes the consensus params
// of its height; the consensus version never decreases, so the version at the
// lowest stored block, or at the latest one if a later prune removed those
// params, bounds it then: below 3 there means below 3 at height, and 3 or
// higher means the rules may have applied.
func (env *Environment) witnessesInForce(height int64) bool {
	if env.StateStore == nil {
		return false
	}
	params, err := env.StateStore.LoadConsensusParams(height)
	for _, later := range []int64{env.BlockStore.Base(), env.BlockStore.Height()} {
		if err != nil && later > height {
			params, err = env.StateStore.LoadConsensusParams(later)
		}
	}
	if err != nil {
		env.Logger.Debug("witness fields hidden: no consensus params at or above the height",
			"height", height, "err", err)
		return false
	}
	return params.Version.SegregatedWitnessEnabled()
}

// blockView returns block without the witness fields that the rules in force
// at its height do not define. Stored block bytes from before activation may
// carry a commitment sent by a peer, which releases without segregated witness
// ignore. block must not be shared: it is changed in place.
func (env *Environment) blockView(block *types.Block) *types.Block {
	if block != nil && block.WitnessPartSetHeader != nil && !env.witnessesInForce(block.Height) {
		block.WitnessPartSetHeader = nil
	}
	return block
}

// loadSidecar returns the stored sidecar of the block at height, or nil if the
// node does not hold it.
func (env *Environment) loadSidecar(height int64) []byte {
	if ws, ok := env.BlockStore.(witnessStore); ok {
		return ws.LoadWitnessData(height)
	}
	return nil
}

// setTxWitness sets the witness of res, a committed transaction, from the
// stored sidecar of its block, or marks it as not held. Only an envelope has a
// witness, and only where the rules are in force.
func (env *Environment) setTxWitness(res *coretypes.ResultTx) error {
	if !types.IsEnvelope(res.Tx) || !env.witnessesInForce(res.Height) {
		return nil
	}
	meta := env.BlockStore.LoadBlockMeta(res.Height)
	var sidecar []byte
	if meta != nil {
		sidecar = env.loadSidecar(res.Height)
	}
	if sidecar == nil {
		res.WitnessNotHeld = true
		return nil
	}
	witnesses, err := types.DecodeWitnessData(sidecar, meta.NumTxs)
	if err != nil {
		return fmt.Errorf("stored sidecar of height %d: %w", res.Height, err)
	}
	if len(witnesses) != meta.NumTxs || int64(res.Index) >= int64(len(witnesses)) {
		return fmt.Errorf("stored sidecar of height %d has %d witnesses for %d transactions",
			res.Height, len(witnesses), meta.NumTxs)
	}
	res.Witness = witnesses[res.Index]
	return nil
}

// BlockWitness gets the witness sidecar of a block, as it was committed: the
// encoded WitnessData. The result has no sidecar for a block without one. It
// returns ErrWitnessNotHeld for a sidecar the node does not hold, including
// that of a block it does not hold, below its base.
// If no height is provided, it gets the sidecar of the latest block.
func (env *Environment) BlockWitness(_ context.Context, req *coretypes.RequestBlockInfo) (*coretypes.ResultBlockWitness, error) {
	height, err := env.getHeight(env.BlockStore.Height(), (*int64)(req.Height))
	if errors.Is(err, coretypes.ErrHeightNotAvailable) {
		return nil, fmt.Errorf("%w: %w", coretypes.ErrWitnessNotHeld, err)
	}
	if err != nil {
		return nil, err
	}
	block := env.blockView(env.BlockStore.LoadBlock(height))
	if block == nil {
		return nil, fmt.Errorf("%w: no block (requested height: %d)", coretypes.ErrWitnessNotHeld, height)
	}
	result := &coretypes.ResultBlockWitness{Height: height}
	if block.WitnessPartSetHeader == nil {
		return result, nil
	}
	if result.Sidecar = env.loadSidecar(height); result.Sidecar == nil {
		return nil, fmt.Errorf("%w (requested height: %d)", coretypes.ErrWitnessNotHeld, height)
	}
	return result, nil
}
