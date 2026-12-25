package state_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/factory"
	dbm "github.com/dashpay/tenderdash/libs/db"
	tmrand "github.com/dashpay/tenderdash/libs/rand"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

func TestTxFilter(t *testing.T) {
	const maxBlockBytes = 3241
	maxTxSize := maxBlockBytes - 1132
	genDoc := factory.MinimalGenesisDoc()
	genDoc.ConsensusParams.Block.MaxBytes = maxBlockBytes
	genDoc.ConsensusParams.Evidence.MaxBytes = 1500

	// Max size of Txs is much smaller than size of block,
	// since we need to account for commits and evidence.

	testCases := []struct {
		bytes int
		isErr bool
	}{
		{0, false},
		{maxTxSize - 1, false},
		{maxTxSize, false},
		{maxTxSize + 1, true},
		{3000, true},
	}
	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			state, err := sm.MakeGenesisState(&genDoc)
			require.NoError(t, err)
			tx := types.Tx(tmrand.Bytes(tc.bytes))
			// Read MaxDataBytes, for debugging/logging only
			maxDataBytes, err := types.MaxDataBytes(state.ConsensusParams.Block.MaxBytes, nil, 0, 0, false)
			require.NoError(t, err)

			f := sm.TxPreCheckForState(state)
			if tc.isErr {
				assert.NotNil(t, f(tx), "%+v, maxDataBytes:%d", tc, maxDataBytes)
			} else {
				assert.Nil(t, f(tx), "%+v, maxDataBytes:%d", tc, maxDataBytes)
			}
		})
	}
}

// While witnesses are allowed, a block reserves room for its witness part set
// header, so the largest transaction is smaller by that much.
func TestTxFilterReservesWitnessHeader(t *testing.T) {
	genDoc := factory.MinimalGenesisDoc()
	state, err := sm.MakeGenesisState(&genDoc)
	require.NoError(t, err)
	legacyMax, err := types.MaxDataBytes(state.ConsensusParams.Block.MaxBytes, nil, 0, 0, false)
	require.NoError(t, err)

	state.ConsensusParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	state.ConsensusParams.Block.MaxWitnessBytes = 1000
	f := sm.TxPreCheckForState(state)

	// A transaction of n bytes takes n plus its tag and length in the block data.
	largest := func(maxDataBytes int64) types.Tx {
		for n := maxDataBytes; n > 0; n-- {
			if types.ComputeProtoSizeForTxs([]types.Tx{make(types.Tx, n)}) <= maxDataBytes {
				return make(types.Tx, n)
			}
		}
		return nil
	}
	fits := largest(legacyMax - types.MaxWitnessPartSetHeaderBytes)
	assert.NoError(t, f(fits))
	assert.Error(t, f(append(fits, 0)))
}

// The mempool reads the consensus parameters in force from the stored state,
// as saved after a handshake replay.
func TestConsensusParamsFromStore(t *testing.T) {
	genDoc := factory.MinimalGenesisDoc()
	state, err := sm.MakeGenesisState(&genDoc)
	require.NoError(t, err)
	state.ConsensusParams.Block.MaxBytes = 12345
	store := sm.NewStore(dbm.NewMemDB())
	require.NoError(t, store.Save(state))

	params, err := sm.ConsensusParamsFromStore(store)()
	require.NoError(t, err)
	assert.Equal(t, state.ConsensusParams, params)
}
