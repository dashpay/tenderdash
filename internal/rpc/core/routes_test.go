package core

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	rpctypes "github.com/dashpay/tenderdash/rpc/jsonrpc/types"
	"github.com/dashpay/tenderdash/types"
)

type recordingRPCService struct {
	*Environment

	called  string
	tx      types.Tx
	witness []byte

	txReq            *coretypes.RequestTx
	unconfirmedTxReq *coretypes.RequestUnconfirmedTx
}

func (s *recordingRPCService) reset() {
	s.called = ""
	s.tx = nil
	s.witness = nil
	s.txReq = nil
	s.unconfirmedTxReq = nil
}

func (s *recordingRPCService) CheckTx(_ context.Context, req *coretypes.RequestCheckTx) (*coretypes.ResultCheckTx, error) {
	s.called = "CheckTx"
	s.tx = req.Tx
	s.witness = req.Witness
	return &coretypes.ResultCheckTx{}, nil
}

func (s *recordingRPCService) BroadcastTx(_ context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTx, error) {
	s.called = "BroadcastTx"
	s.tx = req.Tx
	s.witness = req.Witness
	return &coretypes.ResultBroadcastTx{Hash: req.Tx.Hash()}, nil
}

func (s *recordingRPCService) BroadcastTxCommit(_ context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTxCommit, error) {
	s.called = "BroadcastTxCommit"
	s.tx = req.Tx
	s.witness = req.Witness
	return &coretypes.ResultBroadcastTxCommit{Hash: req.Tx.Hash()}, nil
}

func (s *recordingRPCService) BroadcastTxAsync(_ context.Context, req *coretypes.RequestBroadcastTx) (*coretypes.ResultBroadcastTx, error) {
	s.called = "BroadcastTxAsync"
	s.tx = req.Tx
	s.witness = req.Witness
	return &coretypes.ResultBroadcastTx{Hash: req.Tx.Hash()}, nil
}

func (s *recordingRPCService) Tx(_ context.Context, req *coretypes.RequestTx) (*coretypes.ResultTx, error) {
	s.called = "Tx"
	s.txReq = req
	return &coretypes.ResultTx{}, nil
}

func (s *recordingRPCService) UnconfirmedTx(_ context.Context, req *coretypes.RequestUnconfirmedTx) (*coretypes.ResultUnconfirmedTx, error) {
	s.called = "UnconfirmedTx"
	s.unconfirmedTxReq = req
	return &coretypes.ResultUnconfirmedTx{}, nil
}

func TestTxRoutesPositionalParams(t *testing.T) {
	svc := &recordingRPCService{Environment: &Environment{}}
	routes := NewRoutesMap(svc, nil)

	tx := types.Tx("hello-tx")
	witness := []byte("witness-bytes")
	txB64 := base64.StdEncoding.EncodeToString(tx)
	witnessB64 := base64.StdEncoding.EncodeToString(witness)

	txRoutes := []struct {
		name       string
		wantMethod string
	}{
		{name: "check_tx", wantMethod: "CheckTx"},
		{name: "broadcast_tx", wantMethod: "BroadcastTx"},
		{name: "broadcast_tx_commit", wantMethod: "BroadcastTxCommit"},
		{name: "broadcast_tx_sync", wantMethod: "BroadcastTx"},
		{name: "broadcast_tx_async", wantMethod: "BroadcastTxAsync"},
	}

	validCases := []struct {
		name        string
		params      string
		wantTx      types.Tx
		wantWitness []byte
	}{
		{
			name:        "positional tx only",
			params:      fmt.Sprintf(`[%q]`, txB64),
			wantTx:      tx,
			wantWitness: nil,
		},
		{
			name:        "positional tx and witness",
			params:      fmt.Sprintf(`[%q,%q]`, txB64, witnessB64),
			wantTx:      tx,
			wantWitness: witness,
		},
		{
			name:        "positional tx and null witness",
			params:      fmt.Sprintf(`[%q,null]`, txB64),
			wantTx:      tx,
			wantWitness: nil,
		},
		{
			name:        "named tx only",
			params:      fmt.Sprintf(`{"tx":%q}`, txB64),
			wantTx:      tx,
			wantWitness: nil,
		},
		{
			name:        "named tx and witness",
			params:      fmt.Sprintf(`{"tx":%q,"witness":%q}`, txB64, witnessB64),
			wantTx:      tx,
			wantWitness: witness,
		},
	}

	for _, route := range txRoutes {
		rf := routes[route.name]
		require.NotNil(t, rf, "route %q missing from NewRoutesMap", route.name)

		for _, tc := range validCases {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				svc.reset()
				res, err := rf.Call(t.Context(), json.RawMessage(tc.params))
				require.NoError(t, err)
				require.NotNil(t, res)
				assert.Equal(t, route.wantMethod, svc.called)
				assert.Equal(t, tc.wantTx, svc.tx)
				assert.Equal(t, tc.wantWitness, svc.witness)
			})
		}

		invalidCases := []struct {
			name   string
			params string
		}{
			{name: "positional empty array", params: `[]`},
			{name: "positional too many args", params: fmt.Sprintf(`[%q,%q,"extra"]`, txB64, witnessB64)},
		}

		for _, tc := range invalidCases {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				svc.reset()
				res, err := rf.Call(t.Context(), json.RawMessage(tc.params))
				require.Error(t, err)
				assert.Nil(t, res)
				assert.Empty(t, svc.called)

				var rpcErr *rpctypes.RPCError
				require.ErrorAs(t, err, &rpcErr)
				assert.Equal(t, int(rpctypes.CodeInvalidParams), rpcErr.Code)
			})
		}
	}
}

func TestUnrelatedRoutesPreservePositionalArity(t *testing.T) {
	svc := &recordingRPCService{Environment: &Environment{}}
	routes := NewRoutesMap(svc, nil)

	hash := bytes.HexBytes{0x01, 0x02, 0x03, 0x04}
	hashHex := hex.EncodeToString(hash)

	t.Run("tx rejects missing trailing positional arg", func(t *testing.T) {
		rf := routes["tx"]
		require.NotNil(t, rf)

		for _, params := range []string{`[]`, fmt.Sprintf(`[%q]`, hashHex), fmt.Sprintf(`[%q,true,"extra"]`, hashHex)} {
			svc.reset()
			res, err := rf.Call(t.Context(), json.RawMessage(params))
			require.Error(t, err, "params=%s", params)
			assert.Nil(t, res)
			assert.Empty(t, svc.called)

			var rpcErr *rpctypes.RPCError
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, int(rpctypes.CodeInvalidParams), rpcErr.Code)
		}

		svc.reset()
		res, err := rf.Call(t.Context(), json.RawMessage(fmt.Sprintf(`[%q,true]`, hashHex)))
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "Tx", svc.called)
		assert.Equal(t, &coretypes.RequestTx{Hash: hash, Prove: true}, svc.txReq)

		svc.reset()
		res, err = rf.Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"hash":%q}`, hashHex)))
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "Tx", svc.called)
		assert.Equal(t, &coretypes.RequestTx{Hash: hash}, svc.txReq)
	})

	t.Run("unconfirmed_tx keeps required positional arity despite omitempty tag", func(t *testing.T) {
		rf := routes["unconfirmed_tx"]
		require.NotNil(t, rf)

		svc.reset()
		res, err := rf.Call(t.Context(), json.RawMessage(`[]`))
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Empty(t, svc.called)

		var rpcErr *rpctypes.RPCError
		require.ErrorAs(t, err, &rpcErr)
		assert.Equal(t, int(rpctypes.CodeInvalidParams), rpcErr.Code)

		svc.reset()
		res, err = rf.Call(t.Context(), json.RawMessage(fmt.Sprintf(`[%q]`, hashHex)))
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "UnconfirmedTx", svc.called)
		assert.Equal(t, &coretypes.RequestUnconfirmedTx{TxHash: hash}, svc.unconfirmedTxReq)
	})

	t.Run("zero-arg status rejects positional arg", func(t *testing.T) {
		rf := routes["status"]
		require.NotNil(t, rf)

		res, err := rf.Call(t.Context(), json.RawMessage(`["extra"]`))
		require.Error(t, err)
		assert.Nil(t, res)

		var rpcErr *rpctypes.RPCError
		require.ErrorAs(t, err, &rpcErr)
		assert.Equal(t, int(rpctypes.CodeInvalidParams), rpcErr.Code)
	})
}
