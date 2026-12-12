package state_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/types"
)

// A sidecar whose parts carry valid proofs under the block's witness part set
// header but do not follow the fixed cut makes the block invalid (spec:
// segregated witness, Block validity, sidecar check 2), so ProcessProposal
// refuses it with ErrInvalidBlock before the application sees the block.
func TestProcessProposalRefusesNonCanonicalWitnessCut(t *testing.T) {
	w1 := []byte("witness one")
	plain, e1 := types.Tx("plain=1"), witnessEnvelope(w1, "k1=v1")
	txs := types.Txs{plain, e1}
	sidecar := types.WitnessData{nil, w1}.Encode()

	f := newWitnessExecFixture(t, version3, 2*int64(types.BlockPartSizeBytes))
	requests := f.expectProcessProposal(len(txs))
	block, _ := f.witnessBlock(t, txs, nil)

	// Same bytes, cut into 8-byte parts instead of BlockPartSizeBytes.
	parts := types.NewPartSetFromData(sidecar, 8)
	require.Greater(t, parts.Total(), uint32(1))
	header := parts.Header()
	block.WitnessPartSetHeader = &header

	_, err := f.blockExec.ProcessProposal(f.ctx, block, sm.BlockWitnesses{Parts: parts}, 0, f.state, false,
		types.VerifiedCommit{})
	require.Error(t, err, "a sidecar off the fixed cut must not reach the application")
	require.True(t, errors.As(err, &sm.ErrInvalidBlock{}), err)
	require.Empty(t, *requests, "the application must not see the block")
}
