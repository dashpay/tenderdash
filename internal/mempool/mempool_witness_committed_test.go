package mempool

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/types"
)

// S "Duplicate transactions": a well-formed pair whose TxID is known as
// committed is answered TxAlreadyCommitted even when the parameters now in
// force refuse it (its witness, or its size through the pre-check); a
// malformed pair is still refused as malformed.
func TestTxMempool_CommittedBeforeWitnessRules(t *testing.T) {
	witness := bytes.Repeat([]byte{1}, 100)
	tx := envelope(witness, "body")
	peer := TxInfo{SenderID: 1, SenderNodeID: "peer", Witness: witness}

	blockLimit := PreCheckMaxBytes(1)

	testCases := []struct {
		name     string
		params   *types.ConsensusParams
		preCheck PreCheckFunc
		info     TxInfo
		verify   func(*testing.T, error)
	}{
		{
			name:   "lower limit",
			params: segwitParams(types.WitnessEntrySize(witness) - 1),
			info:   TxInfo{Witness: witness},
			verify: func(t *testing.T, err error) { requireCommitted(t, err, 1) },
		},
		{
			name:   "witnesses forbidden",
			params: segwitParams(0),
			info:   TxInfo{Witness: witness},
			verify: func(t *testing.T, err error) { requireCommitted(t, err, 1) },
		},
		{
			name:   "witnesses forbidden, peer",
			params: segwitParams(0),
			info:   peer,
			verify: func(t *testing.T, err error) { require.Equal(t, types.ErrTxInCache, err) },
		},
		{
			name:     "block size limit",
			params:   segwitParams(1000),
			preCheck: blockLimit,
			info:     TxInfo{Witness: witness},
			verify:   func(t *testing.T, err error) { requireCommitted(t, err, 1) },
		},
		{
			name:     "block size limit, peer",
			params:   segwitParams(1000),
			preCheck: blockLimit,
			info:     peer,
			verify:   func(t *testing.T, err error) { require.Equal(t, types.ErrTxInCache, err) },
		},
		{
			name:     "malformed, block size limit",
			params:   segwitParams(1000),
			preCheck: blockLimit,
			info:     TxInfo{Witness: []byte("forged")},
			verify: func(t *testing.T, err error) {
				require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
				var committed types.ErrTxAlreadyCommitted
				require.NotErrorAs(t, err, &committed)
			},
		},
		{
			name:   "malformed",
			params: segwitParams(0),
			info:   TxInfo{Witness: []byte("forged")},
			verify: func(t *testing.T, err error) {
				require.ErrorIs(t, err, types.ErrMalformedWitnessPair)
				var committed types.ErrTxAlreadyCommitted
				require.NotErrorAs(t, err, &committed)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			txmp, app := setupWitness(ctx, t, segwitParams(1000), false)
			commitTx(ctx, t, txmp, 1, tx, abci.CodeTypeOK)
			txmp.Lock()
			require.NoError(t, txmp.Update(ctx, 2, nil, nil, tc.preCheck, nil, tc.params, false))
			txmp.Unlock()

			_, err := submit(ctx, txmp, tx, tc.info)
			tc.verify(t, err)
			assert.Zero(t, app.calls())
			assert.Nil(t, txmp.GetTxByHash(tx.Key()))
		})
	}
}
