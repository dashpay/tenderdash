package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/store"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	rpcserver "github.com/dashpay/tenderdash/rpc/jsonrpc/server"
	rpctypes "github.com/dashpay/tenderdash/rpc/jsonrpc/types"
	"github.com/dashpay/tenderdash/types"
)

// prunedWitnessChain returns a chain whose every height runs CONSENSUS_VERSION_3,
// with an envelope held at height 2, backed by a real state store, after the
// node pruned blocks and states below retainHeight, as
// BlockExecutor.pruneBlocks does for the application's retain_height.
func prunedWitnessChain(t *testing.T, retainHeight int64) *witnessChain {
	t.Helper()
	types.SetMaxConsensusVersionForTesting(t, consensusVersion3)
	chain := []chainBlock{
		{version: consensusVersion3, plain: []string{"plain-1"}},
		{version: consensusVersion3, held: validatedHeld},
		{version: consensusVersion3, plain: []string{"plain-3"}},
		{version: consensusVersion3, plain: []string{"plain-4"}},
		{version: consensusVersion3, plain: []string{"plain-5"}},
	}
	c := newWitnessChain(t, chain)

	stateStore := sm.NewStore(dbm.NewMemDB())
	vals, _ := types.RandValidatorSet(1)
	params := *types.DefaultConsensusParams()
	params.Version.ConsensusVersion = consensusVersion3
	params.Block.MaxWitnessBytes = 1 << 20
	state := sm.State{
		ChainID:                          "rpc-vector",
		InitialHeight:                    1,
		Validators:                       vals,
		LastValidators:                   vals,
		LastHeightValidatorsChanged:      1,
		ConsensusParams:                  params,
		LastHeightConsensusParamsChanged: 1,
	}
	for h := int64(0); h <= int64(len(chain)); h++ {
		state.LastBlockHeight = h
		require.NoError(t, stateStore.Save(state))
	}
	for h := int64(1); h <= int64(len(chain)); h++ {
		got, err := stateStore.LoadConsensusParams(h)
		require.NoError(t, err, "height %d", h)
		require.True(t, got.Version.SegregatedWitnessEnabled(), "height %d", h)
	}
	c.env.StateStore = stateStore

	_, err := c.store.PruneBlocks(retainHeight)
	require.NoError(t, err)
	require.NoError(t, stateStore.PruneStates(retainHeight))
	return c
}

// Spec "RPC" row `tx`, plan acceptance "pruned sidecar answered as not held",
// and the PR's own docs ("deleted with its block" → witness_not_held): an
// envelope committed under CONSENSUS_VERSION_3 whose block (and so sidecar) the
// node pruned through retain_height must be answered as not held. Block
// pruning also prunes the consensus params of those heights
// (BlockExecutor.pruneBlocks → PruneStates), so this exercises production
// pruning, unlike TestTxWitnessOfPrunedBlock, whose fake state store keeps
// the params of pruned heights.
func TestReviewTxWitnessOfBlockPrunedWithState(t *testing.T) {
	c := prunedWitnessChain(t, 4)

	res, err := c.env.Tx(t.Context(), &coretypes.RequestTx{Hash: c.envelopes[2].Hash()})
	require.NoError(t, err)
	assert.Nil(t, res.Witness)
	assert.True(t, res.WitnessNotHeld,
		"an envelope whose block was pruned must be marked witness_not_held, not look like a transaction without a witness")
	_, hasNotHeld := jsonKeys(t, res)["witness_not_held"]
	assert.True(t, hasNotHeld)
}

// The PR's docs (openapi /block_witness, spec/rpc BlockWitness,
// coretypes.ErrWitnessNotHeld) promise error -32009 for a sidecar "deleted
// with its block". A height below the block store's base is refused earlier
// by getHeight.
func TestReviewBlockWitnessOfPrunedBlock(t *testing.T) {
	c := prunedWitnessChain(t, 4)

	h := coretypes.Int64(2)
	_, err := c.env.BlockWitness(t.Context(), &coretypes.RequestBlockInfo{Height: &h})
	require.Error(t, err)
	assert.ErrorIs(t, err, coretypes.ErrWitnessNotHeld,
		"docs promise -32009 for a sidecar deleted with its block; got %v", err)
}

// TestReviewStatusWitnessBasesConsistentWhenStoreAdvances checks that /status
// reports witness_base and validated_base from the same store snapshot as
// latest_block_height when normal block commits advance the store during status
// collection (e.g., while ABCIInfo is running).
func TestReviewStatusWitnessBasesConsistentWhenStoreAdvances(t *testing.T) {
	c := newWitnessChain(t, []chainBlock{
		{version: consensusVersion3, held: validatedHeld, plain: []string{"plain-1"}},
		{version: consensusVersion3, held: validatedHeld},
		{version: consensusVersion3, held: validatedHeld},
	})
	c.versions[4] = consensusVersion3

	// Prepare a normal height-4 block with an omitted, unheld sidecar to commit
	// while Status is in flight during ABCIInfo.
	witness4 := []byte("witness of height 4")
	env4 := witnessEnvelope(witness4)
	sidecar4 := types.WitnessData{witness4}.Encode()
	witnessParts4, err := types.MakeWitnessPartSet(sidecar4)
	require.NoError(t, err)
	header4 := witnessParts4.Header()
	block4, parts4, seen4 := rpcTestBlock(t, 4, func(b *types.Block) {
		b.WitnessPartSetHeader = &header4
	}, env4)

	advanced := false
	proxyApp := clientmocks.NewClient(t)
	proxyApp.On("Info", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
		if !advanced {
			advanced = true
			require.NoError(t, c.store.SaveBlockWithWitness(block4, parts4, seen4, nil, store.WitnessStatusOmitted))
		}
	}).Return(nil, errors.New("no app"))
	c.env.ProxyApp = proxyApp

	status, err := c.env.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, advanced, "ABCIInfo hook must have advanced the chain")
	assert.Equal(t, int64(3), status.SyncInfo.LatestBlockHeight)
	assert.Equal(t, int64(1), status.SyncInfo.WitnessBase,
		"witness_base must reflect the reported latest_block_height snapshot, not height 4")
	assert.Equal(t, int64(1), status.SyncInfo.ValidatedBase,
		"validated_base must reflect the reported latest_block_height snapshot, not height 4")
	assert.LessOrEqual(t, status.SyncInfo.WitnessBase, status.SyncInfo.LatestBlockHeight+1)
	assert.LessOrEqual(t, status.SyncInfo.ValidatedBase, status.SyncInfo.LatestBlockHeight+1)

	// A subsequent /status call observes the committed height-4 block and its gaps.
	after, err := c.env.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(4), after.SyncInfo.LatestBlockHeight)
	assert.Equal(t, int64(5), after.SyncInfo.WitnessBase)
	assert.Equal(t, int64(5), after.SyncInfo.ValidatedBase)
}

// TestReviewStatusWitnessBasesAfterPruneSidecars checks /status after real
// BlockStore.PruneSidecars pruning, which records not-held gaps without
// changing validated status.
func TestReviewStatusWitnessBasesAfterPruneSidecars(t *testing.T) {
	c := newWitnessChain(t, []chainBlock{
		{version: consensusVersion3, plain: []string{"plain-1"}},
		{version: consensusVersion3, held: validatedHeld},
		{version: consensusVersion3, held: omittedNotHeld},
		{version: consensusVersion3, held: validatedHeld},
		{version: consensusVersion3, held: validatedHeld},
		{version: consensusVersion3, held: omittedHeld},
	})
	proxyApp := clientmocks.NewClient(t)
	proxyApp.On("Info", mock.Anything, mock.Anything).Return(nil, errors.New("no app"))
	c.env.ProxyApp = proxyApp

	before, err := c.env.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(4), before.SyncInfo.WitnessBase)
	assert.Equal(t, int64(7), before.SyncInfo.ValidatedBase)

	pruned, err := c.store.PruneSidecars(5)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), pruned)

	after, err := c.env.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(6), after.SyncInfo.LatestBlockHeight)
	assert.Equal(t, int64(5), after.SyncInfo.WitnessBase)
	assert.Equal(t, int64(7), after.SyncInfo.ValidatedBase)
	keys := jsonKeys(t, after.SyncInfo)
	assert.JSONEq(t, `"5"`, string(keys["witness_base"]))
	assert.JSONEq(t, `"7"`, string(keys["validated_base"]))
}

// TestReviewTxProveOfPrunedBlock verifies that /tx with prove=true fails
// cleanly when the transaction remains indexed after its block was pruned,
// never panicking or fabricating a proof, while prove=false still returns the
// indexed transaction with witness_not_held.
func TestReviewTxProveOfPrunedBlock(t *testing.T) {
	c := prunedWitnessChain(t, 4)

	for _, tc := range []struct {
		name string
		hash []byte
	}{
		{name: "pruned envelope tx", hash: c.envelopes[2].Hash()},
		{name: "pruned plain tx", hash: types.Tx("plain-1").Hash()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := c.env.Tx(t.Context(), &coretypes.RequestTx{Hash: tc.hash, Prove: true})
			require.Error(t, err)
			assert.Nil(t, res)
			assert.ErrorIs(t, err, coretypes.ErrHeightNotAvailable)
		})
	}

	res, err := c.env.Tx(t.Context(), &coretypes.RequestTx{Hash: c.envelopes[2].Hash(), Prove: false})
	require.NoError(t, err)
	assert.Nil(t, res.Witness)
	assert.True(t, res.WitnessNotHeld)
	assert.Empty(t, res.Proof.RootHash)
}

// TestReviewBlockWitnessHTTPAndJSONRPCFraming verifies the real HTTP GET and
// JSON-RPC POST framing, status codes, and height validation of /block_witness.
func TestReviewBlockWitnessHTTPAndJSONRPCFraming(t *testing.T) {
	c := standardWitnessChain(t)
	mux := http.NewServeMux()
	rpcserver.RegisterRPCFuncs(mux, NewRoutesMap(c.env, nil), log.NewNopLogger())

	t.Run("GET omitted height returns bare latest sidecar", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/block_witness", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.NotContains(t, raw, "jsonrpc")
		assert.NotContains(t, raw, "result")
		assert.JSONEq(t, `"6"`, string(raw["height"]))
		assert.Contains(t, raw, "sidecar")
	})

	t.Run("GET explicit height=0 returns bare InvalidRequest error with HTTP 200", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/block_witness?height=0", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.NotContains(t, raw, "jsonrpc")
		assert.NotContains(t, raw, "error")

		var rpcErr rpctypes.RPCError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rpcErr))
		assert.Equal(t, int(rpctypes.CodeInvalidRequest), rpcErr.Code)
		assert.Equal(t, "Invalid request", rpcErr.Message)
	})

	t.Run("GET unheld sidecar returns bare WitnessNotHeld error with HTTP 200", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/block_witness?height=3", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var rpcErr rpctypes.RPCError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rpcErr))
		assert.Equal(t, int(rpctypes.CodeWitnessNotHeld), rpcErr.Code)
		assert.Equal(t, "Witness not held", rpcErr.Message)
	})

	t.Run("GET malformed hex height returns HTTP 400 text/plain", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/block_witness?height=0xzz", nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, "text/plain", rec.Header().Get("Content-Type"))
	})

	t.Run("POST JSON-RPC wraps result and error in JSON-RPC 2.0 envelope", func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"block_witness","params":{"height":"2"}}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		assert.Equal(t, http.StatusOK, rec.Code)
		var okResp rpctypes.RPCResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &okResp))
		assert.Nil(t, okResp.Error)
		var res coretypes.ResultBlockWitness
		require.NoError(t, json.Unmarshal(okResp.Result, &res))
		assert.Equal(t, int64(2), res.Height)
		assert.NotEmpty(t, res.Sidecar)

		errBody := []byte(`{"jsonrpc":"2.0","id":2,"method":"block_witness","params":{"height":"3"}}`)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(errBody)))
		assert.Equal(t, http.StatusOK, rec.Code)
		var errResp rpctypes.RPCResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		require.NotNil(t, errResp.Error)
		assert.Equal(t, int(rpctypes.CodeWitnessNotHeld), errResp.Error.Code)
	})
}
