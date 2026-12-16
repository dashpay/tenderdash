package core

import (
	"bytes"
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

type senderPriorityApp struct {
	abci.BaseApplication
}

func (a *senderPriorityApp) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	parts := bytes.Split(req.Tx, []byte("="))
	priority, err := strconv.ParseInt(string(parts[2]), 10, 64)
	if err != nil {
		return &abci.ResponseCheckTx{Code: 1}, nil
	}
	return &abci.ResponseCheckTx{
		Code:      abci.CodeTypeOK,
		Sender:    string(parts[0]),
		Priority:  priority,
		GasWanted: 1,
	}, nil
}

func newBroadcastTestEnv(t *testing.T, maxSize int) *Environment {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	client := abciclient.NewLocalClient(log.NewNopLogger(), &senderPriorityApp{})
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() {
		cancel()
		client.Wait()
	})

	mpCfg := config.DefaultMempoolConfig()
	mpCfg.Size = maxSize
	mpCfg.CacheSize = 100

	return &Environment{
		Config:  *config.DefaultRPCConfig(),
		Mempool: mempool.NewTxMempool(log.NewNopLogger(), mpCfg, client),
		Logger:  log.NewNopLogger(),
	}
}

func TestBroadcastTx_DroppedTxIsAnError(t *testing.T) {
	ctx := context.Background()

	methods := []struct {
		name string
		call func(*Environment, types.Tx) (any, error)
	}{
		{
			name: "BroadcastTx",
			call: func(env *Environment, tx types.Tx) (any, error) {
				res, err := env.BroadcastTx(ctx, &coretypes.RequestBroadcastTx{Tx: tx})
				if res == nil {
					return nil, err
				}
				return res, err
			},
		},
		{
			name: "BroadcastTxSync",
			call: func(env *Environment, tx types.Tx) (any, error) {
				res, err := env.BroadcastTxSync(ctx, &coretypes.RequestBroadcastTx{Tx: tx})
				if res == nil {
					return nil, err
				}
				return res, err
			},
		},
		{
			name: "BroadcastTxCommit",
			call: func(env *Environment, tx types.Tx) (any, error) {
				res, err := env.BroadcastTxCommit(ctx, &coretypes.RequestBroadcastTx{Tx: tx})
				if res == nil {
					return nil, err
				}
				return res, err
			},
		},
	}

	for _, m := range methods {
		t.Run(m.name+"/duplicate sender", func(t *testing.T) {
			env := newBroadcastTestEnv(t, 10)
			res, err := env.BroadcastTx(ctx, &coretypes.RequestBroadcastTx{Tx: types.Tx("alice=tx1=10")})
			require.NoError(t, err)
			require.Equal(t, abci.CodeTypeOK, res.Code)

			got, err := m.call(env, types.Tx("alice=tx2=10"))
			require.ErrorIs(t, err, types.ErrTxDuplicateSender)
			require.Nil(t, got)
		})

		t.Run(m.name+"/full mempool", func(t *testing.T) {
			env := newBroadcastTestEnv(t, 1)
			res, err := env.BroadcastTx(ctx, &coretypes.RequestBroadcastTx{Tx: types.Tx("alice=tx1=10")})
			require.NoError(t, err)
			require.Equal(t, abci.CodeTypeOK, res.Code)

			got, err := m.call(env, types.Tx("bob=tx2=10"))
			var fullErr types.ErrMempoolIsFull
			require.ErrorAs(t, err, &fullErr)
			require.Nil(t, got)
		})
	}
}
