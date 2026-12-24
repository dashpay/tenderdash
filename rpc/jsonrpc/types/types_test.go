package types

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

type SampleResult struct {
	Value string
}

// Valid JSON identifier texts.
var testIDs = []string{
	`"1"`, `"alphabet"`, `""`, `"àáâ"`, "-1", "0", "1", "100",
}

func TestResponses(t *testing.T) {
	for _, id := range testIDs {
		req := RPCRequest{id: json.RawMessage(id)}

		a := req.MakeResponse(&SampleResult{"hello"})
		b, err := json.Marshal(a)
		require.NoError(t, err, "input id: %q", id)
		s := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"Value":"hello"}}`, id)
		assert.Equal(t, s, string(b))

		d := req.MakeErrorf(CodeParseError, "hello world")
		e, err := json.Marshal(d)
		require.NoError(t, err)
		f := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"error":{"code":-32700,"message":"Parse error","data":"hello world"}}`, id)
		assert.Equal(t, f, string(e))

		g := req.MakeErrorf(CodeMethodNotFound, "foo")
		h, err := json.Marshal(g)
		require.NoError(t, err)
		i := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"error":{"code":-32601,"message":"Method not found","data":"foo"}}`, id)
		assert.Equal(t, string(h), i)
	}
}

func TestUnmarshallResponses(t *testing.T) {
	for _, id := range testIDs {
		response := &RPCResponse{}
		input := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"Value":"hello"}}`, id)
		require.NoError(t, json.Unmarshal([]byte(input), &response))

		req := RPCRequest{id: json.RawMessage(id)}
		a := req.MakeResponse(&SampleResult{"hello"})
		assert.Equal(t, *response, a)
	}
	var response RPCResponse
	const input = `{"jsonrpc":"2.0","id":true,"result":{"Value":"hello"}}`
	require.Error(t, json.Unmarshal([]byte(input), &response))
}

func TestRPCError(t *testing.T) {
	assert.Equal(t, "RPC error 12 - Badness: One worse than a code 11",
		fmt.Sprintf("%v", &RPCError{
			Code:    12,
			Message: "Badness",
			Data:    "One worse than a code 11",
		}))

	assert.Equal(t, "RPC error 12 - Badness",
		fmt.Sprintf("%v", &RPCError{
			Code:    12,
			Message: "Badness",
		}))
}

func TestRPCRequestMakeErrorMapsCodes(t *testing.T) {
	req := RPCRequest{id: json.RawMessage(`"1"`)}
	testCases := []struct {
		name string
		err  error
		want ErrorCode
	}{
		{"invalid request", coretypes.ErrInvalidRequest, CodeInvalidRequest},
		{"tx already in cache", types.ErrTxInCache, CodeTxAlreadyExists},
		{"tx already committed", fmt.Errorf("%w", types.ErrTxAlreadyCommitted{Height: 1}), CodeTxAlreadyCommitted},
		{"tx too large", types.ErrTxTooLarge{Max: 1, Actual: 2}, CodeTxTooLarge},
		{"witness too large", fmt.Errorf("%w", types.ErrWitnessTooLarge{Max: 1, Actual: 2}), CodeTxTooLarge},
		{"tx malformed", fmt.Errorf("%w: envelope without witness", types.ErrMalformedWitnessPair), CodeTxMalformed},
		{"witnesses forbidden", fmt.Errorf("%w", types.ErrWitnessesForbidden), CodeWitnessesForbidden},
		{"witness not held", fmt.Errorf("height 3: %w", coretypes.ErrWitnessNotHeld), CodeWitnessNotHeld},
		{"block seed not available", fmt.Errorf("height 3: %w", coretypes.ErrBlockSeedNotAvailable), CodeBlockSeedNotAvailable},
		{"mempool full", types.ErrMempoolIsFull{}, CodeMempoolIsFull},
		{"deadline exceeded", context.DeadlineExceeded, CodeTimeout},
		{"too many requests sentinel", coretypes.ErrTooManyRequests, CodeTooManyRequests},
		{"too many requests string", errors.New("too_many_requests: limiter triggered"), CodeTooManyRequests},
		{"broadcast confirmation", fmt.Errorf("%w", coretypes.ErrBroadcastConfirmationNotReceived), CodeBroadcastConfirmationNotReceived},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			resp := req.MakeError(tc.err)
			require.NotNil(t, resp.Error)
			assert.Equal(t, int(tc.want), resp.Error.Code)
		})
	}
}

func TestRPCRequestMakeErrorTxAlreadyCommitted(t *testing.T) {
	req := RPCRequest{id: json.RawMessage(`"1"`)}
	resp := req.MakeError(fmt.Errorf("broadcast: %w", types.ErrTxAlreadyCommitted{Height: 12345}))
	require.NotNil(t, resp.Error)
	assert.Equal(t, -32006, resp.Error.Code)
	assert.Equal(t, "Tx already committed", resp.Error.Message)

	out, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":"1","error":{"code":-32006,"message":"Tx already committed","data":"12345"}}`, string(out))
}

func TestRPCRequestMakeErrorWitnessRefusals(t *testing.T) {
	testCases := []struct {
		err     error
		code    int
		message string
	}{
		{types.ErrMalformedWitnessPair, -32007, "Tx malformed"},
		{types.ErrWitnessesForbidden, -32008, "Witnesses forbidden"},
		{coretypes.ErrWitnessNotHeld, -32009, "Witness not held"},
		{coretypes.ErrBlockSeedNotAvailable, -32011, "Block seed not available"},
	}
	for _, tc := range testCases {
		resp := RPCRequest{id: json.RawMessage(`"1"`)}.MakeError(tc.err)
		require.NotNil(t, resp.Error)
		assert.Equal(t, tc.code, resp.Error.Code)
		assert.Equal(t, tc.message, resp.Error.Message)
		assert.Equal(t, tc.err.Error(), resp.Error.Data)
	}
}

func TestRPCRequestMakeErrorDuplicateSender(t *testing.T) {
	pendingKey := types.Tx("pending-tx").Key()
	dupErr := fmt.Errorf("%w: sender %q, pending tx %X", types.ErrTxDuplicateSender, "alice", pendingKey[:])

	resp := RPCRequest{id: json.RawMessage(`"1"`)}.MakeError(dupErr)
	require.NotNil(t, resp.Error)
	assert.Equal(t, -32010, resp.Error.Code)
	assert.Equal(t, "Tx from the same sender already exists in mempool", resp.Error.Message)
	assert.Equal(t, fmt.Sprintf("tx from the same sender already exists in mempool: sender %q, pending tx %X", "alice", pendingKey[:]), resp.Error.Data)
}
