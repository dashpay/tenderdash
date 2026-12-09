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
