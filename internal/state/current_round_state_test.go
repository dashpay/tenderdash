package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	cryptoenc "github.com/dashpay/tenderdash/crypto/encoding"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	dbm "github.com/dashpay/tenderdash/libs/db"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

func TestCanReuseProcessProposal(t *testing.T) {
	header := types.Header{Height: 7, AppHash: []byte{1}, ResultsHash: []byte{2}}
	id := factory.MakeBlockID()
	processed := CurrentRoundState{
		Base:        State{LastBlockHeight: 6},
		Params:      RoundParams{Source: ProcessProposalSource},
		Round:       3,
		AppHash:     header.AppHash,
		ResultsHash: header.ResultsHash,
	}
	require.True(t, processed.CanReuseProcessProposal(header, 3, id, id.Equals))

	for _, tc := range []struct {
		name   string
		change func(*CurrentRoundState)
	}{
		{"prepared only", func(s *CurrentRoundState) { s.Params.Source = PrepareProposalSource }},
		{"witnesses omitted", func(s *CurrentRoundState) { s.WitnessesOmitted = true }},
		{"different height", func(s *CurrentRoundState) { s.Base.LastBlockHeight++ }},
		{"different round", func(s *CurrentRoundState) { s.Round++ }},
		{"different app hash", func(s *CurrentRoundState) { s.AppHash = nil }},
		{"different results hash", func(s *CurrentRoundState) { s.ResultsHash = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := processed
			tc.change(&other)
			assert.False(t, other.CanReuseProcessProposal(header, 3, id, func(types.BlockID) bool {
				t.Fatal("consensus should not need to hash the block")
				return true
			}))
		})
	}

	other := id.Copy()
	other.PartSetHeader.Total++
	assert.False(t, processed.CanReuseProcessProposal(header, 3, other, id.Equals))
	other = id.Copy()
	other.StateID[0] ^= 1
	assert.False(t, processed.CanReuseProcessProposal(header, 3, other, id.Equals))
}

// TestValsetUpdateOverlaysVotingPowerThreshold guards against a stale voting
// power threshold leaking into the live commit gate.
//
// valsetUpdate has three branches after currentVals.Copy() (which now preserves
// VotingPowerThreshold). Only the same-quorum-with-updates branch used to skip
// overlaying the new params.VotingPowerThreshold, so the returned set kept the
// previous height's threshold while NextConsensusParams recorded the new one —
// QuorumVotingThresholdPower() then gated commits on a stale value for one height.
//
// Each sub-case feeds a new threshold (150) over an old one (200) and asserts the
// returned set reflects the new threshold, both as the raw field and through the
// live gate QuorumVotingThresholdPower().
func TestValsetUpdateOverlaysVotingPowerThreshold(t *testing.T) {
	const (
		oldThreshold uint64 = 200 // 2 validators * DefaultDashVotingPower; total power == 200
		newThreshold uint64 = 150 // 0 < newThreshold <= totalPower, and != oldThreshold
	)

	newParams := func() types.ValidatorParams {
		th := newThreshold
		return types.ValidatorParams{
			PubKeyTypes:          []string{types.ABCIPubKeyTypeBLS12381},
			VotingPowerThreshold: &th,
		}
	}

	t.Run("same quorum with updates (branch 1, regression)", func(t *testing.T) {
		baseSet, _ := factory.MockValidatorSet()
		baseSet.VotingPowerThreshold = oldThreshold

		// Same quorum hash + non-empty validator updates forces branch 1.
		vsu := baseSet.ABCIEquivalentValidatorUpdates()

		got, err := valsetUpdate(vsu, baseSet, newParams())
		require.NoError(t, err)

		assert.Equal(t, newThreshold, got.VotingPowerThreshold,
			"branch 1 must overlay the new params threshold, not keep the copied old one")
		assert.Equal(t, int64(newThreshold), got.QuorumVotingThresholdPower(),
			"live commit gate must use the new threshold")
	})

	// The remaining sub-cases document that the other two branches already honored
	// the new threshold; they pin that behavior so the asymmetry cannot reappear.

	t.Run("no validator updates (else branch)", func(t *testing.T) {
		baseSet, _ := factory.MockValidatorSet()
		baseSet.VotingPowerThreshold = oldThreshold

		// Empty validator updates take the else branch.
		vsu := &abci.ValidatorSetUpdate{
			ThresholdPublicKey: baseSet.ABCIEquivalentValidatorUpdates().ThresholdPublicKey,
			QuorumHash:         baseSet.QuorumHash,
		}

		got, err := valsetUpdate(vsu, baseSet, newParams())
		require.NoError(t, err)

		assert.Equal(t, newThreshold, got.VotingPowerThreshold)
		assert.Equal(t, int64(newThreshold), got.QuorumVotingThresholdPower())
	})

	t.Run("new quorum with updates (branch 2)", func(t *testing.T) {
		baseSet, _ := factory.MockValidatorSet()
		baseSet.VotingPowerThreshold = oldThreshold

		vsu := baseSet.ABCIEquivalentValidatorUpdates()
		// A different quorum hash forces branch 2 (NewValidatorSetCheckPublicKeys).
		vsu.QuorumHash = crypto.QuorumHash(tmbytes.MustHexDecode(
			"AABBCCDDEEFF00112233445566778899AABBCCDDEEFF00112233445566778899"))

		got, err := valsetUpdate(vsu, baseSet, newParams())
		require.NoError(t, err)

		assert.Equal(t, newThreshold, got.VotingPowerThreshold)
		assert.Equal(t, int64(newThreshold), got.QuorumVotingThresholdPower())
	})
}

func TestEvidenceModeConsensusUpdates(t *testing.T) {
	for _, source := range []string{InitChainSource, PrepareProposalSource, ProcessProposalSource} {
		t.Run(source, func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				before, after int64
			}{
				{"enable", 0, 1000}, {"disable", 1000, 0},
				{"stay disabled", 0, 0}, {"resize enabled", 1000, 2000},
			} {
				t.Run(tc.name, func(t *testing.T) {
					params := *types.DefaultConsensusParams()
					params.Evidence.MaxBytes = tc.before
					updates := params.ToProto()
					updates.Evidence.MaxBytes = tc.after
					vals, _ := factory.MockValidatorSet()
					base := State{InitialHeight: 1, ConsensusParams: params, Validators: vals}
					candidate, err := NewCurrentRoundState(
						nil,
						RoundParams{
							Source: source,
							ConsensusParamUpdates: &tmproto.ConsensusParams{
								Evidence: updates.Evidence,
							},
						},
						base,
					)
					require.NoError(t, err)
					require.Equal(t, tc.after, candidate.NextConsensusParams.Evidence.MaxBytes)
					if source == InitChainSource {
						// The InitChain update applies to the first block.
						require.Equal(t, candidate.GetHeight(), candidate.LastHeightConsensusParamsChanged)
					} else {
						require.Equal(t, candidate.GetHeight()+1, candidate.LastHeightConsensusParamsChanged)
					}

					require.Equal(t, tc.before, base.ConsensusParams.Evidence.MaxBytes)
				})
			}
		})
	}
}

// An update never lowers the consensus version; a present version group with 0
// counts as lowering it.
func TestConsensusVersionNeverDecreases(t *testing.T) {
	for _, source := range []string{PrepareProposalSource, ProcessProposalSource} {
		for _, tc := range []struct {
			name    string
			current int32
			update  *tmproto.VersionParams
			valid   bool
		}{
			{"omitted group", 2, nil, true},
			{"present group with 0", 1, &tmproto.VersionParams{}, false},
			{"2 to 1", 2, &tmproto.VersionParams{ConsensusVersion: 1}, false},
			{"3 to 2", 3, &tmproto.VersionParams{ConsensusVersion: 2}, false},
			{"2 to 2", 2, &tmproto.VersionParams{ConsensusVersion: 2}, true},
			{"1 to 2", 1, &tmproto.VersionParams{ConsensusVersion: 2}, true},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				params := *types.DefaultConsensusParams()
				params.Version.ConsensusVersion = tc.current
				if params.Version.FullCommitmentEnabled() {
					var zero uint64
					params.Validator.VotingPowerThreshold = &zero
				}
				vals, _ := factory.MockValidatorSet()
				base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals}
				candidate, err := NewCurrentRoundState(nil, RoundParams{
					Source: source,
					ConsensusParamUpdates: &tmproto.ConsensusParams{
						Version: tc.update,
						Abci:    &tmproto.ABCIParams{RecheckTx: true},
					},
				}, base)
				if !tc.valid {
					assert.ErrorContains(t, err, "consensus version must not decrease")
					return
				}
				require.NoError(t, err)
				assert.LessOrEqual(t, tc.current, candidate.NextConsensusParams.Version.ConsensusVersion)
			})
		}
	}
}

// With unchanged members, the threshold of the next validator set follows the
// merged parameters: activating consensus version 3 and any non-nil InitChain
// consensus_params (including an explicit empty object) resulting in version 3
// (including from a version 3 genesis) must set the voting power threshold
// explicitly (0 for quorum default, positive for an override) and cannot
// inherit when the validator group or field is omitted. A nil InitChain update
// retains the genesis threshold. Subsequent version 3 partial or empty block
// updates preserve the effective threshold when the group or field is omitted,
// 0 resets the live threshold to the quorum default, and a positive value
// replaces it. Below 3 a present validator group without a threshold clears the
// parameter as before.
func TestVotingPowerThresholdUpdateWithUnchangedMembers(t *testing.T) {
	const override, replacement uint64 = 450, 500
	ptr := func(v uint64) *uint64 { return &v }
	threshold := func(v uint64) *tmproto.ValidatorParams_VotingPowerThreshold {
		return &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: v}
	}
	keys := []string{types.ABCIPubKeyTypeBLS12381}
	activate := func(validator *tmproto.ValidatorParams) *tmproto.ConsensusParams {
		update := completeVersion3Update(*types.DefaultConsensusParams())
		update.Validator = validator
		return update
	}
	vals, _ := types.RandValidatorSet(5)
	quorumDefault := vals.QuorumTypeThresholdVotingPower()
	require.NotEqual(t, int64(override), quorumDefault)

	for _, tc := range []struct {
		name             string
		version          int32
		paramsThreshold  *uint64
		update           *tmproto.ConsensusParams
		wantParams       *uint64
		wantVals         uint64
		wantErr          string
		wantInitChainErr string
	}{
		{"below 3, empty update keeps override", 2, ptr(override),
			&tmproto.ConsensusParams{}, ptr(override), override, "", ""},
		{"below 3, absent clears the parameter", 2, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, nil, override, "", ""},
		{"below 3, positive replaces", 2, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(replacement)}},
			ptr(replacement), replacement, "", ""},
		{"activating, absent threshold cannot inherit", 2, ptr(override),
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys}),
			nil, 0, "missing: validator.voting_power_threshold", ""},
		{"activating, missing validator group cannot inherit", 2, ptr(override),
			activate(nil),
			nil, 0, "missing: validator", ""},
		{"activating, unset parameter and missing validator group rejected", 2, nil,
			activate(nil),
			nil, 0, "missing: validator", ""},
		{"activating, positive keeps", 2, ptr(override),
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(override)}),
			ptr(override), override, "", ""},
		{"activating, 0 clears", 2, ptr(override),
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}),
			ptr(0), 0, "", ""},
		{"activating, 0 resets stale override when pre-v3 param was nil", 2, nil,
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}),
			ptr(0), 0, "", ""},
		{"activating, positive sets override", 2, ptr(override),
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(replacement)}),
			ptr(replacement), replacement, "", ""},
		{"from 3, nil update keeps override", 3, ptr(override),
			nil, ptr(override), override, "", ""},
		{"from 3, nil update keeps 0", 3, ptr(0),
			nil, ptr(0), 0, "", ""},
		{"from 3, empty update keeps override on block updates", 3, ptr(override),
			&tmproto.ConsensusParams{},
			ptr(override), override, "", "validator.threshold"},
		{"from 3, empty update keeps 0 on block updates", 3, ptr(0),
			&tmproto.ConsensusParams{},
			ptr(0), 0, "", "validator.threshold"},
		{"from 3, absent keeps override on block updates", 3, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}},
			ptr(override), override, "", "validator.threshold"},
		{"from 3, absent keeps 0 on block updates", 3, ptr(0),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}},
			ptr(0), 0, "", "validator.threshold"},
		{"from 3, 0 clears", 3, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}},
			ptr(0), 0, "", ""},
		{"from 3, positive replaces", 3, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(replacement)}},
			ptr(replacement), replacement, "", ""},
		{"from 3, no validator group keeps override on block updates", 3, ptr(override),
			&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{RecheckTx: true}},
			ptr(override), override, "", "validator.threshold"},
		{"from 3, no validator group keeps 0 on block updates", 3, ptr(0),
			&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{RecheckTx: true}},
			ptr(0), 0, "", "validator.threshold"},
	} {
		for _, source := range []string{InitChainSource, PrepareProposalSource, ProcessProposalSource} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				params := *types.DefaultConsensusParams()
				params.Version.ConsensusVersion = tc.version
				params.Validator.VotingPowerThreshold = tc.paramsThreshold
				if params.Version.SegregatedWitnessEnabled() {
					params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
				}
				base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals.Copy()}
				if source == InitChainSource {
					base.LastBlockHeight = 0
				}
				base.Validators.VotingPowerThreshold = override

				candidate, err := NewCurrentRoundState(nil, RoundParams{
					Source:                source,
					ConsensusParamUpdates: tc.update,
				}, base)
				wantErr := tc.wantErr
				if source == InitChainSource && tc.wantInitChainErr != "" {
					wantErr = tc.wantInitChainErr
				}
				if wantErr != "" {
					assert.ErrorContains(t, err, wantErr)
					return
				}
				require.NoError(t, err)

				if tc.update == nil || tc.update.Equal(&tmproto.ConsensusParams{}) {
					assert.Equal(t, base.LastHeightConsensusParamsChanged, candidate.LastHeightConsensusParamsChanged)
				}
				assert.Equal(t, tc.wantParams, candidate.NextConsensusParams.Validator.VotingPowerThreshold)
				assert.Equal(t, tc.wantVals, candidate.NextValidators.VotingPowerThreshold)
				wantGate := int64(tc.wantVals)
				if tc.wantVals == 0 {
					wantGate = quorumDefault
				}
				assert.Equal(t, wantGate, candidate.NextValidators.QuorumVotingThresholdPower())
				assert.Equal(t, override, base.Validators.VotingPowerThreshold, "the base validator set is not modified")
			})
		}
	}
}

// From consensus version 3 a block's update merges each proposer liveness
// duration on its own and is rejected when it sets either to 0; below 3 it sets
// the pair from the update alone and a 0 means the derived value.
func TestProposerLivenessPairUpdate(t *testing.T) {
	dur := func(d time.Duration) *time.Duration { return &d }
	const heartbeat, silence = 2 * time.Second, 10 * time.Second

	for _, tc := range []struct {
		name                       string
		version                    int32
		update                     *tmproto.TimeoutParams
		wantHeartbeat, wantSilence time.Duration
		valid                      bool
	}{
		{"from 3, heartbeat only keeps silence", 3,
			&tmproto.TimeoutParams{ProposerHeartbeat: dur(time.Second)}, time.Second, silence, true},
		{"from 3, silence only keeps heartbeat", 3,
			&tmproto.TimeoutParams{ProposerSilence: dur(20 * time.Second)}, heartbeat, 20 * time.Second, true},
		{"from 3, present 0 heartbeat", 3, &tmproto.TimeoutParams{ProposerHeartbeat: dur(0)}, 0, 0, false},
		{"from 3, present 0 silence", 3, &tmproto.TimeoutParams{ProposerSilence: dur(0)}, 0, 0, false},
		{"below 3, heartbeat only clears silence", 2,
			&tmproto.TimeoutParams{ProposerHeartbeat: dur(time.Second)}, time.Second, 0, true},
		{"below 3, present 0 derives the pair", 2,
			&tmproto.TimeoutParams{ProposerSilence: dur(0)}, 0, 0, true},
	} {
		for _, source := range []string{PrepareProposalSource, ProcessProposalSource} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				params := *types.DefaultConsensusParams()
				params.Version.ConsensusVersion = tc.version
				if params.Version.FullCommitmentEnabled() {
					var zero uint64
					params.Validator.VotingPowerThreshold = &zero
				}
				params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = heartbeat, silence
				vals, _ := factory.MockValidatorSet()
				base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals}

				candidate, err := NewCurrentRoundState(nil, RoundParams{
					Source:                source,
					ConsensusParamUpdates: &tmproto.ConsensusParams{Timeout: tc.update},
				}, base)
				if !tc.valid {
					assert.ErrorContains(t, err, "must be greater than 0")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantHeartbeat, candidate.NextConsensusParams.Timeout.ProposerHeartbeat)
				assert.Equal(t, tc.wantSilence, candidate.NextConsensusParams.Timeout.ProposerSilence)
			})
		}
	}
}

// The record stored for the initial height holds the parameters the first block
// runs under, those the InitChain update amends, also after the first block
// updates the parameters itself.
func TestInitChainParamsAreStoredForTheInitialHeight(t *testing.T) {
	ctx := t.Context()
	genDoc, _ := factory.RandGenesisDoc(1, types.DefaultConsensusParams())
	genesis, err := MakeGenesisState(genDoc)
	require.NoError(t, err)
	initial := genesis.InitialHeight

	initChain := *genesis.ConsensusParams.ToProto().Block
	initChain.MaxBytes = genesis.ConsensusParams.Block.MaxBytes - 1000
	rp := RoundParams{
		Source:                InitChainSource,
		ConsensusParamUpdates: &tmproto.ConsensusParams{Block: &initChain},
	}
	candidate, err := genesis.NewStateChangeset(ctx, rp)
	require.NoError(t, err)
	state := genesis.Copy()
	require.NoError(t, candidate.UpdateState(&state))
	wantInitial := state.ConsensusParams
	require.Equal(t, initChain.MaxBytes, wantInitial.Block.MaxBytes)

	store := NewStore(dbm.NewMemDB())
	require.NoError(t, store.Save(state))
	got, err := store.LoadConsensusParams(initial)
	require.NoError(t, err, "the first block's parameters must be loadable before it commits")
	require.Equal(t, wantInitial, got)

	// The first block changes the parameters again; they apply from the next height.
	second := state.Copy()
	second.LastBlockHeight = initial
	second.ConsensusParams.Block.MaxBytes = wantInitial.Block.MaxBytes - 1000
	second.LastHeightConsensusParamsChanged = initial + 1
	require.NoError(t, store.Save(second))

	got, err = store.LoadConsensusParams(initial)
	require.NoError(t, err)
	require.Equal(t, wantInitial, got, "the first block ran under the InitChain parameters, not its own update")
	got, err = store.LoadConsensusParams(initial + 1)
	require.NoError(t, err)
	require.Equal(t, second.ConsensusParams, got)
}

// completeVersion3Update returns params raised to consensus version 3 as an
// update that names every group, duration, witness limit and an explicit zero
// voting threshold.
func completeVersion3Update(params types.ConsensusParams) *tmproto.ConsensusParams {
	zero := uint64(0)
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	params.Validator.VotingPowerThreshold = &zero
	params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = time.Second, 5*time.Second
	params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
	update := params.ToProto()
	return &update
}

// The update that raises the consensus version to 3 names every group, duration
// and validator.voting_power_threshold (0 quorum default or positive override)
// itself, in proposals and in the InitChain response alike: the legacy params
// it is merged into cannot fill a gap. Once at version 3, partial block updates
// may omit validator.voting_power_threshold and zero witness limits, while any
// non-nil InitChain update at version 3 must still set validator.threshold
// explicitly and leave both effective block witness limits positive.
func TestConsensusVersion3ActivationRequiresCompleteUpdate(t *testing.T) {
	const incomplete = "must name every parameter group, duration and validator.voting_power_threshold"
	ptr := func(v uint64) *uint64 { return &v }
	for _, source := range []string{InitChainSource, PrepareProposalSource, ProcessProposalSource} {
		for _, tc := range []struct {
			name             string
			current          int32
			prevThreshold    *uint64
			mutate           func(*tmproto.ConsensusParams)
			wantErr          string
			wantInitChainErr string
		}{
			{"complete from 2 with explicit 0 threshold", 2, nil, func(*tmproto.ConsensusParams) {}, "", ""},
			{"complete from 0 with explicit 0 threshold", 0, nil, func(*tmproto.ConsensusParams) {}, "", ""},
			{"complete from 2 with explicit positive threshold", 2, nil, func(u *tmproto.ConsensusParams) {
				u.Validator.XVotingPowerThreshold = &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 200}
			}, "", ""},
			{"missing group", 2, nil, func(u *tmproto.ConsensusParams) { u.Synchrony = nil }, "missing: synchrony", ""},
			{"missing duration", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.ProposerSilence = nil },
				"missing: timeout.proposer_silence", ""},
			{"zero liveness duration", 2, nil, func(u *tmproto.ConsensusParams) {
				zero := time.Duration(0)
				u.Timeout.ProposerHeartbeat = &zero
			}, "missing: timeout.proposer_heartbeat", ""},
			{"no witness limits", 2, nil, func(u *tmproto.ConsensusParams) {
				u.Block.MaxWitnessBytes, u.Block.WitnessRetention = 0, 0
			}, "missing: block.max_witness_bytes, block.witness_retention", ""},
			{"missing threshold", 2, nil, func(u *tmproto.ConsensusParams) { u.Validator.XVotingPowerThreshold = nil },
				"missing: validator.voting_power_threshold", ""},
			{"missing threshold with positive previous", 2, ptr(200), func(u *tmproto.ConsensusParams) {
				u.Validator.XVotingPowerThreshold = nil
			}, "missing: validator.voting_power_threshold", ""},
			// At 3 a block group replaces all four fields: zero limits forbid witnesses
			// on post-init block updates, while InitChain requires explicit threshold
			// and positive effective witness limits.
			{"partial update at 3", 3, ptr(0), func(u *tmproto.ConsensusParams) {
				*u = tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1}}
			}, "", "validator.threshold"},
			{"partial validator update at 3 without threshold", 3, ptr(200), func(u *tmproto.ConsensusParams) {
				*u = tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: u.Validator.PubKeyTypes}}
			}, "", "validator.threshold"},
			{"partial update at 3 with explicit threshold", 3, ptr(200), func(u *tmproto.ConsensusParams) {
				*u = tmproto.ConsensusParams{
					Block: &tmproto.BlockParams{
						MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 2 << 20, WitnessRetention: 200,
					},
					Validator: &tmproto.ValidatorParams{
						PubKeyTypes:           u.Validator.PubKeyTypes,
						XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 0},
					},
				}
			}, "", ""},
			{"partial update at 3 with explicit threshold and zero witness limits", 3, ptr(200), func(u *tmproto.ConsensusParams) {
				*u = tmproto.ConsensusParams{
					Block: &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1},
					Validator: &tmproto.ValidatorParams{
						PubKeyTypes:           u.Validator.PubKeyTypes,
						XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 0},
					},
				}
			}, "", "must set block witness limits above 0"},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				params := *types.DefaultConsensusParams()
				params.Version.ConsensusVersion = tc.current
				params.Validator.VotingPowerThreshold = tc.prevThreshold
				if tc.current >= int32(tmproto.VersionParams_CONSENSUS_VERSION_3) {
					params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = time.Second, 5*time.Second
				}
				if params.Version.SegregatedWitnessEnabled() {
					params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
				}
				vals, _ := factory.MockValidatorSet()
				base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals}
				if source == InitChainSource {
					base.LastBlockHeight = 0
				}
				update := completeVersion3Update(params)
				tc.mutate(update)

				candidate, err := NewCurrentRoundState(nil, RoundParams{
					Source:                source,
					ConsensusParamUpdates: update,
				}, base)
				if source == InitChainSource && tc.wantInitChainErr != "" {
					assert.ErrorContains(t, err, tc.wantInitChainErr)
					return
				}
				if tc.wantErr != "" {
					require.ErrorContains(t, err, incomplete)
					assert.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				want := params.UpdateConsensusParams(update)
				assert.Equal(t, want, candidate.NextConsensusParams)
				assert.EqualValues(t, 3, candidate.NextConsensusParams.Version.ConsensusVersion)
			})
		}
	}
}

type stubProposerBlockStore struct{ meta *types.BlockMeta }

func (s stubProposerBlockStore) LoadBlockMeta(int64) *types.BlockMeta { return s.meta }
func (s stubProposerBlockStore) Base() int64                          { return 1 }

func newPersistedStateFixture(t *testing.T, height int64, baseVals *types.ValidatorSet) (dbm.DB, Store, State, State) {
	t.Helper()

	threshold := baseVals.VotingPowerThreshold
	params := *types.DefaultConsensusParams()
	params.Validator.VotingPowerThreshold = &threshold

	stateDB := dbm.NewMemDB()
	stateStore := NewStore(stateDB)
	genesis := State{
		InitialHeight:                    1,
		Validators:                       baseVals.Copy(),
		LastValidators:                   types.NewEmptyValidatorSet(),
		LastHeightValidatorsChanged:      1,
		ConsensusParams:                  params,
		LastHeightConsensusParamsChanged: 1,
	}
	require.NoError(t, stateStore.Save(genesis))

	base := genesis.Copy()
	base.LastBlockHeight, base.LastValidators = height-1, baseVals.Copy()
	return stateDB, stateStore, genesis, base
}

func newStubProposerBlockStore(height int64, vals *types.ValidatorSet) stubProposerBlockStore {
	return stubProposerBlockStore{meta: &types.BlockMeta{Header: types.Header{
		Height:             height,
		ProposerProTxHash:  vals.Validators[0].ProTxHash,
		ValidatorsHash:     vals.Hash(),
		NextValidatorsHash: vals.Hash(),
	}}}
}

func TestPopulateValsetUpdatesPersistedState(t *testing.T) {
	const height, nextHeight int64 = 6, 7
	newHash := crypto.QuorumHash(crypto.Checksum([]byte("rotated-quorum-hash")))
	newKey := bls12381.GenPrivKey().PubKey()

	for _, tc := range []struct {
		name                  string
		changeHash, changeKey bool
	}{
		{name: "hash-only", changeHash: true},
		{name: "key-only", changeKey: true},
		{name: "unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseVals, _ := factory.MockValidatorSet()
			if tc.changeKey {
				for _, v := range baseVals.Validators {
					v.PubKey = nil
				}
				baseVals.HasPublicKeys = false
			}
			stateDB, stateStore, _, base := newPersistedStateFixture(t, height, baseVals)

			wantHash, wantKey := baseVals.QuorumHash, baseVals.ThresholdPublicKey
			if tc.changeHash {
				wantHash = newHash
			}
			if tc.changeKey {
				wantKey = newKey
			}
			update := &abci.ValidatorSetUpdate{QuorumHash: wantHash, ThresholdPublicKey: cryptoenc.MustPubKeyToProto(wantKey)}
			candidate, err := NewCurrentRoundState(baseVals.Validators[0].ProTxHash,
				RoundParams{ValidatorSetUpdate: update, Source: ProcessProposalSource}, base)
			require.NoError(t, err)

			wantChanged := tc.changeHash || tc.changeKey
			wantChangedAt := int64(1)
			if wantChanged {
				wantChangedAt = nextHeight
			}
			require.Equal(t, wantChangedAt, candidate.LastHeightValidatorsChanged)

			updated, err := base.Update(types.BlockID{}, &types.Header{Height: height}, &candidate)
			require.NoError(t, err)
			require.NoError(t, stateStore.Save(updated))

			valInfo, err := loadValidatorsInfo(stateDB, nextHeight)
			require.NoError(t, err)
			require.Equal(t, wantChangedAt, valInfo.LastHeightChanged)
			require.Equal(t, wantChanged, valInfo.ValidatorSet != nil)

			loaded, err := stateStore.LoadValidators(nextHeight, newStubProposerBlockStore(nextHeight, candidate.NextValidators))
			require.NoError(t, err)
			require.Equal(t, wantHash, loaded.QuorumHash)
			require.True(t, wantKey.Equals(loaded.ThresholdPublicKey))
			require.Equal(t, candidate.NextValidators.Hash(), loaded.Hash())
		})
	}
}

func TestPopulateValsetUpdatesThresholdOnlyPersistedState(t *testing.T) {
	const (
		height, nextHeight int64  = 6, 7
		newThreshold       uint64 = 150
	)

	makeParamUpdates := func(base types.ConsensusParams, threshold uint64) *tmproto.ConsensusParams {
		valParams := base.Validator
		valParams.VotingPowerThreshold = &threshold
		return &tmproto.ConsensusParams{Validator: valParams.ToProto()}
	}

	for _, tc := range []struct {
		name        string
		source      string
		changeValue bool
	}{
		{name: "process-proposal-changed", source: ProcessProposalSource, changeValue: true},
		{name: "prepare-proposal-changed", source: PrepareProposalSource, changeValue: true},
		{name: "repeated-threshold", source: ProcessProposalSource, changeValue: false},
		{name: "init-chain-preserved", source: InitChainSource, changeValue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseVals, _ := factory.MockValidatorSet()
			oldThreshold := baseVals.VotingPowerThreshold
			require.NotEqual(t, oldThreshold, newThreshold)

			stateDB, stateStore, genesis, base := newPersistedStateFixture(t, height, baseVals)
			wantThreshold := oldThreshold
			if tc.changeValue {
				wantThreshold = newThreshold
			}
			paramUpdates := makeParamUpdates(base.ConsensusParams, wantThreshold)

			var (
				rp  RoundParams
				err error
			)
			switch tc.source {
			case ProcessProposalSource:
				rp = RoundParamsFromProcessProposal(&abci.ResponseProcessProposal{
					ConsensusParamUpdates: paramUpdates,
				}, nil, 0)
			case PrepareProposalSource:
				rp, err = RoundParamsFromPrepareProposal(&abci.ResponsePrepareProposal{
					ConsensusParamUpdates: paramUpdates,
				}, 0)
				require.NoError(t, err)
			case InitChainSource:
				rp, err = RoundParamsFromInitChain(&abci.ResponseInitChain{
					ConsensusParams: paramUpdates,
				})
				require.NoError(t, err)
				var candidate CurrentRoundState
				candidate, err = NewCurrentRoundState(baseVals.Validators[0].ProTxHash, rp, genesis)
				require.NoError(t, err)
				require.Equal(t, wantThreshold, candidate.NextValidators.VotingPowerThreshold)
				require.Equal(t, genesis.LastHeightValidatorsChanged, candidate.LastHeightValidatorsChanged)
				return
			default:
				t.Fatalf("unexpected source %q", tc.source)
			}
			require.Nil(t, rp.ValidatorSetUpdate)

			// Persist the prior-height entry before committing height so historical lookup exercises both heights.
			require.NoError(t, stateStore.Save(base))

			candidate, err := NewCurrentRoundState(baseVals.Validators[0].ProTxHash, rp, base)
			require.NoError(t, err)
			require.Equal(t, wantThreshold, candidate.NextValidators.VotingPowerThreshold)

			wantChangedAt := int64(1)
			if tc.changeValue {
				wantChangedAt = nextHeight
			}
			require.Equal(t, wantChangedAt, candidate.LastHeightValidatorsChanged)

			updated, err := base.Update(types.BlockID{}, &types.Header{Height: height}, &candidate)
			require.NoError(t, err)
			require.NoError(t, stateStore.Save(updated))

			valInfo, err := loadValidatorsInfo(stateDB, nextHeight)
			require.NoError(t, err)
			require.Equal(t, wantChangedAt, valInfo.LastHeightChanged)
			require.Equal(t, tc.changeValue, valInfo.ValidatorSet != nil)

			loadedNext, err := stateStore.LoadValidators(nextHeight, newStubProposerBlockStore(nextHeight, candidate.NextValidators))
			require.NoError(t, err)
			require.Equal(t, wantThreshold, loadedNext.VotingPowerThreshold)
			require.Equal(t, int64(wantThreshold), loadedNext.QuorumVotingThresholdPower())

			loadedPrior, err := stateStore.LoadValidators(height, newStubProposerBlockStore(height, baseVals))
			require.NoError(t, err)
			require.Equal(t, oldThreshold, loadedPrior.VotingPowerThreshold)
			require.Equal(t, int64(oldThreshold), loadedPrior.QuorumVotingThresholdPower())
		})
	}
}

// Effective initial parameters at consensus version 3 or later must leave both
// block witness limits positive, whether from a native version-3 genesis or an
// InitChain upgrade from below 3. Ordinary post-init block updates may still
// disable witnesses by setting MaxWitnessBytes (and WitnessRetention) to 0.
func TestInitChainEffectiveWitnessLimits(t *testing.T) {
	const initialWitness = "must set block witness limits above 0"
	vals, _ := factory.MockValidatorSet()

	withThreshold := func(v uint64) *tmproto.ValidatorParams {
		return &tmproto.ValidatorParams{
			PubKeyTypes:           types.DefaultValidatorParams().PubKeyTypes,
			XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: v},
		}
	}
	baseParams := func(version int32, maxWitness, retention int64) types.ConsensusParams {
		params := *types.DefaultConsensusParams()
		params.Version.ConsensusVersion = version
		if params.Version.FullCommitmentEnabled() {
			var zero uint64
			params.Validator.VotingPowerThreshold = &zero
		}
		params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = time.Second, 5*time.Second
		params.Block.MaxWitnessBytes = maxWitness
		params.Block.WitnessRetention = retention
		return params
	}

	t.Run("InitChain", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			base          types.ConsensusParams
			update        *tmproto.ConsensusParams
			wantErr       string
			forbidErr     string
			wantWitness   int64
			wantRetention int64
		}{
			{
				name:          "native v3, nil update inherits genesis limits",
				base:          baseParams(3, 1<<20, 100),
				update:        nil,
				wantWitness:   1 << 20,
				wantRetention: 100,
			},
			{
				name:    "native v3, empty update is refused without explicit threshold",
				base:    baseParams(3, 1<<20, 100),
				update:  &tmproto.ConsensusParams{},
				wantErr: "validator.threshold",
			},
			{
				name: "native v3, absent block group with explicit threshold inherits genesis limits",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{
					Abci:      &tmproto.ABCIParams{RecheckTx: false},
					Validator: withThreshold(0),
				},
				wantWitness:   1 << 20,
				wantRetention: 100,
			},
			{
				name: "native v3, positive override replaces witness limits",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{
					Block: &tmproto.BlockParams{
						MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 2 << 20, WitnessRetention: 200,
					},
					Validator: withThreshold(0),
				},
				wantWitness:   2 << 20,
				wantRetention: 200,
			},
			{
				name: "native v3, block group omitting both limits is refused",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{
					Block: &tmproto.BlockParams{
						MaxBytes: 4 << 20, MaxGas: -1,
					},
					Validator: withThreshold(0),
				},
				wantErr: initialWitness + "; missing: block.max_witness_bytes, block.witness_retention",
			},
			{
				name: "native v3, block group zeroing max_witness_bytes is refused",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{
					Block: &tmproto.BlockParams{
						MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 0, WitnessRetention: 100,
					},
					Validator: withThreshold(0),
				},
				wantErr:   initialWitness + "; missing: block.max_witness_bytes",
				forbidErr: "block.witness_retention",
			},
			{
				name: "native v3, block group zeroing witness_retention is refused",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{
					Block: &tmproto.BlockParams{
						MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 1 << 20, WitnessRetention: 0,
					},
					Validator: withThreshold(0),
				},
				wantErr: "block.WitnessRetention",
			},
			{
				name:    "native v3, nil update cannot inherit zero limits",
				base:    baseParams(3, 0, 0),
				update:  nil,
				wantErr: initialWitness + "; missing: block.max_witness_bytes, block.witness_retention",
			},
			{
				name:      "native v3, nil update cannot inherit zero max_witness_bytes",
				base:      baseParams(3, 0, 100),
				update:    nil,
				wantErr:   initialWitness + "; missing: block.max_witness_bytes",
				forbidErr: "block.witness_retention",
			},
			{
				name: "native v3, non-block update cannot inherit zero max_witness_bytes",
				base: baseParams(3, 0, 100),
				update: &tmproto.ConsensusParams{
					Abci:      &tmproto.ABCIParams{RecheckTx: false},
					Validator: withThreshold(0),
				},
				wantErr:   initialWitness + "; missing: block.max_witness_bytes",
				forbidErr: "block.witness_retention",
			},
			{
				name:      "native v3, nil update cannot inherit zero witness_retention",
				base:      baseParams(3, 1<<20, 0),
				update:    nil,
				wantErr:   initialWitness + "; missing: block.witness_retention",
				forbidErr: "block.max_witness_bytes",
			},
			{
				name:          "upgraded v2 to v3, complete with positive limits",
				base:          baseParams(2, 0, 0),
				update:        completeVersion3Update(baseParams(2, 0, 0)),
				wantWitness:   1 << 20,
				wantRetention: 100,
			},
			{
				name: "upgraded v2 to v3, zero max_witness_bytes is refused",
				base: baseParams(2, 0, 0),
				update: func() *tmproto.ConsensusParams {
					u := completeVersion3Update(baseParams(2, 0, 0))
					u.Block.MaxWitnessBytes = 0
					return u
				}(),
				wantErr:   "missing: block.max_witness_bytes",
				forbidErr: "block.witness_retention",
			},
			{
				name: "upgraded v2 to v3, zero witness_retention is refused",
				base: baseParams(2, 0, 0),
				update: func() *tmproto.ConsensusParams {
					u := completeVersion3Update(baseParams(2, 0, 0))
					u.Block.WitnessRetention = 0
					return u
				}(),
				wantErr:   "missing: block.witness_retention",
				forbidErr: "block.max_witness_bytes",
			},
			{
				name:          "v2 stays v2 with zero witness limits",
				base:          baseParams(2, 0, 0),
				update:        &tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1}},
				wantWitness:   0,
				wantRetention: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := State{InitialHeight: 1, LastBlockHeight: 0, ConsensusParams: tc.base, Validators: vals}
				candidate, err := NewCurrentRoundState(nil, RoundParams{
					Source:                InitChainSource,
					ConsensusParamUpdates: tc.update,
				}, base)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					if tc.forbidErr != "" {
						assert.NotContains(t, err.Error(), tc.forbidErr)
					}
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantWitness, candidate.NextConsensusParams.Block.MaxWitnessBytes)
				assert.Equal(t, tc.wantRetention, candidate.NextConsensusParams.Block.WitnessRetention)
			})
		}
	})

	t.Run("ordinary post-init updates may disable witnesses", func(t *testing.T) {
		for _, source := range []string{PrepareProposalSource, ProcessProposalSource} {
			for _, tc := range []struct {
				name          string
				block         *tmproto.BlockParams
				wantWitness   int64
				wantRetention int64
			}{
				{
					name:          "zero both limits",
					block:         &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1},
					wantWitness:   0,
					wantRetention: 0,
				},
				{
					name:          "zero max_witness_bytes while keeping retention",
					block:         &tmproto.BlockParams{MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 0, WitnessRetention: 100},
					wantWitness:   0,
					wantRetention: 100,
				},
			} {
				t.Run(source+"/"+tc.name, func(t *testing.T) {
					base := State{
						InitialHeight:   1,
						LastBlockHeight: 10,
						ConsensusParams: baseParams(3, 1<<20, 100),
						Validators:      vals,
					}
					candidate, err := NewCurrentRoundState(nil, RoundParams{
						Source:                source,
						ConsensusParamUpdates: &tmproto.ConsensusParams{Block: tc.block},
					}, base)
					require.NoError(t, err)
					assert.Equal(t, tc.wantWitness, candidate.NextConsensusParams.Block.MaxWitnessBytes)
					assert.Equal(t, tc.wantRetention, candidate.NextConsensusParams.Block.WitnessRetention)
				})
			}
		}
	})
}
