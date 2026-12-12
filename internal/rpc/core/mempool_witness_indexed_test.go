package core

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/internal/state/indexer"
	kvsink "github.com/dashpay/tenderdash/internal/state/indexer/sink/kv"
	dbm "github.com/dashpay/tenderdash/libs/db"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	"github.com/dashpay/tenderdash/types"
)

// S "Duplicate transactions": a malformed pair gets none of the duplicate
// answers, the transaction index included, while a well-formed pair that the
// index holds is answered TxAlreadyCommitted even when the parameters in force
// refuse its witness.
func TestBroadcastTxIndexAnswerAndWitnessRules(t *testing.T) {
	witness := []byte("signature")
	tx := witnessEnvelope(witness)
	committed := func(t *testing.T, err error) { requireCommittedAt(t, err, 7) }

	testCases := []struct {
		name    string
		version tmproto.VersionParams_ConsensusVersion
		max     int64
		witness []byte
		verify  func(*testing.T, error)
	}{
		{name: "mismatched witness", version: tmproto.VersionParams_CONSENSUS_VERSION_3, max: 1000,
			witness: []byte("forged"), verify: func(t *testing.T, err error) {
				require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
				var committed types.ErrTxAlreadyCommitted
				require.NotErrorAs(t, err, &committed)
			}},
		{name: "witness before activation", version: tmproto.VersionParams_CONSENSUS_VERSION_2,
			witness: witness, verify: committed},
		{name: "witness while the limit is zero", version: tmproto.VersionParams_CONSENSUS_VERSION_3,
			witness: witness, verify: committed},
		{name: "witness above the limit", version: tmproto.VersionParams_CONSENSUS_VERSION_3,
			max: types.WitnessEntrySize(witness) - 1, witness: witness, verify: committed},
	}

	for _, tc := range testCases {
		for _, route := range []string{"broadcast_tx", "broadcast_tx_commit"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				env, app := witnessTestEnvironment(t, tc.version, tc.max)
				sink := kvsink.NewEventSink(dbm.NewMemDB())
				require.NoError(t, sink.IndexTxEvents([]*abci.TxResult{
					{Height: 7, Tx: tx, Result: abci.ExecTxResult{Code: abci.CodeTypeOK}},
				}))
				env.EventSinks = []indexer.EventSink{sink}

				var err error
				switch route {
				case "broadcast_tx":
					_, err = env.BroadcastTx(t.Context(), &coretypes.RequestBroadcastTx{Tx: tx, Witness: tc.witness})
				case "broadcast_tx_commit":
					_, err = env.BroadcastTxCommit(t.Context(), &coretypes.RequestBroadcastTx{Tx: tx, Witness: tc.witness})
				}
				tc.verify(t, err)
				require.Empty(t, app.checked())
			})
		}
	}
}

// A pair whose TxID the mempool knows as committed is answered
// TxAlreadyCommitted on every route that checks it, even after the witness
// limit in force was lowered or set to zero.
func TestBroadcastTxCommittedBeforeWitnessRules(t *testing.T) {
	witness := []byte("signature")
	tx := witnessEnvelope(witness)

	for _, max := range []int64{types.WitnessEntrySize(witness) - 1, 0} {
		for route, call := range witnessRoutes {
			if route == "check_tx" {
				continue
			}
			t.Run(fmt.Sprintf("limit %d/%s", max, route), func(t *testing.T) {
				env, app := witnessTestEnvironment(t, tmproto.VersionParams_CONSENSUS_VERSION_3, 1000)
				params := types.DefaultConsensusParams()
				params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
				params.Block.MaxWitnessBytes = max
				env.Mempool.Lock()
				err := env.Mempool.Update(t.Context(), 4, types.Txs{tx}, []*abci.ExecTxResult{{Code: abci.CodeTypeOK}},
					nil, nil, params, false)
				env.Mempool.Unlock()
				require.NoError(t, err)

				requireCommittedAt(t, call(t.Context(), env, tx, witness), 4)
				require.Empty(t, app.checked())
			})
		}
	}
}
