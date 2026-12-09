package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	kvsink "github.com/dashpay/tenderdash/internal/state/indexer/sink/kv"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

func committedTestEnvironment(t *testing.T) (*Environment, *mempool.TxMempool) {
	t.Helper()
	client := abciclient.NewLocalClient(log.NewNopLogger(), abci.NewBaseApplication())
	require.NoError(t, client.Start(t.Context()))
	t.Cleanup(client.Wait)

	cfg := config.TestMempoolConfig()
	cfg.KeepInvalidTxsInCache = true
	mp := mempool.NewTxMempool(log.NewNopLogger(), cfg, client)
	return &Environment{Config: *config.DefaultRPCConfig(), Mempool: mp, Logger: log.NewNopLogger()}, mp
}

func requireCommittedAt(t *testing.T, err error, height int64) {
	t.Helper()
	var committed types.ErrTxAlreadyCommitted
	require.ErrorAs(t, err, &committed)
	assert.Equal(t, height, committed.Height)
}

var checkingBroadcastRoutes = map[string]func(context.Context, *Environment, types.Tx) error{
	"broadcast_tx": func(ctx context.Context, env *Environment, tx types.Tx) error {
		_, err := env.BroadcastTx(ctx, &coretypes.RequestBroadcastTx{Tx: tx})
		return err
	},
	"broadcast_tx_sync": func(ctx context.Context, env *Environment, tx types.Tx) error {
		_, err := env.BroadcastTxSync(ctx, &coretypes.RequestBroadcastTx{Tx: tx})
		return err
	},
	"broadcast_tx_commit": func(ctx context.Context, env *Environment, tx types.Tx) error {
		_, err := env.BroadcastTxCommit(ctx, &coretypes.RequestBroadcastTx{Tx: tx})
		return err
	},
}

// A duplicate of a transaction committed with an error result is answered
// TxAlreadyCommitted while its TxID is also in the mempool's cache.
func TestBroadcastTxCommittedDuplicate(t *testing.T) {
	for name, route := range checkingBroadcastRoutes {
		t.Run(name, func(t *testing.T) {
			env, mp := committedTestEnvironment(t)
			tx := types.Tx("committed")

			res, err := env.BroadcastTx(t.Context(), &coretypes.RequestBroadcastTx{Tx: tx})
			require.NoError(t, err)
			require.Equal(t, abci.CodeTypeOK, res.Code)

			mp.Lock()
			err = mp.Update(t.Context(), 4, types.Txs{tx}, []*abci.ExecTxResult{{Code: 1}}, nil, nil, false)
			mp.Unlock()
			require.NoError(t, err)

			requireCommittedAt(t, route(t.Context(), env, tx), 4)
		})
	}
}

// With the transaction index enabled, a transaction the index holds is
// answered as committed without reaching the mempool, so the answer outlives
// the committed cache entry.
func TestBroadcastTxIndexedDuplicate(t *testing.T) {
	for name, route := range checkingBroadcastRoutes {
		t.Run(name, func(t *testing.T) {
			env, mp := committedTestEnvironment(t)
			indexed, fresh := types.Tx("indexed"), types.Tx("fresh")
			sink := kvsink.NewEventSink(dbm.NewMemDB())
			require.NoError(t, sink.IndexTxEvents([]*abci.TxResult{
				{Height: 7, Tx: indexed, Result: abci.ExecTxResult{Code: 1}},
			}))
			env.EventSinks = []indexer.EventSink{sink}

			requireCommittedAt(t, route(t.Context(), env, indexed), 7)

			res, err := env.BroadcastTx(t.Context(), &coretypes.RequestBroadcastTx{Tx: fresh})
			require.NoError(t, err)
			require.Equal(t, abci.CodeTypeOK, res.Code)
			require.Equal(t, types.Txs{fresh}, mp.ReapMaxTxs(-1))
		})
	}
}
