package statesync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sm "github.com/dashpay/tenderdash/internal/state"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// The consensus params a peer serves are persisted by Bootstrap, and their hash
// covers only Block.MaxBytes, Block.MaxGas and Version.ConsensusVersion. Values
// outside that cover must therefore be validated, and validated first: a peer that
// tampers with them also controls the hash it advertises.
func TestVerifyConsensusParams(t *testing.T) {
	const height = int64(7)

	valid := types.DefaultConsensusParams()
	require.NoError(t, valid.ValidateConsensusParams())

	invalid := types.DefaultConsensusParams()
	invalid.Timeout.Vote = -1
	threshold := uint64(1)
	withUnsignedThreshold := *types.DefaultConsensusParams()
	withUnsignedThreshold.Validator.VotingPowerThreshold = &threshold

	testCases := []struct {
		name             string
		params           types.ConsensusParams
		hash             tmbytes.HexBytes
		trustedThreshold *uint64
		errorIs          string
		expectOK         bool
	}{
		{
			name:     "valid params with a matching hash",
			params:   *valid,
			hash:     valid.HashConsensusParams(),
			expectOK: true,
		},
		{
			name:    "valid params with a mismatched hash",
			params:  *valid,
			hash:    tmbytes.HexBytes("not the params hash"),
			errorIs: "consensus params hash mismatch",
		},
		{
			name:    "invalid params with a matching hash",
			params:  *invalid,
			hash:    invalid.HashConsensusParams(),
			errorIs: "invalid consensus params",
		},
		{
			name:    "invalid params with a mismatched hash",
			params:  *invalid,
			hash:    tmbytes.HexBytes("not the params hash"),
			errorIs: "invalid consensus params",
		},
		{
			name:             "voting threshold matches trusted local state",
			params:           withUnsignedThreshold,
			hash:             withUnsignedThreshold.HashConsensusParams(),
			trustedThreshold: &threshold,
			expectOK:         true,
		},
		{
			name:    "voting threshold has no trusted local value",
			params:  withUnsignedThreshold,
			hash:    withUnsignedThreshold.HashConsensusParams(),
			errorIs: "does not match trusted local state",
		},
		{
			name:             "voting threshold differs from trusted local state",
			params:           *valid,
			hash:             valid.HashConsensusParams(),
			trustedThreshold: &threshold,
			errorIs:          "does not match trusted local state",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			err := verifyConsensusParams(tc.params, tc.hash, height, tc.trustedThreshold)
			if tc.expectOK {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errorIs)
		})
	}
}

func TestApplyVotingPowerThreshold(t *testing.T) {
	const threshold = uint64(123)
	validators, _ := types.RandValidatorSet(4)
	lastValidators := validators.Copy()
	state := sm.State{
		Validators:     validators,
		LastValidators: lastValidators,
		ConsensusParams: types.ConsensusParams{
			Validator: types.ValidatorParams{VotingPowerThreshold: ptr(threshold)},
		},
	}

	applyVotingPowerThreshold(&state)

	require.Equal(t, threshold, state.Validators.VotingPowerThreshold)
	require.Equal(t, threshold, state.LastValidators.VotingPowerThreshold)
}

func ptr[T any](value T) *T {
	return &value
}

func TestVerifyConsensusParamsEvidenceModes(t *testing.T) {
	for _, maxBytes := range []int64{0, 1000, 0, 2000} {
		params := *types.DefaultConsensusParams()
		params.Evidence.MaxBytes = maxBytes
		require.NoError(t, verifyConsensusParams(params, params.HashConsensusParams(), 10, nil))
		require.Error(t, verifyConsensusParams(params, tmbytes.HexBytes("untrusted hash"), 10, nil))
	}
}

// From CONSENSUS_VERSION_2 the proposer liveness timeouts decide what a
// validator sends to the others, so a peer handing a state-syncing node params
// must not be able to change them unnoticed.
func TestVerifyConsensusParamsProposerLivenessTimeouts(t *testing.T) {
	trusted := *types.DefaultConsensusParams()
	trusted.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
	trustedHash := trusted.HashConsensusParams()
	require.NoError(t, verifyConsensusParams(trusted, trustedHash, 10, nil))

	tampered := trusted
	tampered.Timeout.ProposerHeartbeat = time.Hour
	tampered.Timeout.ProposerSilence = 2 * time.Hour
	require.NoError(t, tampered.ValidateConsensusParams(), "the tampered params are valid on their own")
	assert.Error(t, verifyConsensusParams(tampered, trustedHash, 10, nil))
}

func TestVerifyConsensusParamsVersion3RequiresVotingPowerThreshold(t *testing.T) {
	const v3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	types.SetMaxConsensusVersionForTesting(t, v3)

	missing := *types.DefaultConsensusParams()
	missing.Version.ConsensusVersion = v3
	missing.Validator.VotingPowerThreshold = nil
	missing.Timeout.ProposerHeartbeat = time.Second
	missing.Timeout.ProposerSilence = 5 * time.Second
	assert.ErrorContains(t, verifyConsensusParams(missing, missing.HashConsensusParams(), 10, nil), "validator.threshold")

	incompleteLiveness := *types.DefaultConsensusParams()
	incompleteLiveness.Version.ConsensusVersion = v3
	incompleteLiveness.Validator.VotingPowerThreshold = ptr(uint64(0))
	assert.ErrorContains(t, verifyConsensusParams(incompleteLiveness, tmbytes.HexBytes("any"), 10, nil), "must be greater than 0")

	for _, threshold := range []uint64{0, 150} {
		params := *types.DefaultConsensusParams()
		params.Version.ConsensusVersion = v3
		params.Validator.VotingPowerThreshold = ptr(threshold)
		params.Timeout.ProposerHeartbeat = time.Second
		params.Timeout.ProposerSilence = 5 * time.Second
		require.NoError(t, verifyConsensusParams(params, params.HashConsensusParams(), 10, ptr(threshold)))
	}
}

// From CONSENSUS_VERSION_3 (FullCommitmentEnabled), the full consensus params
// hash commits Validator.VotingPowerThreshold, so a validated snapshot whose
// threshold differs from local genesis is accepted with a matching
// authenticated hash and rejected when the hash is stale or mismatched.
func TestVerifyConsensusParamsFullCommitmentVotingPowerThreshold(t *testing.T) {
	types.SetMaxConsensusVersionForTesting(t, int32(tmproto.VersionParams_CONSENSUS_VERSION_3))

	const height = int64(10)
	localThreshold := uint64(100)
	peerThreshold := uint64(200)

	peerParams := *types.DefaultConsensusParams()
	peerParams.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	peerParams.Validator.VotingPowerThreshold = ptr(peerThreshold)
	peerParams.Timeout.ProposerHeartbeat = time.Second
	peerParams.Timeout.ProposerSilence = 5 * time.Second
	require.NoError(t, peerParams.ValidateConsensusParams())
	authenticatedHash := peerParams.HashConsensusParams()

	staleParams := peerParams
	staleParams.Validator.VotingPowerThreshold = ptr(localThreshold)
	staleHash := staleParams.HashConsensusParams()
	require.NotEqual(t, authenticatedHash, staleHash)

	testCases := []struct {
		name             string
		hash             tmbytes.HexBytes
		trustedThreshold *uint64
		expectOK         bool
	}{
		{
			name:             "accepted with different local threshold and matching hash",
			hash:             authenticatedHash,
			trustedThreshold: ptr(localThreshold),
			expectOK:         true,
		},
		{
			name:             "accepted with nil local threshold and matching hash",
			hash:             authenticatedHash,
			trustedThreshold: nil,
			expectOK:         true,
		},
		{
			name:             "rejected with stale local threshold hash",
			hash:             staleHash,
			trustedThreshold: ptr(localThreshold),
		},
		{
			name:             "rejected with mismatched hash",
			hash:             tmbytes.HexBytes("not the params hash"),
			trustedThreshold: ptr(localThreshold),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyConsensusParams(peerParams, tc.hash, height, tc.trustedThreshold)
			if tc.expectOK {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "consensus params hash mismatch")
		})
	}
}
