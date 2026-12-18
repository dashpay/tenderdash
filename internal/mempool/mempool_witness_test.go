package mempool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// witnessApp records every CheckTx request. While gate is set, each
// CheckTx_New signals entered and waits for gate.
type witnessApp struct {
	abci.BaseApplication
	response atomic.Pointer[abci.ResponseCheckTx]

	mtx      sync.Mutex
	requests []*abci.RequestCheckTx
	gate     chan struct{}
	entered  chan struct{}
	fail     atomic.Bool // CheckTx returns errAppFailure
}

var errAppFailure = errors.New("application failure")

func (app *witnessApp) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	app.mtx.Lock()
	app.requests = append(app.requests, &abci.RequestCheckTx{
		Tx:      bytes.Clone(req.Tx),
		Type:    req.Type,
		Witness: bytes.Clone(req.Witness),
	})
	gate, entered := app.gate, app.entered
	app.mtx.Unlock()

	if gate != nil && req.Type == abci.CheckTxType_New {
		entered <- struct{}{}
		<-gate
	}
	if app.fail.Load() {
		return nil, errAppFailure
	}
	rsp := *app.response.Load()
	return &rsp, nil
}

func (app *witnessApp) calls() int {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	return len(app.requests)
}

func (app *witnessApp) lastRequest() *abci.RequestCheckTx {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	return app.requests[len(app.requests)-1]
}

// hold makes every following CheckTx_New wait until the returned release is
// called, at the latest when t ends; entered receives once per call that waits.
func (app *witnessApp) hold(t *testing.T) (entered <-chan struct{}, release func()) {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	app.gate = make(chan struct{})
	app.entered = make(chan struct{}, 8)
	gate := app.gate
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return app.entered, release
}

// unhold lets subsequent CheckTx_New calls proceed without releasing calls
// already waiting on a previous hold.
func (app *witnessApp) unhold() {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	app.gate = nil
}

func waitEntered(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("CheckTx did not reach the application")
	}
}

func legacyParams() *types.ConsensusParams {
	params := types.DefaultConsensusParams()
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	return params
}

func segwitParams(maxWitnessBytes int64) *types.ConsensusParams {
	params := types.DefaultConsensusParams()
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	params.Block.MaxWitnessBytes = maxWitnessBytes
	params.Block.WitnessRetention = 100
	return params
}

func setupWitness(
	ctx context.Context,
	t *testing.T,
	params *types.ConsensusParams,
	keepInvalid bool,
) (*TxMempool, *witnessApp) {
	t.Helper()

	app := &witnessApp{}
	app.response.Store(accepted())

	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)

	txmp := setup(t, client, 100, WithConsensusParamsSource(fixedParams(*params)))
	txmp.config.KeepInvalidTxsInCache = keepInvalid
	return txmp, app
}

func fixedParams(params types.ConsensusParams) func() (types.ConsensusParams, error) {
	return func() (types.ConsensusParams, error) { return params, nil }
}

// envelope returns a version-1 envelope that commits to witness.
func envelope(witness []byte, body string) types.Tx {
	hash := sha256.Sum256(witness)
	tx := append([]byte{types.EnvelopeMarker, types.EnvelopeVersion1}, hash[:]...)
	return append(tx, body...)
}

func submitPair(ctx context.Context, txmp *TxMempool, tx types.Tx, witness []byte) (*abci.ResponseCheckTx, error) {
	return submit(ctx, txmp, tx, TxInfo{Witness: witness})
}

// applyParams runs the update after a commit of an empty block whose next
// consensus parameters are params.
func applyParams(ctx context.Context, t *testing.T, txmp *TxMempool, height int64, params *types.ConsensusParams, recheck bool) {
	t.Helper()
	txmp.Lock()
	defer txmp.Unlock()
	require.NoError(t, txmp.Update(ctx, height, nil, nil, nil, nil, params, recheck))
}

// requireNoTrace checks that tx was neither checked nor left in the mempool or
// its cache.
func requireNoTrace(t *testing.T, txmp *TxMempool, tx types.Tx) {
	t.Helper()
	assert.False(t, txmp.cache.Has(tx), "the cache keeps a trace")
	assert.Nil(t, txmp.GetTxByHash(tx.Key()), "the mempool holds the pair")
}

func TestTxMempool_WitnessForbidden(t *testing.T) {
	witness := []byte("signature")
	testCases := []struct {
		name   string
		params *types.ConsensusParams
		tx     types.Tx
	}{
		{name: "version 2, plain transaction", params: legacyParams(), tx: types.Tx("sender=key=1")},
		{name: "version 2, envelope", params: legacyParams(), tx: envelope(witness, "body")},
		{name: "version 3 without witness bytes", params: segwitParams(0), tx: envelope(witness, "body")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, tc.params, true)

			got, err := submitPair(ctx, txmp, tc.tx, witness)
			require.ErrorIs(t, err, types.ErrWitnessesForbidden)
			assert.Nil(t, got)
			assert.Zero(t, app.calls())
			requireNoTrace(t, txmp, tc.tx)
		})
	}
}

// Before activation ENVELOPE_MARKER has no meaning: a transaction that starts
// with it is checked and admitted as today.
func TestTxMempool_MarkerWithoutMeaningBeforeActivation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, legacyParams(), false)

	for _, tx := range []types.Tx{{types.EnvelopeMarker}, envelope([]byte("w"), "")} {
		_, err := submitPair(ctx, txmp, tx, nil)
		require.NoError(t, err)
	}
	assert.Equal(t, 2, app.calls())
	assert.Equal(t, 2, txmp.Size())
	assert.Empty(t, app.lastRequest().Witness)
}

// S test vector: a pair whose witness does not match its envelope is dropped
// before CheckTx without a trace, and the matching pair is then checked and
// admitted.
func TestTxMempool_MismatchedPairLeavesNoTrace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(1000), true)

	witness := []byte("valid signature")
	tx := envelope(witness, "transfer")

	got, err := submitPair(ctx, txmp, tx, []byte("forged signature"))
	require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
	assert.Nil(t, got)
	assert.Zero(t, app.calls())
	requireNoTrace(t, txmp, tx)

	got, err = submitPair(ctx, txmp, tx, witness)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, abci.CodeTypeOK, got.Code)
	require.Equal(t, 1, app.calls())
	assert.Equal(t, witness, app.lastRequest().Witness)
	assert.Equal(t, 1, txmp.Size())
	assert.Equal(t, int64(len(tx)+len(witness)), txmp.SizeBytes())
}

// S test vectors: each of these pairs is malformed under version 3.
func TestTxMempool_MalformedPairs(t *testing.T) {
	witness := []byte("signature")
	valid := envelope(witness, "body")
	unknownVersion := bytes.Clone(valid)
	unknownVersion[1] = 0x02

	testCases := []struct {
		name    string
		tx      types.Tx
		witness []byte
		max     int64
	}{
		{name: "envelope without witness", tx: valid, max: 1000},
		{name: "envelope of 33 bytes", tx: valid[:33], witness: witness, max: 1000},
		{name: "envelope of an unknown version", tx: unknownVersion, witness: witness, max: 1000},
		{name: "witness beside a plain transaction", tx: types.Tx("sender=key=1"), witness: witness, max: 1000},
		{name: "envelope without witness, witnesses forbidden", tx: valid, max: 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, segwitParams(tc.max), true)

			_, err := submitPair(ctx, txmp, tc.tx, tc.witness)
			require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
			assert.Zero(t, app.calls())
			requireNoTrace(t, txmp, tc.tx)
		})
	}
}

func TestTxMempool_WitnessFits(t *testing.T) {
	witness := bytes.Repeat([]byte{0xaa}, 200)
	tx := envelope(witness, "body")
	entry := types.WitnessEntrySize(witness)
	require.Equal(t, int64(1+2+200), entry)

	t.Run("at the limit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(entry), true)

		_, err := submitPair(ctx, txmp, tx, witness)
		require.NoError(t, err)
		assert.Equal(t, 1, app.calls())
		assert.Equal(t, 1, txmp.Size())
	})

	t.Run("one byte above the limit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(entry-1), true)

		_, err := submitPair(ctx, txmp, tx, witness)
		var tooLarge types.ErrWitnessTooLarge
		require.ErrorAs(t, err, &tooLarge)
		assert.Equal(t, types.ErrWitnessTooLarge{Max: entry - 1, Actual: entry}, tooLarge)
		assert.Zero(t, app.calls())
		requireNoTrace(t, txmp, tx)
	})

	t.Run("max-tx-bytes limits the pair", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(1000), true)
		txmp.config.MaxTxBytes = len(tx) + len(witness) - 1

		_, err := submitPair(ctx, txmp, tx, witness)
		var tooLarge types.ErrTxTooLarge
		require.ErrorAs(t, err, &tooLarge)
		assert.Equal(t, types.ErrTxTooLarge{Max: len(tx) + len(witness) - 1, Actual: len(tx) + len(witness)}, tooLarge)
		assert.Zero(t, app.calls())
		requireNoTrace(t, txmp, tx)
	})
}

// S test vector: of two copies of one pair that arrive while the first is in
// CheckTx, the second is dropped.
func TestTxMempool_ConcurrentCopiesOfPair(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(1000), false)
	witness := []byte("signature")
	tx := envelope(witness, "body")

	entered, release := app.hold(t)
	first := make(chan error, 1)
	go func() {
		_, err := submitPair(ctx, txmp, tx, witness)
		first <- err
	}()
	waitEntered(t, entered)

	_, err := submitPair(ctx, txmp, tx, witness)
	require.Equal(t, types.ErrTxInCache, err)

	release()
	require.NoError(t, <-first)
	assert.Equal(t, 1, app.calls())
	assert.Equal(t, 1, txmp.Size())
}

// S test vector: a TxID refused below version 3 and cached is followed, after
// activation, by the matching well-formed pair, which is checked.
func TestTxMempool_RefusedBeforeActivationCheckedAfter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, legacyParams(), true)
	witness := []byte("signature")
	tx := envelope(witness, "body")

	app.response.Store(rejection())
	got, err := submitPair(ctx, txmp, tx, nil)
	require.NoError(t, err)
	require.Equal(t, rejection().Code, got.Code)
	got, err = submitPair(ctx, txmp, tx, nil)
	require.NoError(t, err)
	require.Equal(t, rejection().Code, got.Code, "the refusal is stored")
	require.Equal(t, 1, app.calls())

	applyParams(ctx, t, txmp, 1, segwitParams(1000), false)

	app.response.Store(accepted())
	got, err = submitPair(ctx, txmp, tx, witness)
	require.NoError(t, err)
	assert.Equal(t, abci.CodeTypeOK, got.Code)
	assert.Equal(t, 2, app.calls())
	assert.Equal(t, witness, app.lastRequest().Witness)
	assert.Equal(t, 1, txmp.Size())
}

// S test vector: a resubmitted refused pair is answered with its stored
// CheckTx response; a malformed pair with its TxID gets none of these answers.
func TestTxMempool_StoredRefusalOfPair(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(1000), true)
	app.response.Store(rejection())
	witness := []byte("signature")
	tx := envelope(witness, "body")

	_, err := submitPair(ctx, txmp, tx, witness)
	require.NoError(t, err)

	got, err := submitPair(ctx, txmp, tx, witness)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, rejection().Code, got.Code)
	assert.Equal(t, rejection().Info, got.Info)

	got, err = submitPair(ctx, txmp, tx, []byte("other"))
	require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
	assert.Nil(t, got)
	assert.Equal(t, 1, app.calls())
	assert.True(t, txmp.cache.Has(tx), "a malformed copy leaves the stored refusal alone")
}

// S test vector: a held pair, the cache clear at activation, and a second copy
// of that pair, answered TxAlreadyExists. A held transaction that is not well
// formed under version 3 is removed.
func TestTxMempool_CacheClearAtActivation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, legacyParams(), true)

	plain := types.Tx("sender=key=1")
	marked := envelope([]byte("w"), "body")
	refused := types.Tx("refused")
	for _, tx := range []types.Tx{plain, marked} {
		_, err := submitPair(ctx, txmp, tx, nil)
		require.NoError(t, err)
	}
	app.response.Store(rejection())
	_, err := submitPair(ctx, txmp, refused, nil)
	require.NoError(t, err)
	app.response.Store(accepted())
	committed := types.Tx("committed")
	_, err = submitPair(ctx, txmp, committed, nil)
	require.NoError(t, err)
	commitTx(ctx, t, txmp, 1, committed, abci.CodeTypeOK)
	require.Equal(t, 2, txmp.Size())

	applyParams(ctx, t, txmp, 2, segwitParams(1000), false)

	assert.False(t, txmp.cache.Has(plain), "the cache is cleared")
	assert.Equal(t, plain, txmp.GetTxByHash(plain.Key()))
	assert.Nil(t, txmp.GetTxByHash(marked.Key()), "an envelope without witness is removed")
	assert.Equal(t, int64(len(plain)), txmp.SizeBytes())

	_, err = submitPair(ctx, txmp, plain, nil)
	require.ErrorIs(t, err, types.ErrTxInCache)
	_, err = submitPair(ctx, txmp, committed, nil)
	requireCommitted(t, err, 1)
	assert.Equal(t, 4, app.calls())

	_, err = submitPair(ctx, txmp, refused, nil)
	require.NoError(t, err)
	assert.Equal(t, 5, app.calls(), "the stored refusal is cleared with the cache")
}

func TestTxMempool_CacheClearWhenLimitFlips(t *testing.T) {
	testCases := []struct {
		name      string
		from, to  *types.ConsensusParams
		wantClear bool
	}{
		{name: "zero to positive", from: segwitParams(0), to: segwitParams(1000), wantClear: true},
		{name: "positive to zero", from: segwitParams(1000), to: segwitParams(0), wantClear: true},
		{name: "positive to positive", from: segwitParams(1000), to: segwitParams(2000)},
		{name: "unchanged version 2", from: legacyParams(), to: legacyParams()},
		{name: "no new parameters", from: segwitParams(1000)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, _ := setupWitness(ctx, t, tc.from, false)
			tx := types.Tx("sender=key=1")
			_, err := submitPair(ctx, txmp, tx, nil)
			require.NoError(t, err)

			applyParams(ctx, t, txmp, 1, tc.to, false)

			assert.Equal(t, !tc.wantClear, txmp.cache.Has(tx))
			assert.Equal(t, 1, txmp.Size())
		})
	}
}

// A lower limit removes the held pairs that no longer fit, without recheck.
func TestTxMempool_LowerLimitRemovesPairs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(1000), false)

	small, large := []byte("small"), bytes.Repeat([]byte{1}, 500)
	smallTx, largeTx := envelope(small, "a"), envelope(large, "b")
	for _, p := range []struct {
		tx      types.Tx
		witness []byte
	}{{smallTx, small}, {largeTx, large}} {
		_, err := submitPair(ctx, txmp, p.tx, p.witness)
		require.NoError(t, err)
	}

	applyParams(ctx, t, txmp, 1, segwitParams(types.WitnessEntrySize(large)-1), false)

	assert.Equal(t, smallTx, txmp.GetTxByHash(smallTx.Key()))
	assert.True(t, txmp.cache.Has(smallTx))
	requireNoTrace(t, txmp, largeTx)
	assert.Equal(t, int64(len(smallTx)+len(small)), txmp.SizeBytes())
	assert.Equal(t, 2, app.calls(), "nothing is rechecked")

	applyParams(ctx, t, txmp, 2, segwitParams(0), false)
	requireNoTrace(t, txmp, smallTx)
	assert.Zero(t, txmp.Size())
	assert.Zero(t, txmp.SizeBytes())
}

// A pair is checked against the limit in force when it is installed: a
// CheckTx that started before a reduction cannot install a pair that no longer
// fits, and the pair leaves no trace.
func TestTxMempool_InstallTimeWitnessCheck(t *testing.T) {
	witness := bytes.Repeat([]byte{1}, 100)
	tx := envelope(witness, "body")

	testCases := []struct {
		name    string
		params  *types.ConsensusParams
		wantErr func(*testing.T, error)
	}{
		{
			name:   "lower limit",
			params: segwitParams(types.WitnessEntrySize(witness) - 1),
			wantErr: func(t *testing.T, err error) {
				var tooLarge types.ErrWitnessTooLarge
				require.ErrorAs(t, err, &tooLarge)
			},
		},
		{
			name:    "witnesses forbidden",
			params:  segwitParams(0),
			wantErr: func(t *testing.T, err error) { require.ErrorIs(t, err, types.ErrWitnessesForbidden) },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, segwitParams(1000), true)

			entered, release := app.hold(t)
			done := make(chan error, 1)
			go func() {
				_, err := submitPair(ctx, txmp, tx, witness)
				done <- err
			}()
			waitEntered(t, entered)
			applyParams(ctx, t, txmp, 1, tc.params, false)
			release()

			tc.wantErr(t, <-done)
			requireNoTrace(t, txmp, tx)
		})
	}
}

// A copy that CheckTx accepted while another copy was installed is dropped at
// install and answered TxAlreadyExists.
func TestTxMempool_DuplicateDroppedAtInstall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(0), false)
	tx := types.Tx("sender=key=1")

	entered, release := app.hold(t)
	results := make(chan error, 2)
	go func() {
		_, err := submitPair(ctx, txmp, tx, nil)
		results <- err
	}()
	waitEntered(t, entered)
	// The activation of witnesses clears the cache while the first copy is checked.
	applyParams(ctx, t, txmp, 1, segwitParams(1000), false)
	go func() {
		_, err := submitPair(ctx, txmp, tx, nil)
		results <- err
	}()
	waitEntered(t, entered)
	release()

	errs := []error{<-results, <-results}
	assert.Contains(t, errs, nil)
	assert.Contains(t, errs, types.ErrTxInCache)
	assert.Equal(t, 2, app.calls())
	assert.Equal(t, 1, txmp.Size())
}

// Rechecks carry the witness of each held pair.
func TestTxMempool_RecheckCarriesWitness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(1000), false)
	witness := []byte("signature")
	tx := envelope(witness, "body")

	_, err := submitPair(ctx, txmp, tx, witness)
	require.NoError(t, err)

	applyParams(ctx, t, txmp, 1, nil, true)
	require.Eventually(t, func() bool { return app.calls() == 2 }, 5*time.Second, 10*time.Millisecond)
	req := app.lastRequest()
	assert.Equal(t, abci.CheckTxType_Recheck, req.Type)
	assert.Equal(t, []byte(tx), req.Tx)
	assert.Equal(t, witness, req.Witness)
}

// CheckWitness answers as CheckTx would before calling the application.
func TestTxMempool_CheckWitness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	witness := []byte("signature")
	tx := envelope(witness, "body")

	txmp, app := setupWitness(ctx, t, legacyParams(), false)
	require.NoError(t, txmp.CheckWitness(tx, nil))
	require.ErrorIs(t, txmp.CheckWitness(tx, witness), types.ErrWitnessesForbidden)

	applyParams(ctx, t, txmp, 1, segwitParams(1000), false)
	require.NoError(t, txmp.CheckWitness(tx, witness))
	require.ErrorIs(t, txmp.CheckWitness(tx, nil), types.ErrMalformedWitnessPair)
	assert.Zero(t, app.calls())
}

// S "Mempool": a received pair is checked to be well formed before anything
// else, so a malformed pair is answered as such whatever else it breaks.
func TestTxMempool_WellFormedCheckedFirst(t *testing.T) {
	witness := []byte("signature")
	tx := envelope(witness, "body")
	forged := []byte("forged signature")

	testCases := []struct {
		name       string
		params     *types.ConsensusParams
		maxTxBytes int
		tx         types.Tx
		witness    []byte
	}{
		{name: "before witnesses forbidden", params: segwitParams(0), tx: types.Tx("sender=key=1"), witness: witness},
		{name: "before witnesses forbidden, envelope", params: segwitParams(0), tx: tx, witness: forged},
		{name: "before max-tx-bytes", params: segwitParams(1000), maxTxBytes: len(tx) + len(forged) - 1, tx: tx, witness: forged},
		{name: "before the witness limit", params: segwitParams(1), tx: tx, witness: forged},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, tc.params, true)
			if tc.maxTxBytes > 0 {
				txmp.config.MaxTxBytes = tc.maxTxBytes
			}

			_, err := submitPair(ctx, txmp, tc.tx, tc.witness)
			require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
			require.ErrorIs(t, txmp.CheckWitness(tc.tx, tc.witness), types.ErrMalformedWitnessPair)
			assert.Zero(t, app.calls())
			requireNoTrace(t, txmp, tc.tx)
		})
	}
}

// Until the first Update that passes new consensus parameters, the mempool
// reads the parameters in force from its source, as stored after a handshake
// replay; from then on it follows Update.
func TestTxMempool_WitnessRulesFromSourceUntilUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mtx    sync.Mutex
		stored = segwitParams(1000)
		reads  int
	)
	source := func() (types.ConsensusParams, error) {
		mtx.Lock()
		defer mtx.Unlock()
		reads++
		return *stored, nil
	}
	store := func(params *types.ConsensusParams) {
		mtx.Lock()
		defer mtx.Unlock()
		stored = params
	}

	app := &witnessApp{}
	app.response.Store(accepted())
	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)
	txmp := setup(t, client, 100, WithConsensusParamsSource(source))

	witness := []byte("signature")
	tx := envelope(witness, "body")
	plain := types.Tx("sender=key=1")
	require.NoError(t, txmp.CheckWitness(tx, witness))
	_, err := submitPair(ctx, txmp, plain, nil)
	require.NoError(t, err)

	store(legacyParams())
	require.ErrorIs(t, txmp.CheckWitness(tx, witness), types.ErrWitnessesForbidden)

	// The update compares its rules with those read from the source: a
	// positive limit that only grows keeps the cache.
	store(segwitParams(1000))
	applyParams(ctx, t, txmp, 1, segwitParams(2000), false)
	assert.True(t, txmp.cache.Has(plain))

	mtx.Lock()
	readsAtUpdate := reads
	mtx.Unlock()
	store(legacyParams())
	require.NoError(t, txmp.CheckWitness(tx, witness), "the source is not read after the update")
	_, err = submitPair(ctx, txmp, tx, witness)
	require.NoError(t, err)
	mtx.Lock()
	assert.Equal(t, readsAtUpdate, reads)
	mtx.Unlock()
}

// A source that cannot be read refuses the pair without a trace.
func TestTxMempool_WitnessRulesSourceError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := &witnessApp{}
	app.response.Store(accepted())
	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)
	errStore := errors.New("state store unavailable")
	txmp := setup(t, client, 100, WithConsensusParamsSource(func() (types.ConsensusParams, error) {
		return types.ConsensusParams{}, errStore
	}))

	tx := types.Tx("sender=key=1")
	_, err := submitPair(ctx, txmp, tx, nil)
	require.ErrorIs(t, err, errStore)
	assert.Zero(t, app.calls())
	requireNoTrace(t, txmp, tx)
}

// Reaping stays within the witness budget, counting every reaped transaction as
// an entry of the sidecar once one of them has a witness.
func TestTxMempool_ReapWithinWitnessBudget(t *testing.T) {
	w1, w2 := bytes.Repeat([]byte{1}, 100), bytes.Repeat([]byte{2}, 100)
	plain, e1, e2 := types.Tx("plain=1"), envelope(w1, "one"), envelope(w2, "two")
	entry := types.WitnessEntrySize(w1)
	const emptyEntry = 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, _ := setupWitness(ctx, t, segwitParams(1000), true)
	_, err := submit(ctx, txmp, plain, TxInfo{})
	require.NoError(t, err)
	for _, pair := range []struct {
		tx      types.Tx
		witness []byte
	}{{e1, w1}, {e2, w2}} {
		_, err := submitPair(ctx, txmp, pair.tx, pair.witness)
		require.NoError(t, err)
	}

	testCases := []struct {
		budget        int64
		wantTxs       types.Txs
		wantWitnesses types.WitnessData
	}{
		{-1, types.Txs{plain, e1, e2}, types.WitnessData{nil, w1, w2}},
		{emptyEntry + 2*entry, types.Txs{plain, e1, e2}, types.WitnessData{nil, w1, w2}},
		{emptyEntry + 2*entry - 1, types.Txs{plain, e1}, types.WitnessData{nil, w1}},
		{emptyEntry + entry - 1, types.Txs{plain}, nil},
		{0, types.Txs{plain}, nil},
	}
	for _, tc := range testCases {
		txs, witnesses := txmp.ReapMaxBytesMaxGas(-1, -1, tc.budget)
		assert.Equal(t, tc.wantTxs, txs, "budget %d", tc.budget)
		assert.Equal(t, tc.wantWitnesses, witnesses, "budget %d", tc.budget)
	}
}

// A transaction whose witness would overflow the witness budget is skipped,
// not counted, and the reap goes on; bytes and gas still stop it.
func TestTxMempool_ReapSkipsWitnessOverBudget(t *testing.T) {
	const budget = 200
	big := bytes.Repeat([]byte{1}, budget-3) // its entry alone fills the budget
	small := bytes.Repeat([]byte{2}, 10)
	p1, a, b, p2 := types.Tx("plain=1"), envelope(big, "a"), envelope(small, "b"), types.Tx("plain=2")
	require.EqualValues(t, budget, types.WitnessEntrySize(big))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, _ := setupWitness(ctx, t, segwitParams(budget), true)
	_, err := submit(ctx, txmp, p1, TxInfo{})
	require.NoError(t, err)
	_, err = submitPair(ctx, txmp, a, big)
	require.NoError(t, err)

	txs, witnesses := txmp.ReapMaxBytesMaxGas(-1, -1, budget)
	assert.Equal(t, types.Txs{p1}, txs)
	assert.Nil(t, witnesses)

	_, err = submit(ctx, txmp, p2, TxInfo{})
	require.NoError(t, err)
	txs, witnesses = txmp.ReapMaxBytesMaxGas(-1, -1, budget)
	assert.Equal(t, types.Txs{p1, p2}, txs, "a plain transaction after a skipped witness")
	assert.Nil(t, witnesses)

	_, err = submitPair(ctx, txmp, b, small)
	require.NoError(t, err)
	txs, witnesses = txmp.ReapMaxBytesMaxGas(-1, -1, budget)
	assert.Equal(t, types.Txs{p1, p2, b}, txs, "a witness that fits after a skipped one")
	assert.Equal(t, types.WitnessData{nil, nil, small}, witnesses)

	// bytes still stop the reap, at p2, before b
	p1Size := types.ComputeProtoSizeForTxs([]types.Tx{p1})
	txs, _ = txmp.ReapMaxBytesMaxGas(p1Size, -1, budget)
	assert.Equal(t, types.Txs{p1}, txs)
}
