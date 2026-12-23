package state

import (
	"testing"

	"github.com/dashpay/dashd-go/btcjson"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/internal/test/factory"
	"github.com/dashpay/tenderdash/types"
)

func TestSameQuorumPublicKeyRefresh(t *testing.T) {
	for _, source := range []string{InitChainSource, PrepareProposalSource, ProcessProposalSource} {
		t.Run(source, func(t *testing.T) {
			complete, _ := factory.MockValidatorSet()
			params := *types.DefaultConsensusParams()
			params.Validator.VotingPowerThreshold = &complete.VotingPowerThreshold
			old := complete.Copy()
			old.QuorumHash = crypto.Checksum([]byte("previous quorum"))
			update := complete.ABCIEquivalentValidatorUpdates()
			for i := range update.ValidatorUpdates {
				update.ValidatorUpdates[i].PubKey = nil
			}
			base := State{InitialHeight: 1, LastBlockHeight: 524, Validators: old, ConsensusParams: params}
			first, err := NewCurrentRoundState(complete.Validators[0].ProTxHash,
				RoundParams{ValidatorSetUpdate: update, Source: source}, base)
			require.NoError(t, err)
			require.False(t, first.NextValidators.HasPublicKeys)
			require.NoError(t, first.UpdateState(&base))
			for _, refresh := range []bool{false, true} {
				if refresh {
					update = complete.ABCIEquivalentValidatorUpdates()
				}
				next, err := NewCurrentRoundState(complete.Validators[0].ProTxHash,
					RoundParams{ValidatorSetUpdate: update, Source: source}, base)
				require.NoError(t, err)
				require.Equal(t, refresh, next.NextValidators.HasPublicKeys)
				require.Equal(t, complete.Hash(), next.NextValidators.Hash())
				require.NoError(t, next.UpdateState(&base))
				require.Equal(t, refresh, base.Validators.HasPublicKeys)
			}
		})
	}
}

func TestSameQuorumPublicKeyRefreshAcrossBlocks(t *testing.T) {
	complete, _ := factory.MockValidatorSet()
	keyless := complete.Copy()
	for _, val := range keyless.Validators {
		val.PubKey = nil
	}
	keyless.HasPublicKeys = false
	params := *types.DefaultConsensusParams()
	params.Validator.VotingPowerThreshold = &complete.VotingPowerThreshold
	state := State{InitialHeight: 1, LastBlockHeight: 524, Validators: keyless, ConsensusParams: params}
	proTxHash := complete.Validators[0].ProTxHash

	fullUpdate := complete.ABCIEquivalentValidatorUpdates()
	firstUpdate, remainingUpdate := *fullUpdate, *fullUpdate
	firstUpdate.ValidatorUpdates = fullUpdate.ValidatorUpdates[:1]
	remainingUpdate.ValidatorUpdates = fullUpdate.ValidatorUpdates[1:]

	firstResponse := &abci.ResponseProcessProposal{ValidatorSetUpdate: &firstUpdate}
	first, err := NewCurrentRoundState(proTxHash, RoundParamsFromProcessProposal(firstResponse, nil, 0), state)
	require.NoError(t, err)
	require.False(t, first.NextValidators.HasPublicKeys)
	require.NoError(t, first.UpdateState(&state))
	state.LastBlockHeight = first.GetHeight()
	require.False(t, state.Validators.HasPublicKeys)
	require.Equal(t, complete.Validators[0].PubKey, state.Validators.Validators[0].PubKey)
	require.Nil(t, state.Validators.Validators[1].PubKey)

	secondResponse := &abci.ResponseProcessProposal{ValidatorSetUpdate: &remainingUpdate}
	second, err := NewCurrentRoundState(proTxHash, RoundParamsFromProcessProposal(secondResponse, nil, 0), state)
	require.NoError(t, err)
	require.True(t, second.NextValidators.HasPublicKeys, "the committed share and remaining shares make the quorum ready")
	require.Equal(t, complete.ThresholdPublicKey, second.NextValidators.ThresholdPublicKey)
	require.NoError(t, second.UpdateState(&state))
	require.True(t, state.Validators.HasPublicKeys)
}

func TestSameQuorumPublicKeyRefreshValidatesShares(t *testing.T) {
	complete, _ := factory.MockValidatorSet()
	invalid := complete.Copy()
	invalid.Validators[0].PubKey = bls12381.GenPrivKey().PubKey()
	for _, name := range []string{"initially keyless", "omitted share on a keyed set"} {
		t.Run(name, func(t *testing.T) {
			local := complete.Copy()
			update := invalid.ABCIEquivalentValidatorUpdates()
			if name == "initially keyless" {
				for _, val := range local.Validators {
					val.PubKey = nil
				}
				local.HasPublicKeys = false
			} else {
				update.ValidatorUpdates[1].PubKey = nil
			}
			before := local.Copy()
			_, err := valsetUpdate(update, local, types.ValidatorParams{
				PubKeyTypes: []string{types.ABCIPubKeyTypeBLS12381}, VotingPowerThreshold: &complete.VotingPowerThreshold,
			})
			require.ErrorContains(t, err, "incorrect recovered threshold public key")
			require.Equal(t, before.HasPublicKeys, local.HasPublicKeys)
			require.Equal(t, before.Validators, local.Validators)
		})
	}
}

func TestSameQuorumUpdateRejectsNewMemberWithoutPublicKey(t *testing.T) {
	ready, _ := types.RandValidatorSet(99)
	ready.QuorumType = btcjson.LLMQType_100_67
	require.True(t, ready.HasPublicKeys)
	require.NoError(t, ready.ValidateBasic())
	before := ready.Copy()

	newMember := crypto.RandProTxHash()
	require.False(t, ready.HasProTxHash(newMember))
	update := ready.ABCIEquivalentValidatorUpdates()
	update.ValidatorUpdates = []abci.ValidatorUpdate{
		types.TM2PB.NewValidatorUpdate(nil, types.DefaultDashVotingPower, newMember, ""),
	}
	base := State{
		InitialHeight: 1, LastBlockHeight: 524, Validators: ready, ConsensusParams: *types.DefaultConsensusParams(),
	}
	_, err := NewCurrentRoundState(ready.Validators[0].ProTxHash,
		RoundParams{ValidatorSetUpdate: update, Source: ProcessProposalSource}, base)
	require.ErrorContains(t, err, "public key")
	require.Equal(t, before, ready)
}

func TestSameQuorumPublicKeyRefreshWithoutMemberChanges(t *testing.T) {
	legacy, _ := factory.MockValidatorSet()
	legacy.Validators[0].PubKey = bls12381.GenPrivKey().PubKey()
	legacy.HasPublicKeys = false
	params := types.ValidatorParams{VotingPowerThreshold: &legacy.VotingPowerThreshold}

	next, err := valsetUpdate(nil, legacy, params)
	require.NoError(t, err)
	require.False(t, next.HasPublicKeys)
	require.Equal(t, legacy.Validators[0].PubKey, next.Validators[0].PubKey)
}
