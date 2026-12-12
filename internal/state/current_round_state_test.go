package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/internal/test/factory"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	dbm "github.com/dashpay/tenderdash/libs/db"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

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
// merged parameters: from consensus version 3 (the activating update included)
// an absent threshold keeps a positive override, 0 clears it and resets the live
// threshold to the quorum default, and a positive value replaces it. Below 3 a
// present validator group without a threshold clears the parameter as before.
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
		name            string
		version         int32
		paramsThreshold *uint64
		update          *tmproto.ConsensusParams
		wantParams      *uint64
		wantVals        uint64
	}{
		{"below 3, absent clears the parameter", 2, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, nil, override},
		{"below 3, positive replaces", 2, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(replacement)}},
			ptr(replacement), replacement},
		{"activating, absent keeps", 2, ptr(override),
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys}), ptr(override), override},
		{"activating, 0 clears", 2, ptr(override),
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}),
			ptr(0), 0},
		{"activating, unset parameter resets a stale override", 2, nil,
			activate(&tmproto.ValidatorParams{PubKeyTypes: keys}), nil, 0},
		{"from 3, absent keeps", 3, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, ptr(override), override},
		{"from 3, 0 clears", 3, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}},
			ptr(0), 0},
		{"from 3, positive replaces", 3, ptr(override),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(replacement)}},
			ptr(replacement), replacement},
		{"from 3, no validator group keeps", 3, ptr(override),
			&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{RecheckTx: true}}, ptr(override), override},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := *types.DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			params.Validator.VotingPowerThreshold = tc.paramsThreshold
			base := State{InitialHeight: 1, LastBlockHeight: 10, ConsensusParams: params, Validators: vals.Copy()}
			base.Validators.VotingPowerThreshold = override

			candidate, err := NewCurrentRoundState(nil, RoundParams{
				Source:                ProcessProposalSource,
				ConsensusParamUpdates: tc.update,
			}, base)
			require.NoError(t, err)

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
// update that names every group, duration and witness limit, without a voting
// threshold.
func completeVersion3Update(params types.ConsensusParams) *tmproto.ConsensusParams {
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	params.Validator.VotingPowerThreshold = nil
	params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = time.Second, 5*time.Second
	params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
	update := params.ToProto()
	return &update
}

// The update that raises the consensus version to 3 names every group and
// duration itself, in proposals and in the InitChain response alike: the legacy
// params it is merged into cannot fill a gap. Once at version 3, partial updates
// merge as before.
func TestConsensusVersion3ActivationRequiresCompleteUpdate(t *testing.T) {
	const incomplete = "must name every parameter group and duration"
	for _, source := range []string{InitChainSource, PrepareProposalSource, ProcessProposalSource} {
		for _, tc := range []struct {
			name    string
			current int32
			mutate  func(*tmproto.ConsensusParams)
			wantErr string
		}{
			{"complete from 2", 2, func(*tmproto.ConsensusParams) {}, ""},
			{"complete from 0", 0, func(*tmproto.ConsensusParams) {}, ""},
			{"missing group", 2, func(u *tmproto.ConsensusParams) { u.Synchrony = nil }, "missing: synchrony"},
			{"missing duration", 2, func(u *tmproto.ConsensusParams) { u.Timeout.ProposerSilence = nil },
				"missing: timeout.proposer_silence"},
			{"zero liveness duration", 2, func(u *tmproto.ConsensusParams) {
				zero := time.Duration(0)
				u.Timeout.ProposerHeartbeat = &zero
			}, "missing: timeout.proposer_heartbeat"},
			{"no witness limits", 2, func(u *tmproto.ConsensusParams) {
				u.Block.MaxWitnessBytes, u.Block.WitnessRetention = 0, 0
			}, "missing: block.max_witness_bytes, block.witness_retention"},
			{"partial update at 3", 3, func(u *tmproto.ConsensusParams) {
				*u = tmproto.ConsensusParams{Block: &tmproto.BlockParams{
					MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 2 << 20, WitnessRetention: 200,
				}}
			}, ""},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				params := *types.DefaultConsensusParams()
				params.Version.ConsensusVersion = tc.current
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

// Effective initial parameters at consensus version 3 or later must leave both
// block witness limits positive, whether from a native version-3 genesis or an
// InitChain upgrade from below 3. Ordinary post-init block updates may still
// disable witnesses by setting MaxWitnessBytes (and WitnessRetention) to 0.
func TestInitChainEffectiveWitnessLimits(t *testing.T) {
	const initialWitness = "must set block witness limits above 0"
	vals, _ := factory.MockValidatorSet()

	baseParams := func(version int32, maxWitness, retention int64) types.ConsensusParams {
		params := *types.DefaultConsensusParams()
		params.Version.ConsensusVersion = version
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
				name:          "native v3, empty update inherits genesis limits",
				base:          baseParams(3, 1<<20, 100),
				update:        &tmproto.ConsensusParams{},
				wantWitness:   1 << 20,
				wantRetention: 100,
			},
			{
				name:          "native v3, absent block group inherits genesis limits",
				base:          baseParams(3, 1<<20, 100),
				update:        &tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{RecheckTx: false}},
				wantWitness:   1 << 20,
				wantRetention: 100,
			},
			{
				name: "native v3, positive override replaces witness limits",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{Block: &tmproto.BlockParams{
					MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 2 << 20, WitnessRetention: 200,
				}},
				wantWitness:   2 << 20,
				wantRetention: 200,
			},
			{
				name: "native v3, block group omitting both limits is refused",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{Block: &tmproto.BlockParams{
					MaxBytes: 4 << 20, MaxGas: -1,
				}},
				wantErr: initialWitness + "; missing: block.max_witness_bytes, block.witness_retention",
			},
			{
				name: "native v3, block group zeroing max_witness_bytes is refused",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{Block: &tmproto.BlockParams{
					MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 0, WitnessRetention: 100,
				}},
				wantErr:   initialWitness + "; missing: block.max_witness_bytes",
				forbidErr: "block.witness_retention",
			},
			{
				name: "native v3, block group zeroing witness_retention is refused",
				base: baseParams(3, 1<<20, 100),
				update: &tmproto.ConsensusParams{Block: &tmproto.BlockParams{
					MaxBytes: 4 << 20, MaxGas: -1, MaxWitnessBytes: 1 << 20, WitnessRetention: 0,
				}},
				wantErr: "block.WitnessRetention",
			},
			{
				name:    "native v3, nil update cannot inherit zero limits",
				base:    baseParams(3, 0, 0),
				update:  nil,
				wantErr: initialWitness + "; missing: block.max_witness_bytes, block.witness_retention",
			},
			{
				name:      "native v3, empty update cannot inherit zero max_witness_bytes",
				base:      baseParams(3, 0, 100),
				update:    &tmproto.ConsensusParams{},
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
				wantErr: "block.WitnessRetention",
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
