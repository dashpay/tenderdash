package kvstore

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/abci/types"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	pbversion "github.com/dashpay/tenderdash/proto/tendermint/version"
	tmtypes "github.com/dashpay/tenderdash/types"
)

func witnessEnvelope(witness []byte, body string) []byte {
	hash := sha256.Sum256(witness)
	tx := append([]byte{tmtypes.EnvelopeMarker, tmtypes.EnvelopeVersion1}, hash[:]...)
	return append(tx, body...)
}

func TestKVStoreWitnesses(t *testing.T) {
	ctx := t.Context()
	witness := []byte("witness")
	plain, envelope := []byte("plain=1"), witnessEnvelope(witness, "wkey=wvalue")
	txs := [][]byte{plain, envelope}

	app := newKvApp(ctx, t, 1)
	prep, err := app.PrepareProposal(ctx, &types.RequestPrepareProposal{
		Txs: txs, Witnesses: [][]byte{nil, witness}, Height: 1, MaxTxBytes: 40960,
	})
	require.NoError(t, err)
	require.Len(t, prep.TxRecords, 2)
	assert.Empty(t, prep.TxRecords[0].Witness)
	assert.Equal(t, witness, prep.TxRecords[1].Witness)

	header := &tmproto.PartSetHeader{Total: 1, Hash: make([]byte, 32)}
	for round, tc := range []struct {
		name      string
		witnesses [][]byte
		omitted   bool
		want      types.ResponseProcessProposal_ProposalStatus
	}{
		{"supplied", [][]byte{nil, witness}, false, types.ResponseProcessProposal_ACCEPT},
		{"missing", nil, false, types.ResponseProcessProposal_REJECT},
		{"omitted", nil, true, types.ResponseProcessProposal_ACCEPT},
	} {
		resp, err := app.ProcessProposal(ctx, &types.RequestProcessProposal{
			Txs: txs, Witnesses: tc.witnesses, WitnessesOmitted: tc.omitted, WitnessPartSetHeader: header,
			Height: 1, Round: int32(round), Version: &pbversion.Consensus{App: 1},
		})
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, resp.Status, tc.name)
	}
}

// The body of an envelope is the transaction the application executes.
func TestKVStoreEnvelopeBody(t *testing.T) {
	ctx := t.Context()
	app := newKvApp(ctx, t, 1)
	testKVStore(ctx, t, app, witnessEnvelope([]byte("witness"), "wkey=wvalue"), "wkey", "wvalue", 1)
}
