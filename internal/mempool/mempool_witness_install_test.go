package mempool

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// A full mempool does not evict lower-priority transactions for a pair that
// the limit in force at install no longer admits.
func TestTxMempool_InstallTimeWitnessCheckBeforeEviction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txmp, app := setupWitness(ctx, t, segwitParams(1000), false)
	txmp.config.Size = 1

	low := types.Tx("sender=key=" + string(bytes.Repeat([]byte{'l'}, 200)))
	app.response.Store(&abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1, Priority: 1})
	_, err := submitPair(ctx, txmp, low, nil)
	require.NoError(t, err)
	require.Equal(t, 1, txmp.Size())

	witness := bytes.Repeat([]byte{1}, 100)
	tx := envelope(witness, "body")
	app.response.Store(&abci.ResponseCheckTx{Code: abci.CodeTypeOK, GasWanted: 1, Priority: 10})
	entered, release := app.hold(t)
	done := make(chan error, 1)
	go func() {
		_, err := submitPair(ctx, txmp, tx, witness)
		done <- err
	}()
	waitEntered(t, entered)
	applyParams(ctx, t, txmp, 1, segwitParams(types.WitnessEntrySize(witness)-1), false)
	release()

	var tooLarge types.ErrWitnessTooLarge
	require.ErrorAs(t, <-done, &tooLarge)
	requireNoTrace(t, txmp, tx)
	assert.Equal(t, low, txmp.GetTxByHash(low.Key()), "the lower-priority transaction is not evicted")
	assert.Equal(t, int64(len(low)), txmp.SizeBytes())
}

// A peer's copy that a block commits while it is checked is answered as a
// plain duplicate; a local caller learns the commit height.
func TestTxMempool_CommittedAtInstallAnswerBySender(t *testing.T) {
	testCases := []struct {
		name   string
		info   TxInfo
		verify func(*testing.T, error)
	}{
		{
			name:   "peer",
			info:   TxInfo{SenderID: 1, SenderNodeID: "peer"},
			verify: func(t *testing.T, err error) { require.Equal(t, types.ErrTxInCache, err) },
		},
		{
			name:   "local",
			info:   TxInfo{},
			verify: func(t *testing.T, err error) { requireCommitted(t, err, 1) },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, segwitParams(1000), false)
			tx := types.Tx("sender=key=1")

			entered, release := app.hold(t)
			done := make(chan error, 1)
			go func() {
				_, err := submit(ctx, txmp, tx, tc.info)
				done <- err
			}()
			waitEntered(t, entered)
			commitTx(ctx, t, txmp, 1, tx, abci.CodeTypeOK)
			release()

			tc.verify(t, <-done)
			assert.Zero(t, txmp.Size())
		})
	}
}

// A first Update that cannot read the previous rules clears the cache and
// removes the held pairs that the new rules refuse.
func TestTxMempool_FirstUpdateWithUnreadableSource(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var failing atomic.Bool
	errStore := errors.New("state store unavailable")
	source := func() (types.ConsensusParams, error) {
		if failing.Load() {
			return types.ConsensusParams{}, errStore
		}
		return *legacyParams(), nil
	}
	app := &witnessApp{}
	app.response.Store(accepted())
	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.Wait)
	txmp := setup(t, client, 100, WithConsensusParamsSource(source))

	plain, marked := types.Tx("sender=key=1"), envelope([]byte("w"), "body")
	for _, tx := range []types.Tx{plain, marked} {
		_, err := submitPair(ctx, txmp, tx, nil)
		require.NoError(t, err)
	}

	failing.Store(true)
	applyParams(ctx, t, txmp, 1, segwitParams(1000), false)

	assert.False(t, txmp.cache.Has(plain), "the cache is cleared")
	assert.Equal(t, plain, txmp.GetTxByHash(plain.Key()))
	requireNoTrace(t, txmp, marked)

	witness := []byte("signature")
	_, err := submitPair(ctx, txmp, envelope(witness, "x"), witness)
	require.NoError(t, err, "the source is no longer read")
}

// A transaction is rechecked against the pre-check size filter in force at
// install: a CheckTx that started before Update tightened the filter is
// refused without insertion, cleans up only its own cache generation, and
// preserves committed, duplicate, and witness refusal precedence.
func TestTxMempool_InstallTimePreCheck(t *testing.T) {
	t.Run("tightened filter refuses, cleans cache, and allows resubmission", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(1000), true)

		tx := types.Tx("sender=key=1")
		txSize := types.ComputeProtoSizeForTxs([]types.Tx{tx})
		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 1, nil, nil, PreCheckMaxBytes(txSize), nil, nil, false))
		txmp.Unlock()

		entered, release := app.hold(t)
		done := make(chan error, 1)
		go func() {
			_, err := submitPair(ctx, txmp, tx, nil)
			done <- err
		}()
		waitEntered(t, entered)
		require.True(t, txmp.cache.Has(tx))

		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 2, nil, nil, PreCheckMaxBytes(txSize-1), nil, nil, false))
		txmp.Unlock()
		release()

		err := <-done
		var preCheckErr types.ErrPreCheck
		require.ErrorAs(t, err, &preCheckErr)
		assert.True(t, types.IsPreCheckError(err))
		requireNoTrace(t, txmp, tx)
		assert.Zero(t, txmp.Size())
		assert.Zero(t, txmp.SizeBytes())

		// While the tightened filter holds, resubmission fails pre-check rather than cache lookup.
		_, err = submitPair(ctx, txmp, tx, nil)
		require.ErrorAs(t, err, &preCheckErr)
		assert.Equal(t, 1, app.calls())
		requireNoTrace(t, txmp, tx)

		// Once the filter admits tx again, resubmission reaches the application and inserts tx.
		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 3, nil, nil, PreCheckMaxBytes(txSize), nil, nil, false))
		txmp.Unlock()

		_, err = submitPair(ctx, txmp, tx, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, app.calls())
		assert.Equal(t, 1, txmp.Size())
		assert.Equal(t, tx, txmp.GetTxByHash(tx.Key()))
		assert.True(t, txmp.cache.Has(tx))
	})

	t.Run("cache cleared during CheckTx keeps newer generation entry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(1000), true)

		tx := types.Tx("sender=key=1")
		txSize := types.ComputeProtoSizeForTxs([]types.Tx{tx})

		entered, release := app.hold(t)
		done := make(chan error, 1)
		go func() {
			_, err := submitPair(ctx, txmp, tx, nil)
			done <- err
		}()
		waitEntered(t, entered)
		require.True(t, txmp.cache.Has(tx))

		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 1, nil, nil, PreCheckMaxBytes(txSize-1), nil, segwitParams(0), false))
		txmp.Unlock()
		require.False(t, txmp.cache.Has(tx), "the cache is cleared")
		require.True(t, txmp.cache.Push(tx))
		release()

		var preCheckErr types.ErrPreCheck
		require.ErrorAs(t, <-done, &preCheckErr)
		assert.True(t, txmp.cache.Has(tx), "the entry made after the clear stays")
		assert.Nil(t, txmp.GetTxByHash(tx.Key()))
		assert.Zero(t, txmp.Size())
	})

	t.Run("committed precedence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(1000), false)

		tx := types.Tx("sender=key=1")
		txSize := types.ComputeProtoSizeForTxs([]types.Tx{tx})

		entered, release := app.hold(t)
		done := make(chan error, 1)
		go func() {
			_, err := submitPair(ctx, txmp, tx, nil)
			done <- err
		}()
		waitEntered(t, entered)

		txmp.Lock()
		require.NoError(t, txmp.Update(
			ctx,
			1,
			types.Txs{tx},
			[]*abci.ExecTxResult{{Code: abci.CodeTypeOK}},
			PreCheckMaxBytes(txSize-1),
			nil,
			nil,
			false,
		))
		txmp.Unlock()
		release()

		err := <-done
		requireCommitted(t, err, 1)
		assert.False(t, types.IsPreCheckError(err))
		assert.Zero(t, txmp.Size())
		assert.True(t, txmp.cache.Has(tx))
	})

	t.Run("duplicate precedence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(1000), false)

		tx := types.Tx("sender=key=1")
		txSize := types.ComputeProtoSizeForTxs([]types.Tx{tx})

		entered, release := app.hold(t)
		done := make(chan error, 1)
		go func() {
			_, err := submitPair(ctx, txmp, tx, nil)
			done <- err
		}()
		waitEntered(t, entered)
		app.unhold()

		txmp.Flush()
		_, dupErr := submitPair(ctx, txmp, tx, nil)
		require.NoError(t, dupErr)
		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 1, nil, nil, PreCheckMaxBytes(txSize-1), nil, nil, false))
		txmp.Unlock()
		release()

		err := <-done
		require.Equal(t, types.ErrTxInCache, err)
		assert.False(t, types.IsPreCheckError(err))
		assert.Equal(t, 2, app.calls())
		assert.Equal(t, 1, txmp.Size())
		assert.Equal(t, tx, txmp.GetTxByHash(tx.Key()))
		assert.True(t, txmp.cache.Has(tx))
	})

	t.Run("witness refusal precedence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		txmp, app := setupWitness(ctx, t, segwitParams(1000), true)

		witness := []byte("signature")
		tx := envelope(witness, "body")
		txSize := types.ComputeProtoSizeForTxs([]types.Tx{tx})

		entered, release := app.hold(t)
		done := make(chan error, 1)
		go func() {
			_, err := submitPair(ctx, txmp, tx, witness)
			done <- err
		}()
		waitEntered(t, entered)

		txmp.Lock()
		require.NoError(t, txmp.Update(ctx, 1, nil, nil, PreCheckMaxBytes(txSize-1), nil, segwitParams(0), false))
		txmp.Unlock()
		release()

		err := <-done
		require.ErrorIs(t, err, types.ErrWitnessesForbidden)
		assert.False(t, types.IsPreCheckError(err))
		requireNoTrace(t, txmp, tx)
		assert.Zero(t, txmp.Size())
	})
}
