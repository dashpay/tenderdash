package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto"
)

func TestValidatorSetUpdatePublicKeyAvailability(t *testing.T) {
	complete, _ := RandValidatorSet(3)
	local := complete.Copy()
	for _, val := range local.Validators {
		val.PubKey = nil
	}
	local.HasPublicKeys = false
	require.NoError(t, local.UpdateWithChangeSet(complete.Validators[:1], complete.ThresholdPublicKey, complete.QuorumHash))
	require.False(t, local.HasPublicKeys, "one restored share is not enough")
	require.NoError(t, local.UpdateWithChangeSet(complete.Validators[1:], complete.ThresholdPublicKey, complete.QuorumHash))
	require.True(t, local.HasPublicKeys, "availability must include unchanged members")
	require.NoError(t, local.ValidateBasic())
	require.Equal(t, complete.Hash(), local.Hash())
	require.Equal(t, complete.Proposer().ProTxHash, local.Proposer().ProTxHash)
	missing := complete.Validators[0].Copy()
	missing.PubKey = nil
	require.NoError(t, local.UpdateWithChangeSet([]*Validator{missing}, complete.ThresholdPublicKey, complete.QuorumHash))
	require.True(t, local.HasPublicKeys, "an omitted share must preserve local availability")
	require.Nil(t, missing.PubKey, "the caller's update must remain untouched")

	other, _ := RandValidatorSet(3)
	for _, tc := range []struct {
		name         string
		thresholdKey crypto.PubKey
		quorumHash   crypto.QuorumHash
	}{
		{"changed quorum hash", complete.ThresholdPublicKey, other.QuorumHash},
		{"changed threshold key", other.ThresholdPublicKey, complete.QuorumHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := local.Copy()
			require.NoError(t, changed.UpdateWithChangeSet([]*Validator{missing}, tc.thresholdKey, tc.quorumHash))
			require.False(t, changed.HasPublicKeys)
			require.Nil(t, changed.Validators[0].PubKey)
		})
	}

	newQuorumHash := other.QuorumHash
	require.NoError(t, local.UpdateWithChangeSet([]*Validator{missing}, complete.ThresholdPublicKey, newQuorumHash))
	missing.VotingPower = 0
	require.NoError(t, local.UpdateWithChangeSet([]*Validator{missing}, complete.ThresholdPublicKey, newQuorumHash))
	require.True(t, local.HasPublicKeys, "removing the last keyless member restores availability")
}

func TestValidatorSetEmptyChangeSetIsNoOp(t *testing.T) {
	legacy, _ := RandValidatorSet(3)
	legacy.HasPublicKeys = false
	before := legacy.Copy()

	require.NoError(t, legacy.UpdateWithChangeSet(nil, nil, nil))
	require.Equal(t, before, legacy)
}

func TestValidatorSetFromProtoRecomputesPublicKeyAvailability(t *testing.T) {
	for _, completeKeys := range []bool{true, false} {
		complete, _ := RandValidatorSet(3)
		local := complete.Copy()
		if !completeKeys {
			local.Validators[0].PubKey = nil
		}
		local.HasPublicKeys = false
		wire, err := local.ToProto()
		require.NoError(t, err)
		restored, err := ValidatorSetFromProto(wire)
		require.NoError(t, err)
		require.Equal(t, completeKeys, restored.HasPublicKeys)
		require.Equal(t, complete.Hash(), restored.Hash())
	}
}

func TestValidatorSetFromProtoIgnoresWireKeyFlag(t *testing.T) {
	complete, _ := RandValidatorSet(3)

	missing := complete.Copy()
	missing.Validators[0].PubKey = nil
	wire, err := missing.ToProto()
	require.NoError(t, err)
	wire.HasPublicKeys = true
	restored, err := ValidatorSetFromProto(wire)
	require.NoError(t, err)
	require.False(t, restored.HasPublicKeys, "a missing share is not hidden by the wire flag")

	other, _ := RandValidatorSet(3)
	mismatched := complete.Copy()
	mismatched.Validators[0].PubKey = other.Validators[0].PubKey
	wire, err = mismatched.ToProto()
	require.NoError(t, err)
	wire.HasPublicKeys = false
	_, err = ValidatorSetFromProto(wire)
	require.Error(t, err, "complete shares that do not match the threshold key are rejected")
}
