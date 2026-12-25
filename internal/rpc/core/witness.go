package core

import (
	"context"
	"errors"
	"fmt"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

const segregatedWitnessVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)

// blockSeedVersion is the consensus version that gives blocks a seed.
const blockSeedVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_4)

// witnessBasesAtStore is an optional block store interface that computes both
// witness bases as of a given height from a single consistent snapshot.
type witnessBasesAtStore interface {
	WitnessBasesAt(maxHeight int64) (witnessBase, validatedBase int64, ok bool)
}

var _ witnessBasesAtStore = (*store.BlockStore)(nil)

// RPCWitness defines the routes that serve witnesses from the block store.
type RPCWitness interface {
	BlockWitness(ctx context.Context, req *coretypes.RequestBlockInfo) (*coretypes.ResultBlockWitness, error)
}

// checkWitnessesInForce reports whether the segregated witness rules are known
// to apply at height (see checkVersionInForce).
func (env *Environment) checkWitnessesInForce(height int64) (bool, error) {
	return env.checkVersionInForce(height, segregatedWitnessVersion)
}

// checkVersionInForce reports whether consensus version, or a later one, is
// known to apply at height. When the state store records the non-pruned
// activation height of version, height is compared directly against it, so
// pruning blocks and consensus parameters past activation never loses the
// boundary. Otherwise, including if reading the activation record fails, it
// checks the stored consensus parameters at height and, if those are absent,
// any non-pruned state-sync bootstrap lower bound of version, never inferring a
// pruned height's version from later base or tip parameters and never
// backdating a bootstrap bound to heights before bootstrap. When consensus
// parameters for height are absent and reading activation or bootstrap history
// fails without a bootstrap bound covering height, it returns a wrapped error
// instead of treating the height as legacy.
func (env *Environment) checkVersionInForce(height int64, version int32) (bool, error) {
	if env.StateStore == nil {
		return false, nil
	}
	as, hasActivationStore := env.StateStore.(sm.ConsensusVersionActivationStore)
	var activationErr error
	if hasActivationStore {
		activationHeight, found, err := as.LoadConsensusVersionActivationHeight(version)
		if err != nil {
			activationErr = err
		} else if found {
			return height >= activationHeight, nil
		}
	}
	params, paramsErr := env.StateStore.LoadConsensusParams(height)
	if paramsErr == nil {
		if activationErr != nil && env.Logger != nil {
			env.Logger.Warn("failed to load consensus version activation height; using consensus params for height",
				"height", height, "err", activationErr)
		}
		return params.Version.ConsensusVersion >= version, nil
	}
	if hasActivationStore {
		knownFrom, found, knownErr := as.LoadConsensusVersionKnownFromHeight(version)
		if knownErr != nil {
			if activationErr != nil {
				return false, fmt.Errorf(
					"load consensus version activation height: %w; known-from height: %w",
					activationErr, knownErr,
				)
			}
			return false, fmt.Errorf("load consensus version known-from height: %w", knownErr)
		}
		if found && height >= knownFrom {
			if activationErr != nil && env.Logger != nil {
				env.Logger.Warn("failed to load consensus version activation height; using known consensus version height",
					"height", height, "known_from", knownFrom, "err", activationErr)
			}
			return true, nil
		}
	}
	if activationErr != nil {
		return false, fmt.Errorf("load consensus version activation height: %w", activationErr)
	}
	if env.Logger != nil {
		env.Logger.Debug("witness fields hidden: no consensus params for height",
			"height", height, "err", paramsErr)
	}
	return false, nil
}

// witnessesInForce reports whether the segregated witness rules are known to
// apply at height for callers that degrade best-effort rather than failing the
// request on activation-history read errors.
func (env *Environment) witnessesInForce(height int64) bool {
	return env.versionInForce(height, segregatedWitnessVersion)
}

// versionInForce is witnessesInForce for any consensus version.
func (env *Environment) versionInForce(height int64, version int32) bool {
	inForce, err := env.checkVersionInForce(height, version)
	if err != nil {
		if env.Logger != nil {
			env.Logger.Error("block fields hidden: failed to determine whether a consensus version applies",
				"height", height, "version", version, "err", err)
		}
		return false
	}
	return inForce
}

// blockView returns block without the fields that the rules in force at its
// height do not define. Stored block bytes from before activation may carry
// what a peer sent there, which releases without the field ignore. block must
// not be shared: it is changed in place.
func (env *Environment) blockView(block *types.Block) *types.Block {
	if block == nil {
		return nil
	}
	if block.WitnessPartSetHeader != nil && !env.witnessesInForce(block.Height) {
		block.WitnessPartSetHeader = nil
	}
	if block.LastBlockSeed != nil && !env.versionInForce(block.Height, blockSeedVersion) {
		block.LastBlockSeed = nil
	}
	return block
}

// setTxWitness sets the witness of res, a committed transaction, from the
// stored sidecar of its block, or marks it as not held. Only an envelope has a
// witness, and only where the rules are in force.
func (env *Environment) setTxWitness(res *coretypes.ResultTx) error {
	if !types.IsEnvelope(res.Tx) {
		return nil
	}
	inForce, err := env.checkWitnessesInForce(res.Height)
	if err != nil {
		return fmt.Errorf("segregated witness applicability at height %d: %w", res.Height, err)
	}
	if !inForce {
		return nil
	}
	meta := env.BlockStore.LoadBlockMeta(res.Height)
	if meta == nil {
		res.WitnessNotHeld = true
		return nil
	}
	sidecar, err := env.BlockStore.ReadWitnessData(res.Height)
	if err != nil {
		if !errors.Is(err, store.ErrCorruptRecord) {
			return fmt.Errorf("read witness sidecar at height %d: %w", res.Height, err)
		}
		env.markCorruptTxWitness(res, err)
		return nil
	}
	if sidecar == nil {
		res.WitnessNotHeld = true
		return nil
	}
	if meta.NumTxs < 0 {
		env.markCorruptTxWitness(res, fmt.Errorf("negative transaction count %d", meta.NumTxs))
		return nil
	}
	witnesses, err := types.DecodeWitnessData(sidecar, meta.NumTxs)
	switch {
	case err != nil:
		env.markCorruptTxWitness(res, err)
	case len(witnesses) != meta.NumTxs:
		env.markCorruptTxWitness(res, fmt.Errorf("%d entries for %d transactions", len(witnesses), meta.NumTxs))
	case int64(res.Index) >= int64(len(witnesses)):
		env.markCorruptTxWitness(res, fmt.Errorf("transaction index %d out of range for %d entries", res.Index, len(witnesses)))
	case len(witnesses[res.Index]) == 0:
		env.markCorruptTxWitness(res, fmt.Errorf("empty witness for envelope at index %d", res.Index))
	default:
		res.Witness = witnesses[res.Index]
	}
	return nil
}

func (env *Environment) markCorruptTxWitness(res *coretypes.ResultTx, err error) {
	res.WitnessNotHeld = true
	if env.Logger != nil {
		env.Logger.Error("corrupt witness sidecar for indexed transaction", "height", res.Height, "err", err)
	}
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
	if result.Sidecar = env.BlockStore.LoadWitnessData(height); result.Sidecar == nil {
		return nil, fmt.Errorf("%w (requested height: %d)", coretypes.ErrWitnessNotHeld, height)
	}
	return result, nil
}
