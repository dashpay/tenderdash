package mempool

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// S "Mempool": a refusal by a CheckTx that started before the cache was
// cleared changes nothing in the cache, so it neither drops nor marks the
// entry of a copy submitted after the clear.
func TestTxMempool_RefusalStartedBeforeCacheClear(t *testing.T) {
	witness := []byte("signature")
	pair := envelope(witness, "body")
	plain := types.Tx("sender=key=1")
	flipLimit := func(ctx context.Context, t *testing.T, txmp *TxMempool) {
		applyParams(ctx, t, txmp, 1, segwitParams(0), false)
	}

	testCases := []struct {
		name        string
		keepInvalid bool
		tx          types.Tx
		witness     []byte
		response    *abci.ResponseCheckTx
		fail        bool
		full        bool
		clear       func(context.Context, *testing.T, *TxMempool)
		wantErr     error
	}{
		{name: "application refusal", tx: plain, response: rejection(), clear: flipLimit},
		{name: "stored application refusal", keepInvalid: true, tx: plain, response: rejection(), clear: flipLimit},
		{name: "application failure", tx: plain, fail: true, clear: flipLimit, wantErr: errAppFailure},
		{name: "witness rules at install", tx: pair, witness: witness, response: accepted(), clear: flipLimit,
			wantErr: types.ErrWitnessesForbidden},
		{name: "mempool full", tx: plain, response: accepted(), full: true, clear: flipLimit},
		{name: "duplicate sender", tx: plain, response: &abci.ResponseCheckTx{Code: abci.CodeTypeOK, Sender: "alice", GasWanted: 1},
			clear: func(ctx context.Context, t *testing.T, txmp *TxMempool) {
				flipLimit(ctx, t, txmp)
				_, err := submitPair(ctx, txmp, types.Tx("alice=other=1"), nil)
				require.NoError(t, err)
			},
			wantErr: types.ErrTxDuplicateSender},
		{name: "refusal after a flush", keepInvalid: true, tx: plain, response: rejection(),
			clear: func(_ context.Context, _ *testing.T, txmp *TxMempool) { txmp.Flush() }},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, segwitParams(1000), tc.keepInvalid)
			if tc.response != nil {
				app.response.Store(tc.response)
			}
			app.fail.Store(tc.fail)

			entered, release := app.hold(t)
			done := make(chan error, 1)
			go func() {
				_, err := submitPair(ctx, txmp, tc.tx, tc.witness)
				done <- err
			}()
			waitEntered(t, entered)
			app.unhold()
			require.True(t, txmp.cache.Has(tc.tx))

			tc.clear(ctx, t, txmp)
			require.False(t, txmp.cache.Has(tc.tx), "the cache is cleared")
			// The entry of a copy submitted after the clear.
			require.True(t, txmp.cache.Push(tc.tx))
			if tc.full {
				txmp.config.Size = 0
			}
			release()
			err := <-done
			if tc.full {
				var fullErr types.ErrMempoolIsFull
				require.ErrorAs(t, err, &fullErr)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}

			assert.True(t, txmp.cache.Has(tc.tx), "the entry made after the clear stays")
			assert.Nil(t, txmp.cache.Rejection(tc.tx), "no refusal is stored for the entry made after the clear")
			assert.Nil(t, txmp.GetTxByHash(tc.tx.Key()))
		})
	}
}

// recheckGateApp accepts every CheckTx_New at once; each CheckTx_Recheck
// signals entered, waits for gate and answers recheckRsp.
type recheckGateApp struct {
	abci.BaseApplication
	recheckRsp atomic.Pointer[abci.ResponseCheckTx]
	entered    chan struct{}
	gate       chan struct{}
}

func (app *recheckGateApp) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	if req.Type == abci.CheckTxType_Recheck {
		app.entered <- struct{}{}
		<-app.gate
		rsp := *app.recheckRsp.Load()
		return &rsp, nil
	}
	return accepted(), nil
}

// S "Mempool": a recheck refusal that started before a flush neither drops
// the copy submitted after the flush nor changes its cache entry.
func TestTxMempool_RecheckRefusalStartedBeforeCacheClear(t *testing.T) {
	for _, keepInvalid := range []bool{false, true} {
		t.Run(map[bool]string{false: "drop invalid", true: "keep invalid"}[keepInvalid], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			app := &recheckGateApp{entered: make(chan struct{}, 4), gate: make(chan struct{})}
			app.recheckRsp.Store(rejection())
			client := abciclient.NewLocalClient(log.NewNopLogger(), app)
			require.NoError(t, client.Start(ctx))
			t.Cleanup(client.Wait)
			txmp := setup(t, client, 100)
			txmp.config.KeepInvalidTxsInCache = keepInvalid
			release := func() { close(app.gate) }

			tx := types.Tx("sender=key=1")
			_, err := submit(ctx, txmp, tx, TxInfo{})
			require.NoError(t, err)

			txmp.Lock()
			require.NoError(t, txmp.Update(ctx, 1, nil, nil, nil, nil, nil, true))
			txmp.Unlock()
			waitEntered(t, app.entered)

			txmp.Flush()
			_, err = submit(ctx, txmp, tx, TxInfo{})
			require.NoError(t, err)
			require.NotNil(t, txmp.GetTxByHash(tx.Key()), "the copy submitted after the flush is held")

			release()
			txmp.recheckWorkers.Wait()

			assert.True(t, txmp.cache.Has(tx), "the entry made after the flush stays")
			assert.Nil(t, txmp.cache.Rejection(tx), "no refusal is stored for the entry made after the flush")
			assert.NotNil(t, txmp.GetTxByHash(tx.Key()), "the copy submitted after the flush stays held")
		})
	}
}
