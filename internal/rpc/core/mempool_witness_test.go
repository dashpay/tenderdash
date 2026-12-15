package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/mempool"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

// witnessRecorder accepts every transaction and records the witnesses it is
// asked to check.
type witnessRecorder struct {
	abci.BaseApplication
	mtx       sync.Mutex
	witnesses [][]byte
}

func (app *witnessRecorder) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	app.witnesses = append(app.witnesses, bytes.Clone(req.Witness))
	return &abci.ResponseCheckTx{Code: abci.CodeTypeOK}, nil
}

func (app *witnessRecorder) checked() [][]byte {
	app.mtx.Lock()
	defer app.mtx.Unlock()
	return app.witnesses
}

func witnessTestEnvironment(t *testing.T, version tmproto.VersionParams_ConsensusVersion, maxWitnessBytes int64) (*Environment, *witnessRecorder) {
	t.Helper()
	app := &witnessRecorder{}
	client := abciclient.NewLocalClient(log.NewNopLogger(), app)
	require.NoError(t, client.Start(t.Context()))
	t.Cleanup(client.Wait)

	params := types.DefaultConsensusParams()
	params.Version.ConsensusVersion = int32(version)
	params.Block.MaxWitnessBytes = maxWitnessBytes
	mp := mempool.NewTxMempool(log.NewNopLogger(), config.TestMempoolConfig(), client,
		mempool.WithConsensusParamsSource(func() (types.ConsensusParams, error) { return *params, nil }))
	env := &Environment{Config: *config.DefaultRPCConfig(), Mempool: mp, ProxyApp: client, Logger: log.NewNopLogger()}
	require.NoError(t, env.StartAsyncBroadcasts(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, env.StopAsyncBroadcasts(ctx))
	})
	return env, app
}

func witnessEnvelope(witness []byte) types.Tx {
	hash := sha256.Sum256(witness)
	return append(append(types.Tx{types.EnvelopeMarker, types.EnvelopeVersion1}, hash[:]...), "body"...)
}

var witnessRoutes = map[string]func(context.Context, *Environment, types.Tx, []byte) error{
	"broadcast_tx": func(ctx context.Context, env *Environment, tx types.Tx, witness []byte) error {
		_, err := env.BroadcastTx(ctx, &coretypes.RequestBroadcastTx{Tx: tx, Witness: witness})
		return err
	},
	"broadcast_tx_sync": func(ctx context.Context, env *Environment, tx types.Tx, witness []byte) error {
		_, err := env.BroadcastTxSync(ctx, &coretypes.RequestBroadcastTx{Tx: tx, Witness: witness})
		return err
	},
	"broadcast_tx_commit": func(ctx context.Context, env *Environment, tx types.Tx, witness []byte) error {
		_, err := env.BroadcastTxCommit(ctx, &coretypes.RequestBroadcastTx{Tx: tx, Witness: witness})
		return err
	},
	"check_tx": func(ctx context.Context, env *Environment, tx types.Tx, witness []byte) error {
		_, err := env.CheckTx(ctx, &coretypes.RequestCheckTx{Tx: tx, Witness: witness})
		return err
	},
}

// Pairs refused before CheckTx are answered with their own errors and never
// reach the application.
func TestBroadcastTxWitnessRefusals(t *testing.T) {
	witness := []byte("signature")
	testCases := []struct {
		name    string
		version tmproto.VersionParams_ConsensusVersion
		max     int64
		tx      types.Tx
		witness []byte
		wantErr error
	}{
		{name: "witness before activation", version: tmproto.VersionParams_CONSENSUS_VERSION_2,
			tx: witnessEnvelope(witness), witness: witness, wantErr: types.ErrWitnessesForbidden},
		{name: "witness while the limit is zero", version: tmproto.VersionParams_CONSENSUS_VERSION_3,
			tx: witnessEnvelope(witness), witness: witness, wantErr: types.ErrWitnessesForbidden},
		{name: "mismatched witness", version: tmproto.VersionParams_CONSENSUS_VERSION_3, max: 1000,
			tx: witnessEnvelope(witness), witness: []byte("forged"), wantErr: types.ErrMalformedWitnessPair},
		{name: "envelope without witness", version: tmproto.VersionParams_CONSENSUS_VERSION_3, max: 1000,
			tx: witnessEnvelope(witness), wantErr: types.ErrMalformedWitnessPair},
		{name: "witness beside a plain transaction while the limit is zero", version: tmproto.VersionParams_CONSENSUS_VERSION_3,
			tx: types.Tx("plain"), witness: witness, wantErr: types.ErrMalformedWitnessPair},
		{name: "transaction starting with the marker without witness", version: tmproto.VersionParams_CONSENSUS_VERSION_3,
			tx: types.Tx{types.EnvelopeMarker, 1, 2}, wantErr: types.ErrMalformedWitnessPair},
	}

	for _, tc := range testCases {
		for route, call := range witnessRoutes {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				env, app := witnessTestEnvironment(t, tc.version, tc.max)

				err := call(t.Context(), env, tc.tx, tc.witness)
				require.ErrorIs(t, err, tc.wantErr)
				assert.Empty(t, app.checked())
				assert.Zero(t, env.Mempool.Size())
			})
		}
	}

	t.Run("witness too large", func(t *testing.T) {
		env, app := witnessTestEnvironment(t, tmproto.VersionParams_CONSENSUS_VERSION_3, types.WitnessEntrySize(witness)-1)
		for route, call := range witnessRoutes {
			var tooLarge types.ErrWitnessTooLarge
			require.ErrorAs(t, call(t.Context(), env, witnessEnvelope(witness), witness), &tooLarge, route)
		}
		assert.Empty(t, app.checked())
	})
}

// A well-formed pair reaches the application with its witness; check_tx does
// not add it to the mempool.
func TestBroadcastTxWitnessPassed(t *testing.T) {
	witness := []byte("signature")
	tx := witnessEnvelope(witness)

	t.Run("broadcast_tx", func(t *testing.T) {
		env, app := witnessTestEnvironment(t, tmproto.VersionParams_CONSENSUS_VERSION_3, 1000)
		res, err := env.BroadcastTx(t.Context(), &coretypes.RequestBroadcastTx{Tx: tx, Witness: witness})
		require.NoError(t, err)
		assert.Equal(t, abci.CodeTypeOK, res.Code)
		assert.Equal(t, [][]byte{witness}, app.checked())
		assert.Equal(t, 1, env.Mempool.Size())
	})

	t.Run("broadcast_tx_async", func(t *testing.T) {
		env, app := witnessTestEnvironment(t, tmproto.VersionParams_CONSENSUS_VERSION_3, 1000)
		req := &coretypes.RequestBroadcastTx{Tx: bytes.Clone(tx), Witness: bytes.Clone(witness)}
		_, err := env.BroadcastTxAsync(t.Context(), req)
		require.NoError(t, err)
		// Local callers may reuse the request as soon as the call returns.
		req.Witness[0] ^= 0xff
		require.Eventually(t, func() bool { return env.Mempool.Size() == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Equal(t, [][]byte{witness}, app.checked())
	})

	t.Run("check_tx", func(t *testing.T) {
		env, app := witnessTestEnvironment(t, tmproto.VersionParams_CONSENSUS_VERSION_3, 1000)
		res, err := env.CheckTx(t.Context(), &coretypes.RequestCheckTx{Tx: tx, Witness: witness})
		require.NoError(t, err)
		assert.Equal(t, abci.CodeTypeOK, res.Code)
		assert.Equal(t, [][]byte{witness}, app.checked())
		assert.Zero(t, env.Mempool.Size())
	})
}
