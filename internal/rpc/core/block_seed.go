package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

// RPCBlockSeed defines the route that serves the seeds of committed blocks.
type RPCBlockSeed interface {
	BlockSeed(ctx context.Context, req *coretypes.RequestBlockInfo) (*coretypes.ResultBlockSeed, error)
}

// BlockSeed gets the seed of a committed block, with everything needed to check
// it. The node holds the seed of the latest block as soon as the quorum has
// signed it, and any other in the block after. It returns
// ErrBlockSeedNotAvailable for a block without a seed, or while the seed or the
// block is not known. If no height is provided, it gets the seed of the latest block.
func (env *Environment) BlockSeed(_ context.Context, req *coretypes.RequestBlockInfo) (*coretypes.ResultBlockSeed, error) {
	height, err := env.getHeight(env.BlockStore.Height(), (*int64)(req.Height))
	if errors.Is(err, coretypes.ErrHeightNotAvailable) || errors.Is(err, coretypes.ErrHeightExceedsChainHead) {
		return nil, fmt.Errorf("%w: %w", coretypes.ErrBlockSeedNotAvailable, err)
	}
	if err != nil {
		return nil, err
	}
	seed := env.loadBlockSeed(height)
	commit := env.BlockStore.LoadBlockCommit(height)
	if commit == nil {
		commit = env.BlockStore.LoadSeenCommitAt(height)
	}
	if seed == nil || commit == nil {
		return nil, fmt.Errorf("%w (requested height: %d)", coretypes.ErrBlockSeedNotAvailable, height)
	}
	validators, err := env.StateStore.LoadValidators(height, env.BlockStore)
	if err != nil {
		return nil, fmt.Errorf("quorum of height %d: %w", height, err)
	}
	blockID := commit.BlockID.ToProto()
	blockIDHash, err := blockID.ToCanonicalBlockID().Checksum()
	if err != nil {
		return nil, fmt.Errorf("block ID hash of height %d: %w", height, err)
	}
	return &coretypes.ResultBlockSeed{
		Height:      height,
		QuorumType:  validators.QuorumType,
		QuorumHash:  commit.QuorumHash,
		BlockIDHash: blockIDHash,
		Signature:   seed.Signature,
	}, nil
}

func (env *Environment) loadBlockSeed(height int64) *types.BlockSeed {
	if next := env.blockView(env.BlockStore.LoadBlock(height + 1)); next != nil {
		return next.LastBlockSeed
	}
	return env.BlockStore.LoadBlockSeed(height)
}
