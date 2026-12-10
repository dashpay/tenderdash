package mempool

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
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
			require.True(t, txmp.cache.Has(tc.tx))

			tc.clear(ctx, t, txmp)
			require.False(t, txmp.cache.Has(tc.tx), "the cache is cleared")
			// The entry of a copy submitted after the clear.
			require.True(t, txmp.cache.Push(tc.tx))
			if tc.full {
				txmp.config.Size = 0
			}
			release()
			require.ErrorIs(t, <-done, tc.wantErr)

			assert.True(t, txmp.cache.Has(tc.tx), "the entry made after the clear stays")
			assert.Nil(t, txmp.cache.Rejection(tc.tx), "no refusal is stored for the entry made after the clear")
			assert.Nil(t, txmp.GetTxByHash(tc.tx.Key()))
		})
	}
}
