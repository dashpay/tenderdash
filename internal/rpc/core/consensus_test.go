package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	tmtypes "github.com/dashpay/tenderdash/types"
)

// Around the activation of consensus version 3 at height H, /consensus_params
// reports at each height params that hash like the stored ones under the rule
// of their own version, so a client can check them against the block headers.
// The proposer liveness pair is left unset before activation and reported
// filled in, and explicitly set at version 3 and reported as configured.
func TestConsensusParamsHashAcrossVersion3(t *testing.T) {
	tmtypes.SetMaxConsensusVersionForTesting(t, int32(types.VersionParams_CONSENSUS_VERSION_3))
	const (
		activation    = 10
		fullHeartbeat = 2 * time.Second
		fullSilence   = 17 * time.Second
	)
	threshold := uint64(7)
	legacy := *tmtypes.DefaultConsensusParams()
	legacy.Version.ConsensusVersion = int32(types.VersionParams_CONSENSUS_VERSION_2)
	full := legacy
	full.Version.ConsensusVersion = int32(types.VersionParams_CONSENSUS_VERSION_3)
	full.Validator.VotingPowerThreshold = &threshold
	full.Timeout.ProposerHeartbeat = fullHeartbeat
	full.Timeout.ProposerSilence = fullSilence

	stateStore := sm.NewStore(dbm.NewMemDB())
	vals, _ := tmtypes.RandValidatorSet(1)
	for height := int64(activation - 2); height <= activation+1; height++ {
		params, changed := legacy, int64(activation-2)
		if height >= activation {
			params, changed = full, activation
		}
		require.NoError(t, stateStore.Save(sm.State{
			InitialHeight:                    1,
			LastBlockHeight:                  height - 1,
			ConsensusParams:                  params,
			LastHeightConsensusParamsChanged: changed,
			Validators:                       vals,
			LastValidators:                   vals,
			LastHeightValidatorsChanged:      1,
		}))
	}
	blockStore := mocks.NewBlockStore(t)
	blockStore.On("Height").Return(int64(activation + 1))
	blockStore.On("Base").Return(int64(1))
	env := &Environment{StateStore: stateStore, BlockStore: blockStore}

	for height := int64(activation - 2); height <= activation+1; height++ {
		stored, err := stateStore.LoadConsensusParams(height)
		require.NoError(t, err)
		h := coretypes.Int64(height)
		res, err := env.ConsensusParams(t.Context(), &coretypes.RequestConsensusParams{Height: &h})
		require.NoError(t, err)
		reported := res.ConsensusParams

		assert.Equal(t, stored.Version, reported.Version, "height %d", height)
		assert.Equal(t, stored.Validator, reported.Validator, "height %d", height)
		if height >= activation {
			assert.Equal(t, fullHeartbeat, reported.Timeout.ProposerHeartbeat, "height %d", height)
			assert.Equal(t, fullSilence, reported.Timeout.ProposerSilence, "height %d", height)
		} else {
			assert.NotZero(t, reported.Timeout.ProposerHeartbeat, "height %d", height)
			assert.NotZero(t, reported.Timeout.ProposerSilence, "height %d", height)
		}
		assert.Equal(t, stored.HashConsensusParams(), reported.HashConsensusParams(), "height %d", height)
	}
}
