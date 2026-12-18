package state_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/test/dbspy"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

const (
	testConsensusV0 = int32(tmproto.VersionParams_CONSENSUS_VERSION_0)
	testConsensusV1 = int32(tmproto.VersionParams_CONSENSUS_VERSION_1)
	testConsensusV2 = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	testConsensusV3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
)

func activationStore(t *testing.T, s sm.Store) sm.ConsensusVersionActivationStore {
	t.Helper()
	as, ok := s.(sm.ConsensusVersionActivationStore)
	require.True(t, ok, "state.Store must implement ConsensusVersionActivationStore")
	return as
}

func applyActivationConsensusVersion(params *types.ConsensusParams, version int32) {
	params.Version.ConsensusVersion = version
	if version >= testConsensusV3 {
		params.Block.MaxWitnessBytes = 1 << 20
		zero := uint64(0)
		params.Validator.VotingPowerThreshold = &zero
		params.Timeout.ProposerHeartbeat = time.Second
		params.Timeout.ProposerSilence = 5 * time.Second
	}
}

func makeActivationState(t *testing.T, initialHeight, lastBlockHeight, paramsChanged int64, version int32) sm.State {
	t.Helper()
	vals, _ := types.RandValidatorSet(1)
	params := *types.DefaultConsensusParams()
	applyActivationConsensusVersion(&params, version)
	valChanged := max(initialHeight, 1)
	if lastBlockHeight > 0 {
		valChanged = lastBlockHeight + 1
	}
	return sm.State{
		ChainID:                          "activation-test",
		InitialHeight:                    initialHeight,
		LastBlockHeight:                  lastBlockHeight,
		Validators:                       vals,
		LastValidators:                   vals,
		LastHeightValidatorsChanged:      valChanged,
		ConsensusParams:                  params,
		LastHeightConsensusParamsChanged: paramsChanged,
	}
}

func TestConsensusVersionActivationGenesisAndInitChain(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, testConsensusV3)

	t.Run("height-1 genesis", func(t *testing.T) {
		db := dbspy.New(dbm.NewMemDB())
		store := sm.NewStore(db)
		as := activationStore(t, store)

		st := makeActivationState(t, 1, 0, 1, testConsensusV2)
		require.NoError(t, store.Save(st))
		require.Equal(t, 1, db.SyncWrites, "state and activation height must commit in one batch")
		require.Zero(t, db.SyncSets)

		h, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, int64(1), h)

		_, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV3)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("non-1 genesis and InitChain override", func(t *testing.T) {
		const initialHeight = int64(10)
		db := dbspy.New(dbm.NewMemDB())
		store := sm.NewStore(db)
		as := activationStore(t, store)

		// Genesis saved before InitChain at v2.
		gen := makeActivationState(t, initialHeight, 0, initialHeight, testConsensusV2)
		require.NoError(t, store.Save(gen))
		require.Equal(t, 1, db.SyncWrites)

		h, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, initialHeight, h)

		// InitChain overrides consensus version to v3 for the initial height.
		initOverride := gen.Copy()
		applyActivationConsensusVersion(&initOverride.ConsensusParams, testConsensusV3)
		initOverride.LastHeightConsensusParamsChanged = initialHeight
		require.NoError(t, store.Save(initOverride))
		require.Equal(t, 2, db.SyncWrites, "InitChain save must commit in one batch")

		h, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV3)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, initialHeight, h)

		// Superseded pre-InitChain version at the same initial height must not linger.
		_, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.False(t, ok)

		// Restart before the first block commits: genesis re-saved, then InitChain re-applied.
		require.NoError(t, store.Save(gen))
		require.NoError(t, store.Save(initOverride))
		h, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV3)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, initialHeight, h)
		_, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("invalid effective heights are not persisted", func(t *testing.T) {
		store := sm.NewStore(dbm.NewMemDB())
		as := activationStore(t, store)

		for _, initial := range []int64{0, -3} {
			st := makeActivationState(t, initial, 0, initial, testConsensusV2)
			require.NoError(t, store.Save(st))
		}
		_, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("negative version query returns error", func(t *testing.T) {
		store := sm.NewStore(dbm.NewMemDB())
		as := activationStore(t, store)

		_, _, err := as.LoadConsensusVersionActivationHeight(-1)
		require.Error(t, err)
		_, _, err = as.LoadConsensusVersionKnownFromHeight(-1)
		require.Error(t, err)
	})
}

func TestConsensusVersionActivationOrdinaryChangesIdempotenceAndPruning(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, testConsensusV3)

	rawDB := dbm.NewMemDB()
	db := dbspy.New(rawDB)
	store := sm.NewStore(db)
	as := activationStore(t, store)

	// Genesis at height 1 with v0.
	st := makeActivationState(t, 1, 0, 1, testConsensusV0)
	require.NoError(t, store.Save(st))

	// Block 1 commits upgrade v0 -> v1 (effective at height 2).
	st.LastBlockHeight = 1
	st.ConsensusParams.Version.ConsensusVersion = testConsensusV1
	st.LastHeightConsensusParamsChanged = 2
	require.NoError(t, store.Save(st))

	// Block 2 commits without param changes (v1 stays effective at 3).
	st.LastBlockHeight = 2
	require.NoError(t, store.Save(st))

	// Block 3 commits upgrade v1 -> v2 (effective at height 4).
	st.LastBlockHeight = 3
	st.ConsensusParams.Version.ConsensusVersion = testConsensusV2
	st.LastHeightConsensusParamsChanged = 4
	require.NoError(t, store.Save(st))

	// Block 4 commits upgrade v2 -> v3 (effective at height 5).
	st.LastBlockHeight = 4
	applyActivationConsensusVersion(&st.ConsensusParams, testConsensusV3)
	st.LastHeightConsensusParamsChanged = 5
	writesBefore := db.SyncWrites
	require.NoError(t, store.Save(st))
	require.Equal(t, writesBefore+1, db.SyncWrites, "activation update must share Save's batch")
	require.Zero(t, db.SyncSets)

	// Idempotent re-save of the activation block preserves the exact height.
	require.NoError(t, store.Save(st))

	// Block 5 updates MaxBytes while keeping v3 (effective at height 6); must not overwrite v3 -> 5.
	st.LastBlockHeight = 5
	st.ConsensusParams.Block.MaxBytes -= 1024
	st.LastHeightConsensusParamsChanged = 6
	require.NoError(t, store.Save(st))

	// Block 6 commits with no changes (effective at height 7).
	st.LastBlockHeight = 6
	require.NoError(t, store.Save(st))

	assertActivations := func(check sm.ConsensusVersionActivationStore) {
		t.Helper()
		want := map[int32]int64{
			testConsensusV0: 1,
			testConsensusV1: 2,
			testConsensusV2: 4,
			testConsensusV3: 5,
		}
		for ver, wantH := range want {
			got, ok, err := check.LoadConsensusVersionActivationHeight(ver)
			require.NoError(t, err, "version %d", ver)
			assert.True(t, ok, "version %d", ver)
			assert.Equal(t, wantH, got, "version %d", ver)
		}
	}
	assertActivations(as)

	// Prune states past v3 activation (retainHeight = 6 deletes params for heights 1..5).
	require.NoError(t, store.PruneStates(6))
	for h := int64(1); h < 6; h++ {
		_, err := store.LoadConsensusParams(h)
		require.Error(t, err, "consensus params at height %d must be pruned", h)
	}
	assertActivations(as)

	// Reopen a fresh store over the same DB and verify activations persist.
	reopened := activationStore(t, sm.NewStore(rawDB))
	assertActivations(reopened)
}

func TestConsensusVersionActivationBootstrap(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, testConsensusV3)

	t.Run("bootstrap on v3 records known lower bound without inventing activation", func(t *testing.T) {
		rawDB := dbm.NewMemDB()
		db := dbspy.New(rawDB)
		store := sm.NewStore(db)
		as := activationStore(t, store)

		// A pre-sync genesis save (as node startup does before state sync) must not
		// leave an unverified activation entry after Bootstrap.
		gen := makeActivationState(t, 1, 0, 1, testConsensusV3)
		require.NoError(t, store.Save(gen))

		boot := makeActivationState(t, 1, 100, 101, testConsensusV3)
		writesBefore := db.SyncWrites
		require.NoError(t, store.Bootstrap(boot))
		require.Equal(t, writesBefore+1, db.SyncWrites, "Bootstrap metadata must share Bootstrap's batch")
		require.Zero(t, db.SyncSets)

		assertBound := func(check sm.ConsensusVersionActivationStore) {
			t.Helper()
			_, ok, err := check.LoadConsensusVersionActivationHeight(testConsensusV3)
			require.NoError(t, err)
			assert.False(t, ok, "Bootstrap must not invent historical activation height")

			knownFrom, ok, err := check.LoadConsensusVersionKnownFromHeight(testConsensusV3)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, int64(101), knownFrom)
		}
		assertBound(as)

		// Re-saving bootstrapped state before executing block 101 keeps the distinction intact.
		require.NoError(t, store.Save(boot))
		assertBound(as)

		// Executing block 101 with a non-version param update at 102 keeps activation absent
		// and retains the bootstrap lower bound across pruning and reopen.
		next := boot.Copy()
		next.LastBlockHeight = 101
		next.ConsensusParams.Block.MaxBytes -= 1024
		next.LastHeightConsensusParamsChanged = 102
		require.NoError(t, store.Save(next))

		require.NoError(t, store.PruneStates(102))
		_, err := store.LoadConsensusParams(101)
		require.Error(t, err)

		assertBound(as)
		assertBound(activationStore(t, sm.NewStore(rawDB)))
	})

	t.Run("bootstrap on v2 then upgrade to v3 records exact activation height", func(t *testing.T) {
		rawDB := dbm.NewMemDB()
		store := sm.NewStore(rawDB)
		as := activationStore(t, store)

		boot := makeActivationState(t, 1, 100, 101, testConsensusV2)
		require.NoError(t, store.Bootstrap(boot))

		_, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.False(t, ok)
		_, ok, err = as.LoadConsensusVersionKnownFromHeight(testConsensusV3)
		require.NoError(t, err)
		assert.False(t, ok, "v2 bootstrap must not claim a v3 lower bound")

		// Block 101 stays on v2.
		st := boot.Copy()
		st.LastBlockHeight = 101
		require.NoError(t, store.Save(st))

		// Block 102 upgrades v2 -> v3, effective at 103.
		st.LastBlockHeight = 102
		applyActivationConsensusVersion(&st.ConsensusParams, testConsensusV3)
		st.LastHeightConsensusParamsChanged = 103
		require.NoError(t, store.Save(st))

		_, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV2)
		require.NoError(t, err)
		assert.False(t, ok, "v2 was already active before bootstrap")
		_, ok, err = as.LoadConsensusVersionKnownFromHeight(testConsensusV3)
		require.NoError(t, err)
		assert.False(t, ok)

		h, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV3)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, int64(103), h)
	})
}

func TestConsensusVersionActivationRollbackClearsFutureEntry(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, testConsensusV3)

	rawDB := dbm.NewMemDB()
	store := sm.NewStore(rawDB)
	as := activationStore(t, store)

	// Genesis v2 at height 1.
	st := makeActivationState(t, 1, 0, 1, testConsensusV2)
	require.NoError(t, store.Save(st))

	// Blocks 1..2 stay on v2.
	for h := int64(1); h <= 2; h++ {
		st.LastBlockHeight = h
		require.NoError(t, store.Save(st))
	}

	// Block 3 upgrades v2 -> v3 effective at height 4.
	v2Params := st.ConsensusParams
	st.LastBlockHeight = 3
	applyActivationConsensusVersion(&st.ConsensusParams, testConsensusV3)
	st.LastHeightConsensusParamsChanged = 4
	require.NoError(t, store.Save(st))

	got, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV3)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(4), got)

	// Simulate Rollback of block 3: state returns to LastBlockHeight=2 (effective height 3) with v2.
	rolledBack := st.Copy()
	rolledBack.LastBlockHeight = 2
	rolledBack.ConsensusParams = v2Params
	rolledBack.LastHeightConsensusParamsChanged = 3
	require.NoError(t, store.Save(rolledBack))

	// v3 activation at 4 is cleared while v2 at 1 remains.
	_, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV3)
	require.NoError(t, err)
	assert.False(t, ok)

	got, ok, err = as.LoadConsensusVersionActivationHeight(testConsensusV2)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int64(1), got)
}

type interceptGetDB struct {
	dbm.DB
	onGet func(key []byte) error
}

func (db *interceptGetDB) Get(key []byte) ([]byte, error) {
	if db.onGet != nil {
		if err := db.onGet(key); err != nil {
			return nil, err
		}
	}
	return db.DB.Get(key)
}

func TestConsensusVersionActivationPropagatesDBReadError(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, testConsensusV3)

	readErr := errors.New("injected db read error")

	for _, tc := range []struct {
		name            string
		changeAtHeight2 bool
	}{
		{name: "direct previous params read fails", changeAtHeight2: true},
		{name: "indirected previous params read fails", changeAtHeight2: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &interceptGetDB{DB: dbm.NewMemDB()}
			store := sm.NewStore(db)
			as := activationStore(t, store)

			// Genesis v2 at height 1.
			st := makeActivationState(t, 1, 0, 1, testConsensusV2)
			require.NoError(t, store.Save(st))

			// Block 1 stays on v2; optionally writes direct params at height 2.
			st.LastBlockHeight = 1
			if tc.changeAtHeight2 {
				st.ConsensusParams.Block.MaxBytes -= 1024
				st.LastHeightConsensusParamsChanged = 2
			}
			require.NoError(t, store.Save(st))

			// Capture the final key LoadConsensusParams(2) reads (direct key or LastHeightChanged target).
			var readKeys [][]byte
			db.onGet = func(key []byte) error {
				readKeys = append(readKeys, append([]byte(nil), key...))
				return nil
			}
			_, err := store.LoadConsensusParams(2)
			require.NoError(t, err)
			require.NotEmpty(t, readKeys)
			failKey := readKeys[len(readKeys)-1]

			// Block 2 upgrades v2 -> v3 effective at height 3 while the DB read fails.
			upgrade := st.Copy()
			upgrade.LastBlockHeight = 2
			applyActivationConsensusVersion(&upgrade.ConsensusParams, testConsensusV3)
			upgrade.LastHeightConsensusParamsChanged = 3

			db.onGet = func(key []byte) error {
				if bytes.Equal(key, failKey) {
					return readErr
				}
				return nil
			}
			err = store.Save(upgrade)
			require.ErrorIs(t, err, readErr, "Save must propagate DB read error instead of dropping activation write")

			// State and activation were not committed; retrying after the error clears records v3 -> 3.
			db.onGet = nil
			loaded, err := store.Load()
			require.NoError(t, err)
			assert.Equal(t, int64(1), loaded.LastBlockHeight)
			_, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV3)
			require.NoError(t, err)
			assert.False(t, ok)

			require.NoError(t, store.Save(upgrade))
			h, ok, err := as.LoadConsensusVersionActivationHeight(testConsensusV3)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, int64(3), h)
		})
	}
}
