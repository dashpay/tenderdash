package mempool

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/types"
)

func accepted() *abci.ResponseCheckTx {
	return &abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1}
}

func commitTx(ctx context.Context, t *testing.T, txmp *TxMempool, height int64, tx types.Tx, code uint32) {
	t.Helper()
	txmp.Lock()
	defer txmp.Unlock()
	require.NoError(t, txmp.Update(ctx, height, types.Txs{tx}, []*abci.ExecTxResult{{Code: code}}, nil, nil, nil, false))
}

func requireCommitted(t *testing.T, err error, height int64) {
	t.Helper()
	var committed types.ErrTxAlreadyCommitted
	require.ErrorAs(t, err, &committed)
	assert.Equal(t, height, committed.Height)
	assert.ErrorIs(t, err, types.ErrTxInCache, "a committed transaction is still a duplicate")
}

// A transaction committed with an error result is answered as committed while
// its TxID is also in the mempool's cache, before any stored rejection.
func TestTxMempool_CommittedWithErrorResult(t *testing.T) {
	testCases := []struct {
		name  string
		first *abci.ResponseCheckTx
	}{
		{name: "accepted by CheckTx", first: accepted()},
		{name: "refused by CheckTx", first: rejection()},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			txmp, app := setupScripted(ctx, t, true, tc.first)
			tx := types.Tx("sender=key=1")

			_, err := submit(ctx, txmp, tx, TxInfo{})
			require.NoError(t, err)
			commitTx(ctx, t, txmp, 5, tx, 1)
			require.True(t, txmp.cache.Has(tx))

			got, err := submit(ctx, txmp, tx, TxInfo{})
			requireCommitted(t, err, 5)
			assert.Nil(t, got)
			assert.Equal(t, int32(1), app.calls.Load())
			assert.Zero(t, txmp.Size())
		})
	}
}

// Peers learn only that a committed transaction is a duplicate, even when the
// mempool's cache no longer holds it.
func TestTxMempool_CommittedTxFromPeer(t *testing.T) {
	testCases := []struct {
		name   string
		txInfo TxInfo
	}{
		{name: "peer", txInfo: TxInfo{SenderID: 1}},
		{name: "peer without a reserved ID", txInfo: TxInfo{SenderID: UnknownPeerID, SenderNodeID: "peer"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			txmp, app := setupScripted(ctx, t, false, accepted())
			tx := types.Tx("sender=key=1")

			_, err := submit(ctx, txmp, tx, TxInfo{})
			require.NoError(t, err)
			commitTx(ctx, t, txmp, 5, tx, 1)
			require.False(t, txmp.cache.Has(tx))

			got, err := submit(ctx, txmp, tx, tc.txInfo)
			require.Equal(t, types.ErrTxInCache, err)
			assert.Nil(t, got)
			assert.Equal(t, int32(1), app.calls.Load())
		})
	}
}

// After eviction from the committed cache, the mempool's cache answers as
// before.
func TestTxMempool_CommittedTxEvicted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	txmp, app := setupScripted(ctx, t, false, accepted())
	txmp.committed = newCommittedTxCache(1)
	older, newer := types.Tx("sender-1=key=1"), types.Tx("sender-2=key=2")

	for i, tx := range []types.Tx{older, newer} {
		_, err := submit(ctx, txmp, tx, TxInfo{})
		require.NoError(t, err)
		commitTx(ctx, t, txmp, int64(i+1), tx, abci.CodeTypeOK)
	}

	got, err := submit(ctx, txmp, older, TxInfo{})
	require.Equal(t, types.ErrTxInCache, err)
	assert.Nil(t, got)

	_, err = submit(ctx, txmp, newer, TxInfo{})
	requireCommitted(t, err, 2)
	assert.Equal(t, int32(2), app.calls.Load())
}

// Clearing the mempool's cache leaves the committed cache alone.
func TestTxMempool_CommittedTxSurvivesCacheReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	txmp, app := setupScripted(ctx, t, false, accepted())
	tx := types.Tx("sender=key=1")

	_, err := submit(ctx, txmp, tx, TxInfo{})
	require.NoError(t, err)
	commitTx(ctx, t, txmp, 3, tx, abci.CodeTypeOK)

	txmp.cache.Reset()
	txmp.Flush()

	_, err = submit(ctx, txmp, tx, TxInfo{})
	requireCommitted(t, err, 3)
	assert.Equal(t, int32(1), app.calls.Load())
}

// The block containing the transaction is committed while the application
// checks it; the accepted copy is not installed afterwards, the callback does
// not run, and a local caller learns that it is committed.
func TestTxMempool_CommittedWhileAcceptingCheckTxInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	txmp, app := setupScripted(ctx, t, false, accepted())
	tx := types.Tx("sender=key=1")

	gate := &scriptedGate{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	app.setGate(gate)

	type result struct {
		got *abci.ResponseCheckTx
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, err := submit(ctx, txmp, tx, TxInfo{})
		done <- result{got: got, err: err}
	}()

	<-gate.entered
	commitTx(ctx, t, txmp, 1, tx, abci.CodeTypeOK)
	close(gate.release)

	res := <-done
	requireCommitted(t, res.err, 1)
	assert.Nil(t, res.got)

	assert.Zero(t, txmp.Size())
	assert.Nil(t, txmp.GetTxByHash(tx.Key()))
}

// Local callers resubmit transactions while blocks commit them; run with -race.
// Every copy ends up refused, dropped at install, or removed by its commit.
func TestTxMempool_CommittedCacheConcurrentAccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	txmp, _ := setupScripted(ctx, t, false, accepted())
	const heights = 50
	txAt := func(h int64) types.Tx { return types.Tx(fmt.Sprintf("tx-%d", h)) }

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for h := int64(1); h <= heights; h++ {
			txmp.Lock()
			err := txmp.Update(ctx, h, types.Txs{txAt(h)}, []*abci.ExecTxResult{{Code: abci.CodeTypeOK}}, nil, nil, nil, false)
			txmp.Unlock()
			assert.NoError(t, err)
		}
	}()
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := int64(1); h <= heights; h++ {
				if _, err := submit(ctx, txmp, txAt(h), TxInfo{}); err != nil {
					assert.ErrorIs(t, err, types.ErrTxInCache)
				}
			}
		}()
	}
	wg.Wait()

	assert.Zero(t, txmp.Size())
	for h := int64(1); h <= heights; h++ {
		_, err := submit(ctx, txmp, txAt(h), TxInfo{})
		requireCommitted(t, err, h)
	}
}
