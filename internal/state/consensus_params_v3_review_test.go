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

// With FULL params (version 3) and no threshold parameter, a membership change
// derives the live threshold from the params (the quorum default), on both the
// same-quorum and the new-quorum path. Below version 3 the same-quorum path
// keeps the copied threshold, as history was built.
func TestVotingPowerThresholdDerivedOnMembershipChange(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))
	const stale uint64 = 150
	otherQuorum := crypto.QuorumHash(tmbytes.MustHexDecode(
		"AABBCCDDEEFF00112233445566778899AABBCCDDEEFF00112233445566778899"))

	for _, tc := range []struct {
		name      string
		version   int32
		newQuorum bool
		want      uint64
	}{
		{"version 3, same quorum", 3, false, 0},
		{"version 3, new quorum", 3, true, 0},
		{"version 2, same quorum keeps the copy", 2, false, stale},
		{"version 2, new quorum", 2, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := *types.DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			params.Validator.VotingPowerThreshold = nil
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
			require.NoError(t, err)
			assert.Equal(t, tc.want, candidate.NextValidators.VotingPowerThreshold)
			assert.Nil(t, candidate.NextConsensusParams.Validator.VotingPowerThreshold)
			assert.Equal(t, stale, base.Validators.VotingPowerThreshold, "the base validator set is not modified")
		})
	}
}
