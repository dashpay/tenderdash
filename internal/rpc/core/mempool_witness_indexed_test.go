package core

import (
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
// answers, the transaction index included; a witness while witnesses are
// forbidden is refused as such. Both are checked before anything else.
func TestBroadcastTxWitnessRefusalBeforeIndex(t *testing.T) {
	witness := []byte("signature")
	tx := witnessEnvelope(witness)

	testCases := []struct {
		name    string
		version tmproto.VersionParams_ConsensusVersion
		max     int64
		witness []byte
		wantErr error
	}{
		{name: "mismatched witness", version: tmproto.VersionParams_CONSENSUS_VERSION_3, max: 1000,
			witness: []byte("forged"), wantErr: types.ErrMalformedWitnessPair},
		{name: "witness before activation", version: tmproto.VersionParams_CONSENSUS_VERSION_2,
			witness: witness, wantErr: types.ErrWitnessesForbidden},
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
				require.ErrorIs(t, err, tc.wantErr)
				var committed types.ErrTxAlreadyCommitted
				require.NotErrorAs(t, err, &committed)
				require.Empty(t, app.checked())
			})
		}
	}
}
