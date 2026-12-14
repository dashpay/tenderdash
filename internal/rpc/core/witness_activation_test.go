package core

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	abci "github.com/dashpay/tenderdash/abci/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	"github.com/dashpay/tenderdash/internal/state/indexer/sink/kv"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

func newDiskRPCStores(t *testing.T, dir string) (sm.Store, *store.BlockStore, indexer.EventSink, func()) {
	t.Helper()
	stateDB, err := dbm.NewGoLevelDB("state", dir)
	require.NoError(t, err)
	blockDB, err := dbm.NewGoLevelDB("blockstore", dir)
	require.NoError(t, err)
	txDB, err := dbm.NewGoLevelDB("tx_index", dir)
	require.NoError(t, err)

	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(blockDB)
	sink := kv.NewEventSink(txDB)
	closeAll := func() {
		require.NoError(t, stateStore.Close())
		require.NoError(t, blockStore.Close())
		require.NoError(t, txDB.Close())
	}
	return stateStore, blockStore, sink, closeAll
}

func newActivationRPCEnv(t *testing.T, ss sm.Store, bs *store.BlockStore, es indexer.EventSink) *Environment {
	t.Helper()
	proxyApp := clientmocks.NewClient(t)
	proxyApp.On("Info", mock.Anything, mock.Anything).Return(nil, errors.New("no app")).Maybe()
	return &Environment{
		StateStore: ss,
		BlockStore: bs,
		EventSinks: []indexer.EventSink{es},
		ProxyApp:   proxyApp,
		Logger:     log.NewNopLogger(),
	}
}

func makeRPCState(t *testing.T, initialHeight, lastBlockHeight, paramsChanged int64, version int32) sm.State {
	t.Helper()
	vals, _ := types.RandValidatorSet(1)
	params := *types.DefaultConsensusParams()
	params.Version.ConsensusVersion = version
	if version >= consensusVersion3 {
		params.Block.MaxWitnessBytes = 1 << 20
	}
	valChanged := max(initialHeight, 1)
	if lastBlockHeight > 0 {
		valChanged = lastBlockHeight + 1
	}
	return sm.State{
		ChainID:                          "rpc-activation",
		InitialHeight:                    initialHeight,
		LastBlockHeight:                  lastBlockHeight,
		Validators:                       vals,
		LastValidators:                   vals,
		LastHeightValidatorsChanged:      valChanged,
		ConsensusParams:                  params,
		LastHeightConsensusParamsChanged: paramsChanged,
	}
}

func saveSingleTxBlock(
	t *testing.T,
	bs *store.BlockStore,
	sink indexer.EventSink,
	height int64,
	held witnessHeld,
	tx types.Tx,
	witness []byte,
) *types.Block {
	t.Helper()
	var sidecar []byte
	if held != noSidecar {
		sidecar = types.WitnessData{witness}.Encode()
	}
	return saveWitnessBlock(t, bs, sink, height, held, types.Txs{tx}, sidecar)
}

// TestTxRealPruningAcrossActivationAndReopen exercises real BlockStore and
// StateStore pruning across the v3 activation boundary (before, boundary, and
// after), and repeats every /tx, /block, and /status read after closing and
// reopening the on-disk databases.
func TestTxRealPruningAcrossActivationAndReopen(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)

	dir := t.TempDir()
	stateStore, blockStore, sink, closeAll := newDiskRPCStores(t, dir)

	preTx1 := witnessEnvelope([]byte("pre-v3-height-1"))
	preTx2 := witnessEnvelope([]byte("pre-v3-height-2"))
	w3 := []byte("witness-height-3")
	env3 := witnessEnvelope(w3)
	w4 := []byte("witness-height-4")
	env4 := witnessEnvelope(w4)
	w5 := []byte("witness-height-5")
	env5 := witnessEnvelope(w5)
	plain6 := types.Tx("plain-height-6")

	// Genesis at height 1 under v2.
	st := makeRPCState(t, 1, 0, 1, consensusVersion2)
	require.NoError(t, stateStore.Save(st))

	// Height 1 (v2): pre-v3 envelope-prefixed tx.
	saveSingleTxBlock(t, blockStore, sink, 1, legacyCommitment, preTx1, []byte("unused-1"))
	st.LastBlockHeight = 1
	require.NoError(t, stateStore.Save(st))

	// Height 2 (v2): pre-v3 boundary (A-1); commits upgrade v2 -> v3 effective at height 3.
	saveSingleTxBlock(t, blockStore, sink, 2, legacyCommitment, preTx2, []byte("unused-2"))
	st.LastBlockHeight = 2
	st.ConsensusParams.Version.ConsensusVersion = consensusVersion3
	st.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
	st.LastHeightConsensusParamsChanged = 3
	require.NoError(t, stateStore.Save(st))

	// Height 3 (v3): activation boundary (A=3).
	saveSingleTxBlock(t, blockStore, sink, 3, validatedHeld, env3, w3)
	st.LastBlockHeight = 3
	require.NoError(t, stateStore.Save(st))

	// Height 4 (v3): updates MaxBytes effective at height 5 so PruneStates(5) deletes heights 1..4.
	saveSingleTxBlock(t, blockStore, sink, 4, validatedHeld, env4, w4)
	st.LastBlockHeight = 4
	st.ConsensusParams.Block.MaxBytes -= 1024
	st.LastHeightConsensusParamsChanged = 5
	require.NoError(t, stateStore.Save(st))

	// Height 5 (v3): retained unpruned block with held sidecar.
	saveSingleTxBlock(t, blockStore, sink, 5, validatedHeld, env5, w5)
	st.LastBlockHeight = 5
	require.NoError(t, stateStore.Save(st))

	// Height 6 (v3): latest plain block.
	saveSingleTxBlock(t, blockStore, sink, 6, noSidecar, plain6, nil)
	st.LastBlockHeight = 6
	require.NoError(t, stateStore.Save(st))

	// Real pruning past activation: blocks and consensus params for heights 1..4 are gone.
	_, err := blockStore.PruneBlocks(5)
	require.NoError(t, err)
	require.NoError(t, stateStore.PruneStates(5))
	for h := int64(1); h < 5; h++ {
		_, err := stateStore.LoadConsensusParams(h)
		require.Error(t, err, "consensus params at height %d must be pruned", h)
	}

	assertReads := func(label string, env *Environment) {
		t.Helper()
		t.Run(label, func(t *testing.T) {
			cases := []struct {
				name        string
				tx          types.Tx
				wantWitness []byte
				wantNotHeld bool
			}{
				{name: "pruned pre-v3 height 1", tx: preTx1},
				{name: "pruned pre-v3 boundary height 2", tx: preTx2},
				{name: "pruned activation boundary height 3", tx: env3, wantNotHeld: true},
				{name: "pruned post-v3 height 4", tx: env4, wantNotHeld: true},
				{name: "retained post-v3 height 5", tx: env5, wantWitness: w5},
				{name: "retained plain height 6", tx: plain6},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					assertTxWitness(t, env, tc.tx, false, tc.wantWitness, tc.wantNotHeld)
				})
			}

			h5 := coretypes.Int64(5)
			blk, err := env.Block(t.Context(), &coretypes.RequestBlockInfo{Height: &h5})
			require.NoError(t, err)
			require.NotNil(t, blk.Block)
			assert.NotNil(t, blk.Block.WitnessPartSetHeader)

			status, err := env.Status(t.Context())
			require.NoError(t, err)
			assert.Equal(t, int64(6), status.SyncInfo.LatestBlockHeight)
			assert.Equal(t, int64(5), status.SyncInfo.WitnessBase)
			assert.Equal(t, int64(5), status.SyncInfo.ValidatedBase)
		})
	}

	assertReads("before reopen", newActivationRPCEnv(t, stateStore, blockStore, sink))
	closeAll()

	stateStore2, blockStore2, sink2, closeAll2 := newDiskRPCStores(t, dir)
	defer closeAll2()
	assertReads("after reopen", newActivationRPCEnv(t, stateStore2, blockStore2, sink2))
}

// TestTxStateSyncedNodeWitnessApplicability verifies /tx and /block on
// state-synced nodes: a post-v3 bootstrap records only a known-v3 lower bound
// at the first locally executed height (never inventing activation or
// backdating to older heights), and a pre-v3 bootstrap records exact activation
// once v3 activates.
func TestTxStateSyncedNodeWitnessApplicability(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)

	t.Run("bootstrapped already on v3", func(t *testing.T) {
		dir := t.TempDir()
		stateStore, blockStore, sink, closeAll := newDiskRPCStores(t, dir)

		const snapHeight = int64(10)
		boot := makeRPCState(t, 1, snapHeight, snapHeight+1, consensusVersion3)
		require.NoError(t, stateStore.Bootstrap(boot))

		assertBootstrapMeta := func(ss sm.Store) {
			t.Helper()
			as, ok := ss.(sm.ConsensusVersionActivationStore)
			require.True(t, ok)
			_, found, err := as.LoadConsensusVersionActivationHeight(consensusVersion3)
			require.NoError(t, err)
			assert.False(t, found, "Bootstrap must not invent v3 activation height")

			knownFrom, found, err := as.LoadConsensusVersionKnownFromHeight(consensusVersion3)
			require.NoError(t, err)
			assert.True(t, found)
			assert.Equal(t, snapHeight+1, knownFrom)
		}
		assertBootstrapMeta(stateStore)

		// Pre-bootstrap heights (9 indexed without block, 10 snapshot height backfilled with
		// a peer-supplied commitment) must never be backdated as v3.
		preTx9 := witnessEnvelope([]byte("pre-bootstrap-9"))
		require.NoError(t, sink.IndexTxEvents([]*abci.TxResult{{
			Height: 9,
			Index:  0,
			Tx:     preTx9,
			Result: abci.ExecTxResult{Code: abci.CodeTypeOK, Data: []byte("ok")},
		}}))
		preTx10 := witnessEnvelope([]byte("pre-bootstrap-10"))
		saveSingleTxBlock(t, blockStore, sink, snapHeight, legacyCommitment, preTx10, []byte("unused-10"))

		w11 := []byte("witness-11")
		env11 := witnessEnvelope(w11)
		w13 := []byte("witness-13")
		env13 := witnessEnvelope(w13)

		// First locally executed & indexed block after snapshot is height 11 (v3).
		saveSingleTxBlock(t, blockStore, sink, 11, validatedHeld, env11, w11)
		st := boot.Copy()
		st.LastBlockHeight = 11
		require.NoError(t, stateStore.Save(st))

		// Height 12 updates MaxBytes keeping v3 effective at 13 so PruneStates(13) deletes height 11 params.
		saveSingleTxBlock(t, blockStore, sink, 12, noSidecar, types.Tx("plain-12"), nil)
		st.LastBlockHeight = 12
		st.ConsensusParams.Block.MaxBytes -= 1024
		st.LastHeightConsensusParamsChanged = 13
		require.NoError(t, stateStore.Save(st))

		saveSingleTxBlock(t, blockStore, sink, 13, validatedHeld, env13, w13)
		st.LastBlockHeight = 13
		require.NoError(t, stateStore.Save(st))

		// Before pruning, backfilled snapshot height 10 must hide its unattested commitment.
		envBeforePrune := newActivationRPCEnv(t, stateStore, blockStore, sink)
		h10 := coretypes.Int64(snapHeight)
		blk10, err := envBeforePrune.Block(t.Context(), &coretypes.RequestBlockInfo{Height: &h10})
		require.NoError(t, err)
		assert.Nil(t, blk10.Block.WitnessPartSetHeader, "pre-bootstrap height must not be attested as v3")

		// Prune heights 10..12.
		_, err = blockStore.PruneBlocks(13)
		require.NoError(t, err)
		require.NoError(t, stateStore.PruneStates(13))
		_, err = stateStore.LoadConsensusParams(11)
		require.Error(t, err)

		check := func(ss sm.Store, bs *store.BlockStore, es indexer.EventSink) {
			assertBootstrapMeta(ss)
			env := newActivationRPCEnv(t, ss, bs, es)
			// Pre-bootstrap heights must never be backdated.
			assertTxWitness(t, env, preTx9, false, nil, false)
			assertTxWitness(t, env, preTx10, false, nil, false)
			// Pruned locally executed post-bootstrap height 11 reports witness_not_held.
			assertTxWitness(t, env, env11, false, nil, true)
			// Retained post-bootstrap height 13 returns its witness.
			assertTxWitness(t, env, env13, false, w13, false)
		}

		check(stateStore, blockStore, sink)
		closeAll()

		stateStore2, blockStore2, sink2, closeAll2 := newDiskRPCStores(t, dir)
		defer closeAll2()
		check(stateStore2, blockStore2, sink2)
	})

	t.Run("bootstrapped on v2 without activation history then activates v3", func(t *testing.T) {
		stateStore := sm.NewStore(dbm.NewMemDB())
		blockStore := store.NewBlockStore(dbm.NewMemDB())
		sink := kv.NewEventSink(dbm.NewMemDB())
		env := newActivationRPCEnv(t, stateStore, blockStore, sink)

		boot := makeRPCState(t, 1, 10, 11, consensusVersion2)
		require.NoError(t, stateStore.Bootstrap(boot))

		preTx11 := witnessEnvelope([]byte("pre-v3-11"))
		saveSingleTxBlock(t, blockStore, sink, 11, legacyCommitment, preTx11, []byte("unused"))
		st := boot.Copy()
		st.LastBlockHeight = 11
		require.NoError(t, stateStore.Save(st))

		// Block 12 stays on v2 and updates MaxBytes effective at 13 so pruning below 13 deletes height 11 params.
		saveSingleTxBlock(t, blockStore, sink, 12, noSidecar, types.Tx("plain-12"), nil)
		st.LastBlockHeight = 12
		st.ConsensusParams.Block.MaxBytes -= 1024
		st.LastHeightConsensusParamsChanged = 13
		require.NoError(t, stateStore.Save(st))

		saveSingleTxBlock(t, blockStore, sink, 13, noSidecar, types.Tx("plain-13"), nil)
		st.LastBlockHeight = 13
		require.NoError(t, stateStore.Save(st))

		// Prune heights 11..12 while still on v2: no v3 activation yields no witness.
		_, err := blockStore.PruneBlocks(13)
		require.NoError(t, err)
		require.NoError(t, stateStore.PruneStates(13))
		_, err = stateStore.LoadConsensusParams(11)
		require.Error(t, err)
		assertTxWitness(t, env, preTx11, false, nil, false)

		// Block 14 upgrades v2 -> v3 effective at height 15.
		saveSingleTxBlock(t, blockStore, sink, 14, noSidecar, types.Tx("plain-14"), nil)
		st.LastBlockHeight = 14
		st.ConsensusParams.Version.ConsensusVersion = consensusVersion3
		st.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
		st.LastHeightConsensusParamsChanged = 15
		require.NoError(t, stateStore.Save(st))

		w15 := []byte("witness-15")
		env15 := witnessEnvelope(w15)
		saveSingleTxBlock(t, blockStore, sink, 15, validatedHeld, env15, w15)
		st.LastBlockHeight = 15
		st.ConsensusParams.Block.MaxBytes -= 1024
		st.LastHeightConsensusParamsChanged = 16
		require.NoError(t, stateStore.Save(st))

		saveSingleTxBlock(t, blockStore, sink, 16, noSidecar, types.Tx("plain-16"), nil)
		st.LastBlockHeight = 16
		require.NoError(t, stateStore.Save(st))

		// Prune past v3 activation (retainHeight = 16).
		_, err = blockStore.PruneBlocks(16)
		require.NoError(t, err)
		require.NoError(t, stateStore.PruneStates(16))

		// Height 11 stays without witnesses; height 15 (activation boundary) reports witness_not_held.
		assertTxWitness(t, env, preTx11, false, nil, false)
		assertTxWitness(t, env, env15, false, nil, true)
	})
}

// TestBlockAndStatusAtActivationBoundary checks that /block and /status stay
// legacy right before activation even after the preceding block has persisted
// the next height's v3 activation, and flip on at the activation block itself.
func TestBlockAndStatusAtActivationBoundary(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)

	stateStore := sm.NewStore(dbm.NewMemDB())
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	sink := kv.NewEventSink(dbm.NewMemDB())
	env := newActivationRPCEnv(t, stateStore, blockStore, sink)

	// Genesis v2 at height 1.
	st := makeRPCState(t, 1, 0, 1, consensusVersion2)
	require.NoError(t, stateStore.Save(st))

	// Block 1 runs under v2 with a peer-supplied commitment, and upgrades to v3 effective at height 2.
	saveSingleTxBlock(t, blockStore, sink, 1, legacyCommitment, legacyMarkerTx, []byte("unused"))
	st.LastBlockHeight = 1
	st.ConsensusParams.Version.ConsensusVersion = consensusVersion3
	st.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
	st.LastHeightConsensusParamsChanged = 2
	require.NoError(t, stateStore.Save(st))

	// At latestHeight=1 (before block 2 commits), v3->2 is already stored, yet height 1 is still pre-v3.
	h1 := coretypes.Int64(1)
	blk1, err := env.Block(t.Context(), &coretypes.RequestBlockInfo{Height: &h1})
	require.NoError(t, err)
	assert.Nil(t, blk1.Block.WitnessPartSetHeader, "pre-activation block must hide witness commitment")

	status1, err := env.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), status1.SyncInfo.LatestBlockHeight)
	assert.Zero(t, status1.SyncInfo.WitnessBase)
	assert.Zero(t, status1.SyncInfo.ValidatedBase)
	keys1 := jsonKeys(t, status1.SyncInfo)
	assert.NotContains(t, keys1, "witness_base")
	assert.NotContains(t, keys1, "validated_base")

	// Commit block 2 (activation boundary) with a held sidecar.
	w2 := []byte("witness-2")
	saveSingleTxBlock(t, blockStore, sink, 2, validatedHeld, witnessEnvelope(w2), w2)
	st.LastBlockHeight = 2
	require.NoError(t, stateStore.Save(st))

	h2 := coretypes.Int64(2)
	blk2, err := env.Block(t.Context(), &coretypes.RequestBlockInfo{Height: &h2})
	require.NoError(t, err)
	assert.NotNil(t, blk2.Block.WitnessPartSetHeader)

	status2, err := env.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2), status2.SyncInfo.LatestBlockHeight)
	assert.Equal(t, int64(1), status2.SyncInfo.WitnessBase)
	assert.Equal(t, int64(1), status2.SyncInfo.ValidatedBase)
}

type activationErrStore struct {
	sm.Store
	activationErr error
	knownFromErr  error
}

var _ sm.ConsensusVersionActivationStore = activationErrStore{}

func (s activationErrStore) LoadConsensusVersionActivationHeight(version int32) (int64, bool, error) {
	if s.activationErr != nil {
		return 0, false, s.activationErr
	}
	if as, ok := s.Store.(sm.ConsensusVersionActivationStore); ok {
		return as.LoadConsensusVersionActivationHeight(version)
	}
	return 0, false, nil
}

func (s activationErrStore) LoadConsensusVersionKnownFromHeight(version int32) (int64, bool, error) {
	if s.knownFromErr != nil {
		return 0, false, s.knownFromErr
	}
	if as, ok := s.Store.(sm.ConsensusVersionActivationStore); ok {
		return as.LoadConsensusVersionKnownFromHeight(version)
	}
	return 0, false, nil
}

// TestWitnessesVisibleOnActivationReadErrorWithExactV3Params checks that when
// reading the persisted activation record fails, stored witnesses remain
// visible at heights with exact retained v3 consensus parameters, while /tx on
// pruned post-activation (and pruned pre-activation) heights returns a wrapped
// read error instead of silently publishing legacy fields, and best-effort
// witnessesInForce hides witnesses and logs the error.
func TestWitnessesVisibleOnActivationReadErrorWithExactV3Params(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)

	stateStore := sm.NewStore(dbm.NewMemDB())
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	sink := kv.NewEventSink(dbm.NewMemDB())

	// Genesis v2 at height 1.
	st := makeRPCState(t, 1, 0, 1, consensusVersion2)
	require.NoError(t, stateStore.Save(st))

	// Block 1 runs under v2 and upgrades to v3 effective at height 2.
	preTx1 := witnessEnvelope([]byte("pre-v3-height-1"))
	saveSingleTxBlock(t, blockStore, sink, 1, legacyCommitment, preTx1, []byte("unused-1"))
	st.LastBlockHeight = 1
	st.ConsensusParams.Version.ConsensusVersion = consensusVersion3
	st.ConsensusParams.Block.MaxWitnessBytes = 1 << 20
	st.LastHeightConsensusParamsChanged = 2
	require.NoError(t, stateStore.Save(st))

	// Block 2 runs under v3 (activation boundary) and updates MaxBytes effective
	// at height 3 so PruneStates(3) prunes both height 1 and height 2 params.
	w2 := []byte("witness-height-2")
	env2 := witnessEnvelope(w2)
	saveSingleTxBlock(t, blockStore, sink, 2, validatedHeld, env2, w2)
	st.LastBlockHeight = 2
	st.ConsensusParams.Block.MaxBytes -= 1024
	st.LastHeightConsensusParamsChanged = 3
	require.NoError(t, stateStore.Save(st))

	// Block 3 runs under v3 with retained exact params and a held witness sidecar.
	w3 := []byte("witness-height-3")
	env3 := witnessEnvelope(w3)
	saveSingleTxBlock(t, blockStore, sink, 3, validatedHeld, env3, w3)
	st.LastBlockHeight = 3
	require.NoError(t, stateStore.Save(st))

	// Prune heights 1..2 so only height 3 retains exact v3 consensus parameters.
	_, err := blockStore.PruneBlocks(3)
	require.NoError(t, err)
	require.NoError(t, stateStore.PruneStates(3))
	_, err = stateStore.LoadConsensusParams(1)
	require.Error(t, err)
	_, err = stateStore.LoadConsensusParams(2)
	require.Error(t, err)
	params3, err := stateStore.LoadConsensusParams(3)
	require.NoError(t, err)
	require.True(t, params3.Version.SegregatedWitnessEnabled())

	// Control: with healthy activation history, pruned height 2 reports witness_not_held
	// and pruned height 1 stays legacy.
	healthyEnv := newActivationRPCEnv(t, stateStore, blockStore, sink)
	assertTxWitness(t, healthyEnv, preTx1, false, nil, false)
	assertTxWitness(t, healthyEnv, env2, false, nil, true)
	assertTxWitness(t, healthyEnv, env3, false, w3, false)

	var logBuf bytes.Buffer
	logger, err := log.NewLogger(log.LogLevelDebug, &logBuf)
	require.NoError(t, err)

	readErr := errors.New("corrupt activation record")
	env := newActivationRPCEnv(t, activationErrStore{Store: stateStore, activationErr: readErr}, blockStore, sink)
	env.Logger = logger

	// Retained height 3 keeps stored witnesses visible via exact v3 params.
	assertTxWitness(t, env, env3, false, w3, false)
	assert.Contains(t, logBuf.String(), `"level":"warn"`)
	assert.Contains(t, logBuf.String(), readErr.Error())

	h3 := coretypes.Int64(3)
	blk3, err := env.Block(t.Context(), &coretypes.RequestBlockInfo{Height: &h3})
	require.NoError(t, err)
	require.NotNil(t, blk3.Block)
	assert.NotNil(t, blk3.Block.WitnessPartSetHeader)

	bw3, err := env.BlockWitness(t.Context(), &coretypes.RequestBlockInfo{Height: &h3})
	require.NoError(t, err)
	assert.Equal(t, int64(3), bw3.Height)
	assert.Equal(t, types.WitnessData{w3}.Encode(), bw3.Sidecar)

	status, err := env.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(3), status.SyncInfo.LatestBlockHeight)
	assert.Equal(t, int64(3), status.SyncInfo.WitnessBase)
	assert.Equal(t, int64(3), status.SyncInfo.ValidatedBase)

	// Pruned post-activation height 2 must return the wrapped read error rather
	// than silently publishing legacy fields.
	res2, err := env.Tx(t.Context(), &coretypes.RequestTx{Hash: env2.Hash()})
	require.ErrorIs(t, err, readErr)
	assert.Nil(t, res2)

	// Pruned pre-activation height 1 is also indeterminate without activation history.
	res1, err := env.Tx(t.Context(), &coretypes.RequestTx{Hash: preTx1.Hash()})
	require.ErrorIs(t, err, readErr)
	assert.Nil(t, res1)

	// Best-effort wrapper still hides witnesses and logs the error at error level.
	logBuf.Reset()
	assert.False(t, env.witnessesInForce(2))
	assert.Contains(t, logBuf.String(), `"level":"error"`)
	assert.Contains(t, logBuf.String(), readErr.Error())
}

// TestTxPrunedActivationReadErrorVsMissingKeys verifies that /tx distinguishes
// genuine missing activation keys (old pre-v3 indexes and pre-bootstrap heights
// on a healthy store) from storage read errors, and that a state-sync bootstrap
// lower bound still serves known post-bootstrap heights while never establishing
// legacy for heights below the bound when activation history failed to load.
func TestTxPrunedActivationReadErrorVsMissingKeys(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)

	t.Run("genuine missing keys on pre-v3 index", func(t *testing.T) {
		stateStore := sm.NewStore(dbm.NewMemDB())
		blockStore := store.NewBlockStore(dbm.NewMemDB())
		sink := kv.NewEventSink(dbm.NewMemDB())

		// Pure v2 chain: neither v3 activation nor bootstrap bound is recorded.
		st := makeRPCState(t, 1, 0, 1, consensusVersion2)
		require.NoError(t, stateStore.Save(st))

		preTx1 := witnessEnvelope([]byte("pre-v3-only-1"))
		saveSingleTxBlock(t, blockStore, sink, 1, legacyCommitment, preTx1, []byte("unused-1"))
		st.LastBlockHeight = 1
		st.ConsensusParams.Block.MaxBytes -= 1024
		st.LastHeightConsensusParamsChanged = 2
		require.NoError(t, stateStore.Save(st))

		saveSingleTxBlock(t, blockStore, sink, 2, noSidecar, types.Tx("plain-2"), nil)
		st.LastBlockHeight = 2
		require.NoError(t, stateStore.Save(st))

		_, err := blockStore.PruneBlocks(2)
		require.NoError(t, err)
		require.NoError(t, stateStore.PruneStates(2))
		_, err = stateStore.LoadConsensusParams(1)
		require.Error(t, err)

		as, ok := stateStore.(sm.ConsensusVersionActivationStore)
		require.True(t, ok)
		_, found, err := as.LoadConsensusVersionActivationHeight(consensusVersion3)
		require.NoError(t, err)
		require.False(t, found)
		_, found, err = as.LoadConsensusVersionKnownFromHeight(consensusVersion3)
		require.NoError(t, err)
		require.False(t, found)

		// Plain missing keys succeed with legacy fields (no witness, not held false).
		plainEnv := newActivationRPCEnv(t, stateStore, blockStore, sink)
		assertTxWitness(t, plainEnv, preTx1, false, nil, false)

		// Storage read error on activation key fails /tx with the wrapped error.
		actErr := errors.New("activation db read failure")
		actErrEnv := newActivationRPCEnv(t, activationErrStore{Store: stateStore, activationErr: actErr}, blockStore, sink)
		res, err := actErrEnv.Tx(t.Context(), &coretypes.RequestTx{Hash: preTx1.Hash()})
		require.ErrorIs(t, err, actErr)
		assert.Nil(t, res)

		// Storage read error on bootstrap bound key fails /tx with the wrapped error.
		knownErr := errors.New("known-from db read failure")
		knownErrEnv := newActivationRPCEnv(t, activationErrStore{Store: stateStore, knownFromErr: knownErr}, blockStore, sink)
		res, err = knownErrEnv.Tx(t.Context(), &coretypes.RequestTx{Hash: preTx1.Hash()})
		require.ErrorIs(t, err, knownErr)
		assert.Nil(t, res)

		// Storage read errors on both keys wrap both errors.
		bothErrEnv := newActivationRPCEnv(t, activationErrStore{
			Store:         stateStore,
			activationErr: actErr,
			knownFromErr:  knownErr,
		}, blockStore, sink)
		res, err = bothErrEnv.Tx(t.Context(), &coretypes.RequestTx{Hash: preTx1.Hash()})
		require.ErrorIs(t, err, actErr)
		require.ErrorIs(t, err, knownErr)
		assert.Nil(t, res)
	})

	t.Run("state-sync bootstrap bound on activation read error", func(t *testing.T) {
		stateStore := sm.NewStore(dbm.NewMemDB())
		blockStore := store.NewBlockStore(dbm.NewMemDB())
		sink := kv.NewEventSink(dbm.NewMemDB())

		const snapHeight = int64(10)
		boot := makeRPCState(t, 1, snapHeight, snapHeight+1, consensusVersion3)
		require.NoError(t, stateStore.Bootstrap(boot))

		// Height 9 precedes the bootstrap bound (knownFrom = 11) and has no params.
		preTx9 := witnessEnvelope([]byte("pre-bootstrap-9"))
		require.NoError(t, sink.IndexTxEvents([]*abci.TxResult{{
			Height: 9,
			Index:  0,
			Tx:     preTx9,
			Result: abci.ExecTxResult{Code: abci.CodeTypeOK, Data: []byte("ok")},
		}}))

		w11 := []byte("witness-11")
		env11 := witnessEnvelope(w11)
		saveSingleTxBlock(t, blockStore, sink, 11, validatedHeld, env11, w11)
		st := boot.Copy()
		st.LastBlockHeight = 11
		require.NoError(t, stateStore.Save(st))

		saveSingleTxBlock(t, blockStore, sink, 12, noSidecar, types.Tx("plain-12"), nil)
		st.LastBlockHeight = 12
		st.ConsensusParams.Block.MaxBytes -= 1024
		st.LastHeightConsensusParamsChanged = 13
		require.NoError(t, stateStore.Save(st))

		w13 := []byte("witness-13")
		env13 := witnessEnvelope(w13)
		saveSingleTxBlock(t, blockStore, sink, 13, validatedHeld, env13, w13)
		st.LastBlockHeight = 13
		require.NoError(t, stateStore.Save(st))

		_, err := blockStore.PruneBlocks(13)
		require.NoError(t, err)
		require.NoError(t, stateStore.PruneStates(13))
		_, err = stateStore.LoadConsensusParams(11)
		require.Error(t, err)

		// Healthy store: height 9 has genuine missing activation key (legacy),
		// pruned height 11 uses bootstrap bound (witness_not_held).
		healthyEnv := newActivationRPCEnv(t, stateStore, blockStore, sink)
		assertTxWitness(t, healthyEnv, preTx9, false, nil, false)
		assertTxWitness(t, healthyEnv, env11, false, nil, true)
		assertTxWitness(t, healthyEnv, env13, false, w13, false)

		// Activation read error: known post-bootstrap height 11 still succeeds via
		// bootstrap bound, retained height 13 succeeds via exact params, while height 9
		// below the bootstrap bound must return the activation read error rather than
		// establishing legacy.
		var logBuf bytes.Buffer
		logger, err := log.NewLogger(log.LogLevelDebug, &logBuf)
		require.NoError(t, err)

		actErr := errors.New("corrupt activation entry")
		actErrEnv := newActivationRPCEnv(t, activationErrStore{Store: stateStore, activationErr: actErr}, blockStore, sink)
		actErrEnv.Logger = logger

		assertTxWitness(t, actErrEnv, env11, false, nil, true)
		assert.Contains(t, logBuf.String(), `"level":"warn"`)
		assert.Contains(t, logBuf.String(), actErr.Error())

		assertTxWitness(t, actErrEnv, env13, false, w13, false)

		res9, err := actErrEnv.Tx(t.Context(), &coretypes.RequestTx{Hash: preTx9.Hash()})
		require.ErrorIs(t, err, actErr)
		assert.Nil(t, res9)

		// Bootstrap bound read error (with genuine missing activation key): pruned
		// post-bootstrap height 11 must fail with the wrapped read error, while
		// retained height 13 still succeeds via exact params.
		knownErr := errors.New("corrupt bootstrap bound")
		knownErrEnv := newActivationRPCEnv(t, activationErrStore{Store: stateStore, knownFromErr: knownErr}, blockStore, sink)
		res11, err := knownErrEnv.Tx(t.Context(), &coretypes.RequestTx{Hash: env11.Hash()})
		require.ErrorIs(t, err, knownErr)
		assert.Nil(t, res11)
		assertTxWitness(t, knownErrEnv, env13, false, w13, false)
	})
}
