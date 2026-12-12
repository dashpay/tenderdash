package tests

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abciclient "github.com/dashpay/tenderdash/abci/client"
	abciserver "github.com/dashpay/tenderdash/abci/server"
	"github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/libs/log"
	tmtypes "github.com/dashpay/tenderdash/types"
)

const (
	// limitTxBytes and limitWitnessBytes are the largest Block.MaxBytes and
	// Block.MaxWitnessBytes that together satisfy the parameter rule
	// max_bytes + max_witness_bytes <= MaxBlockSizeBytes - 1 MiB.
	limitWitnessBytes = 32 << 20
	limitTxBytes      = tmtypes.MaxBlockSizeBytes - 1<<20 - limitWitnessBytes
	limitEntryBytes   = 64 << 10
)

// limitPairs returns transactions that fill limitTxBytes and witnesses that
// fill limitWitnessBytes, each as raw bytes.
func limitPairs() (txs, witnesses [][]byte) {
	n := limitTxBytes / limitEntryBytes
	witnessSize := limitWitnessBytes / n
	for i := range n {
		txs = append(txs, bytes.Repeat([]byte{byte(i)}, limitEntryBytes))
		witnesses = append(witnesses, bytes.Repeat([]byte{byte(i + 1)}, witnessSize))
	}
	return txs, witnesses
}

// limitApp receives a RequestProcessProposal and answers a
// ResponsePrepareProposal that carry every transaction and witness of a block
// at the size limits.
type limitApp struct {
	types.BaseApplication
	received chan *types.RequestProcessProposal
	response *types.ResponsePrepareProposal
}

func (app *limitApp) ProcessProposal(_ context.Context, req *types.RequestProcessProposal) (*types.ResponseProcessProposal, error) {
	app.received <- req
	return &types.ResponseProcessProposal{Status: types.ResponseProcessProposal_ACCEPT}, nil
}

func (app *limitApp) PrepareProposal(context.Context, *types.RequestPrepareProposal) (*types.ResponsePrepareProposal, error) {
	return app.response, nil
}

// Both transports carry a request and a response at the size limits that the
// consensus parameters allow (spec: segregated witness, ConsensusParams).
func TestTransportsCarryMessagesAtTheSizeLimits(t *testing.T) {
	txs, witnesses := limitPairs()
	request := &types.RequestProcessProposal{Txs: txs, Witnesses: witnesses, Height: 1}
	records := make([]*types.TxRecord, len(txs))
	results := make([]*types.ExecTxResult, len(txs))
	for i := range txs {
		records[i] = &types.TxRecord{Action: types.TxRecord_UNMODIFIED, Tx: txs[i], Witness: witnesses[i]}
		results[i] = &types.ExecTxResult{}
	}
	response := &types.ResponsePrepareProposal{TxRecords: records, TxResults: results, AppVersion: 1}
	limit := tmtypes.MaxBlockSizeBytes - 1<<20
	for _, size := range []int{request.Size(), response.Size()} {
		require.GreaterOrEqual(t, size, limit)
		require.LessOrEqual(t, size, types.MaxMessageSize)
	}

	for _, transport := range []string{"socket", "grpc"} {
		t.Run(transport, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			logger := log.NewNopLogger()
			app := &limitApp{received: make(chan *types.RequestProcessProposal, 1), response: response}
			addr := fmt.Sprintf("unix://%s", filepath.Join(t.TempDir(), "abci.sock"))

			server, err := abciserver.NewServer(logger, addr, transport, app)
			require.NoError(t, err)
			require.NoError(t, server.Start(ctx))
			t.Cleanup(server.Wait)
			client, err := abciclient.NewClient(logger, config.AbciConfig{Address: addr, Transport: transport}, true)
			require.NoError(t, err)
			require.NoError(t, client.Start(ctx))
			t.Cleanup(client.Wait)

			_, err = client.ProcessProposal(ctx, request)
			require.NoError(t, err)
			received := <-app.received
			assert.Equal(t, request.Size(), received.Size())
			assert.Equal(t, witnesses[len(witnesses)-1], received.Witnesses[len(witnesses)-1])

			got, err := client.PrepareProposal(ctx, &types.RequestPrepareProposal{Height: 1})
			require.NoError(t, err)
			assert.Equal(t, response.Size(), got.Size())
			assert.Equal(t, witnesses[0], got.TxRecords[0].Witness)
		})
	}
}
