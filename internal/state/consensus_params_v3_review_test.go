package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// A present version group alone, with consensus_version 0, is a decrease from a
// non-zero version on every source, InitChain included: it is not mistaken for
// an empty update.
func TestConsensusVersionSoleZeroVersionGroupIsDecrease(t *testing.T) {
	for _, source := range []string{InitChainSource, PrepareProposalSource, ProcessProposalSource} {
		t.Run(source, func(t *testing.T) {
			params := *types.DefaultConsensusParams()
			params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
			vals, _ := factory.MockValidatorSet()
			base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals}
			if source == InitChainSource {
				base.LastBlockHeight = 0
			}
			_, err := NewCurrentRoundState(nil, RoundParams{
				Source:                source,
				ConsensusParamUpdates: &tmproto.ConsensusParams{Version: &tmproto.VersionParams{}},
			}, base)
			assert.ErrorContains(t, err, "consensus version must not decrease")
		})
	}
}

// With FULL params (version 3), validator.threshold must be set explicitly:
// nil is rejected even with no parameter update, while explicit 0 derives the
// live threshold from the quorum default on both the same-quorum and the
// new-quorum path. Below version 3, nil is still allowed and the same-quorum
// path keeps the copied threshold, as history was built.
func TestVotingPowerThresholdDerivedOnMembershipChange(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	const stale uint64 = 150
	ptr := func(v uint64) *uint64 { return &v }
	otherQuorum := crypto.QuorumHash(tmbytes.MustHexDecode(
		"AABBCCDDEEFF00112233445566778899AABBCCDDEEFF00112233445566778899"))

	for _, tc := range []struct {
		name            string
		version         int32
		paramsThreshold *uint64
		newQuorum       bool
		want            uint64
		wantErr         string
	}{
		{"version 3, explicit 0, same quorum", 3, ptr(0), false, 0, ""},
		{"version 3, explicit 0, new quorum", 3, ptr(0), true, 0, ""},
		{"version 3, nil threshold rejected on same quorum", 3, nil, false, 0, "validator.threshold"},
		{"version 3, nil threshold rejected on new quorum", 3, nil, true, 0, "validator.threshold"},
		{"version 2, nil, same quorum keeps the copy", 2, nil, false, stale, ""},
		{"version 2, nil, new quorum", 2, nil, true, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := *types.DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			params.Validator.VotingPowerThreshold = tc.paramsThreshold
			vals, _ := factory.MockValidatorSet()
			vals.VotingPowerThreshold = stale
			vsu := vals.ABCIEquivalentValidatorUpdates()
			if tc.newQuorum {
				vsu.QuorumHash = otherQuorum
			}
			base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals}

			candidate, err := NewCurrentRoundState(nil, RoundParams{
				Source:             ProcessProposalSource,
				ValidatorSetUpdate: vsu,
			}, base)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, candidate.NextValidators.VotingPowerThreshold)
			assert.Equal(t, tc.paramsThreshold, candidate.NextConsensusParams.Validator.VotingPowerThreshold)
			assert.Equal(t, stale, base.Validators.VotingPowerThreshold, "the base validator set is not modified")
		})
	}
}
