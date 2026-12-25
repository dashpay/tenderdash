package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

var (
	valBLS12381 = []string{ABCIPubKeyTypeBLS12381}
)

func TestConsensusParamsValidation(t *testing.T) {
	testCases := []struct {
		name   string
		params ConsensusParams
		valid  bool
	}{
		// test block params
		{
			name: "block params valid",
			params: makeParams(makeParamsArgs{
				blockBytes:   1,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: true,
		},
		{
			name: "block params invalid MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:   0,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: false,
		},
		{
			name: "block params large MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:   47 * 1024 * 1024,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: true,
		},
		{
			name: "block params small MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:   10,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: true,
		},
		{
			name: "block params 100MB MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:   100 * 1024 * 1024,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: true,
		},
		{
			name: "block params MaxBytes too large",
			params: makeParams(makeParamsArgs{
				blockBytes:   101 * 1024 * 1024,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: false,
		},
		{
			name: "block params 1GB MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:   1024 * 1024 * 1024,
				evidenceAge:  2,
				precision:    1,
				messageDelay: 1}),
			valid: false,
		},
		// test evidence params
		{
			name: "evidence MaxAge and MaxBytes 0",
			params: makeParams(makeParamsArgs{
				blockBytes:       1,
				evidenceAge:      0,
				maxEvidenceBytes: 0,
				precision:        1,
				messageDelay:     1}),
			valid: false,
		},
		{
			name: "evidence MaxBytes greater than Block.MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:       1,
				evidenceAge:      2,
				maxEvidenceBytes: 2,
				precision:        1,
				messageDelay:     1}),
			valid: false,
		},
		{
			name: "evidence size below Block.MaxBytes",
			params: makeParams(makeParamsArgs{
				blockBytes:       1000,
				evidenceAge:      2,
				maxEvidenceBytes: 1,
				precision:        1,
				messageDelay:     1}),
			valid: true,
		},
		{
			name: "evidence MaxAgeDuration < 0",
			params: makeParams(makeParamsArgs{
				blockBytes:       1,
				evidenceAge:      -1,
				maxEvidenceBytes: 0,
				precision:        1,
				messageDelay:     1}),
			valid: false,
		},
		{
			name: "no pubkey types",
			params: makeParams(makeParamsArgs{
				evidenceAge:  2,
				pubkeyTypes:  []string{},
				precision:    1,
				messageDelay: 1}),
			valid: false,
		},
		{
			name: "invalid pubkey types",
			params: makeParams(makeParamsArgs{
				evidenceAge:  2,
				pubkeyTypes:  []string{"potatoes make good pubkeys"},
				precision:    1,
				messageDelay: 1}),
			valid: false,
		},
		{
			name: "negative MessageDelay",
			params: makeParams(makeParamsArgs{
				evidenceAge:  2,
				precision:    1,
				messageDelay: -1}),
			valid: false,
		},
		{
			name: "negative Precision",
			params: makeParams(makeParamsArgs{
				evidenceAge:  2,
				precision:    -1,
				messageDelay: 1}),
			valid: false,
		},
	}
	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.valid {
				assert.NoErrorf(t, tc.params.ValidateConsensusParams(), "expected no error for valid params (#%d)", i)
			} else {
				assert.Errorf(t, tc.params.ValidateConsensusParams(), "expected error for non valid params (#%d)", i)
			}
		})
	}
}

type makeParamsArgs struct {
	blockBytes       int64
	blockGas         int64
	recheck          bool
	evidenceAge      int64
	maxEvidenceBytes int64
	pubkeyTypes      []string
	precision        time.Duration
	messageDelay     time.Duration

	propose      *time.Duration
	proposeDelta *time.Duration
	vote         *time.Duration
	voteDelta    *time.Duration

	consensusVersion int32
}

func makeParams(args makeParamsArgs) ConsensusParams {
	if args.pubkeyTypes == nil {
		args.pubkeyTypes = valBLS12381
	}
	if args.propose == nil {
		args.propose = durationPtr(1)
	}
	if args.proposeDelta == nil {
		args.proposeDelta = durationPtr(1)
	}
	if args.vote == nil {
		args.vote = durationPtr(1)
	}
	if args.voteDelta == nil {
		args.voteDelta = durationPtr(1)
	}

	cp := ConsensusParams{
		Block: BlockParams{
			MaxBytes: args.blockBytes,
			MaxGas:   args.blockGas,
		},
		Evidence: EvidenceParams{
			MaxAgeNumBlocks: args.evidenceAge,
			MaxAgeDuration:  time.Duration(args.evidenceAge),
			MaxBytes:        args.maxEvidenceBytes,
		},
		Validator: ValidatorParams{
			PubKeyTypes:          args.pubkeyTypes,
			VotingPowerThreshold: nil,
		},
		Synchrony: SynchronyParams{
			Precision:    args.precision,
			MessageDelay: args.messageDelay,
		},
		Timeout: TimeoutParams{
			Propose:      *args.propose,
			ProposeDelta: *args.proposeDelta,
			Vote:         *args.vote,
			VoteDelta:    *args.voteDelta,
		},
		ABCI: ABCIParams{
			RecheckTx: args.recheck,
		},
	}

	if args.consensusVersion != 0 {
		cp.Version = VersionParams{
			ConsensusVersion: args.consensusVersion,
		}
	}

	return cp
}

func TestConsensusParamsHash(t *testing.T) {
	params := []ConsensusParams{
		makeParams(makeParamsArgs{blockBytes: 4, blockGas: 2, evidenceAge: 3, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 1, blockGas: 4, evidenceAge: 3, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 4, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 2, blockGas: 5, evidenceAge: 7, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 1, blockGas: 7, evidenceAge: 6, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 9, blockGas: 5, evidenceAge: 4, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 7, blockGas: 8, evidenceAge: 9, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 4, blockGas: 6, evidenceAge: 5, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 4, blockGas: 6, evidenceAge: 5, maxEvidenceBytes: 1, consensusVersion: 1}),
	}

	hashes := make([][]byte, len(params))
	for i := range params {
		hashes[i] = params[i].HashConsensusParams()
	}

	// make sure there are no duplicates...
	// sort, then check in order for matches
	sort.Slice(hashes, func(i, j int) bool {
		return bytes.Compare(hashes[i], hashes[j]) < 0
	})
	for i := 0; i < len(hashes)-1; i++ {
		assert.NotEqual(t, hashes[i], hashes[i+1])
	}
}

func TestConsensusParamsUpdate(t *testing.T) {
	testCases := []struct {
		initialParams ConsensusParams
		updates       *tmproto.ConsensusParams
		updatedParams ConsensusParams
	}{
		// empty updates
		{
			initialParams: makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 3}),
			updates:       &tmproto.ConsensusParams{},
			updatedParams: makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 3}),
		},
		{
			// update synchrony params
			initialParams: makeParams(makeParamsArgs{evidenceAge: 3, precision: time.Second, messageDelay: 3 * time.Second}),
			updates: &tmproto.ConsensusParams{
				Synchrony: &tmproto.SynchronyParams{
					Precision:    durationPtr(time.Second * 2),
					MessageDelay: durationPtr(time.Second * 4),
				},
			},
			updatedParams: makeParams(makeParamsArgs{evidenceAge: 3, precision: 2 * time.Second, messageDelay: 4 * time.Second}),
		},
		{
			// update timeout params
			initialParams: makeParams(makeParamsArgs{
				propose:      durationPtr(3 * time.Second),
				proposeDelta: durationPtr(500 * time.Millisecond),
				vote:         durationPtr(time.Second),
				voteDelta:    durationPtr(500 * time.Millisecond),
			}),
			updates: &tmproto.ConsensusParams{
				Timeout: &tmproto.TimeoutParams{
					Propose:      durationPtr(2 * time.Second),
					ProposeDelta: durationPtr(400 * time.Millisecond),
					Vote:         durationPtr(5 * time.Second),
					VoteDelta:    durationPtr(400 * time.Millisecond),
				},
			},
			updatedParams: makeParams(makeParamsArgs{
				propose:      durationPtr(2 * time.Second),
				proposeDelta: durationPtr(400 * time.Millisecond),
				vote:         durationPtr(5 * time.Second),
				voteDelta:    durationPtr(400 * time.Millisecond),
			}),
		},
		// fine updates
		{
			initialParams: makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 3}),
			updates: &tmproto.ConsensusParams{
				Block: &tmproto.BlockParams{
					MaxBytes: 100,
					MaxGas:   200,
				},
				Evidence: &tmproto.EvidenceParams{
					MaxAgeNumBlocks: 300,
					MaxAgeDuration:  time.Duration(300),
					MaxBytes:        50,
				},
				Validator: &tmproto.ValidatorParams{
					PubKeyTypes: valBLS12381,
				},
			},
			updatedParams: makeParams(makeParamsArgs{
				blockBytes: 100, blockGas: 200,
				evidenceAge:      300,
				maxEvidenceBytes: 50,
			}),
		},
		{
			initialParams: makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 3}),
			updates: &tmproto.ConsensusParams{
				Block: &tmproto.BlockParams{
					MaxBytes: 100,
					MaxGas:   200,
				},
				Evidence: &tmproto.EvidenceParams{
					MaxAgeNumBlocks: 300,
					MaxAgeDuration:  time.Duration(300),
					MaxBytes:        50,
				},
				Validator: &tmproto.ValidatorParams{
					PubKeyTypes: valBLS12381,
				},
			},
			updatedParams: makeParams(makeParamsArgs{
				blockBytes:       100,
				blockGas:         200,
				evidenceAge:      300,
				maxEvidenceBytes: 50,
			}),
		}, {
			initialParams: makeParams(makeParamsArgs{blockBytes: 100, blockGas: 200, evidenceAge: 300}),
			updates: &tmproto.ConsensusParams{
				Version: &tmproto.VersionParams{
					ConsensusVersion: 1,
				},
			},
			updatedParams: makeParams(makeParamsArgs{
				blockBytes:       100,
				blockGas:         200,
				evidenceAge:      300,
				consensusVersion: 1,
			}),
		},
	}

	for _, tc := range testCases {
		assert.Equal(t, tc.updatedParams, tc.initialParams.UpdateConsensusParams(tc.updates))
	}
}

// Consensus parameters encoded while VersionParams carried app_version (field 1),
// in stored state or ABCI messages, must still decode; the field is dropped.
func TestConsensusParamsDecodeIgnoresRemovedAppVersion(t *testing.T) {
	// ConsensusParams{version (4): VersionParams{app_version (1): 5, consensus_version (2): 1}}
	legacy := []byte{0x22, 0x04, 0x08, 0x05, 0x10, 0x01}

	var pb tmproto.ConsensusParams
	require.NoError(t, pb.Unmarshal(legacy))
	require.NotNil(t, pb.Version)
	assert.Equal(t, tmproto.VersionParams_CONSENSUS_VERSION_1, pb.Version.ConsensusVersion)

	reencoded, err := pb.Marshal()
	require.NoError(t, err)
	assert.Equal(t, []byte{0x22, 0x02, 0x10, 0x01}, reencoded, "field 1 must not survive re-encoding")

	params := ConsensusParamsFromProto(pb)
	assert.EqualValues(t, 1, params.Version.ConsensusVersion)
}

func TestConsensusParamsUpdate_Version(t *testing.T) {
	params := makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 3})

	assert.EqualValues(t, 0, params.Version.ConsensusVersion)

	updated := params.UpdateConsensusParams(
		&tmproto.ConsensusParams{Version: &tmproto.VersionParams{ConsensusVersion: 1}})

	assert.EqualValues(t, 1, updated.Version.ConsensusVersion)
}

// An ABCI update that omits a synchrony field keeps the value in force, not
// the default that genesis decoding would use.
func TestConsensusParamsUpdatePartialSynchronyKeepsInForce(t *testing.T) {
	params := *DefaultConsensusParams()
	params.Synchrony.Precision = 7 * time.Millisecond
	require.NotEqual(t, DefaultSynchronyParams().Precision, params.Synchrony.Precision)

	delay := 3 * time.Second
	updated := params.UpdateConsensusParams(
		&tmproto.ConsensusParams{Synchrony: &tmproto.SynchronyParams{MessageDelay: &delay}})

	assert.Equal(t, SynchronyParams{Precision: 7 * time.Millisecond, MessageDelay: delay}, updated.Synchrony)
}

func TestProto(t *testing.T) {
	params := []ConsensusParams{
		makeParams(makeParamsArgs{blockBytes: 4, blockGas: 2, evidenceAge: 3, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 1, blockGas: 4, evidenceAge: 3, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 1, blockGas: 2, evidenceAge: 4, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 2, blockGas: 5, evidenceAge: 7, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 1, blockGas: 7, evidenceAge: 6, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 9, blockGas: 5, evidenceAge: 4, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 7, blockGas: 8, evidenceAge: 9, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{blockBytes: 4, blockGas: 6, evidenceAge: 5, maxEvidenceBytes: 1}),
		makeParams(makeParamsArgs{precision: time.Second, messageDelay: time.Minute}),
		makeParams(makeParamsArgs{precision: time.Nanosecond, messageDelay: time.Millisecond}),
		makeParams(makeParamsArgs{
			propose:      durationPtr(2 * time.Second),
			proposeDelta: durationPtr(400 * time.Millisecond),
			vote:         durationPtr(5 * time.Second),
			voteDelta:    durationPtr(400 * time.Millisecond),
		}),
	}

	for i := range params {
		pbParams := params[i].ToProto()

		oriParams := ConsensusParamsFromProto(pbParams)

		assert.Equal(t, params[i], oriParams)

	}
}

func TestFromProto(t *testing.T) {
	params := []tmproto.ConsensusParams{
		{},
	}

	for i := range params {
		pbParams := params[i]
		assert.NotPanics(t, func() { ConsensusParamsFromProto(pbParams) })
	}
}

func TestValidatorParamsFromProto(t *testing.T) {
	ptr := func(v uint64) *uint64 { return &v }
	keys := []string{ABCIPubKeyTypeEd25519}

	for _, tc := range []struct {
		name          string
		pb            *tmproto.ValidatorParams
		wantKeys      []string
		wantThreshold *uint64
	}{
		{
			name:          "nil proto",
			pb:            nil,
			wantKeys:      []string{},
			wantThreshold: nil,
		},
		{
			name:          "absent threshold",
			pb:            &tmproto.ValidatorParams{PubKeyTypes: keys},
			wantKeys:      keys,
			wantThreshold: nil,
		},
		{
			name: "typed-nil threshold",
			pb: &tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: (*tmproto.ValidatorParams_VotingPowerThreshold)(nil),
			},
			wantKeys:      keys,
			wantThreshold: nil,
		},
		{
			name: "explicit zero threshold",
			pb: &tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 0},
			},
			wantKeys:      keys,
			wantThreshold: ptr(0),
		},
		{
			name: "positive threshold",
			pb: &tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 150},
			},
			wantKeys:      keys,
			wantThreshold: ptr(150),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got ValidatorParams
			require.NotPanics(t, func() {
				got = ValidatorParamsFromProto(tc.pb)
			})
			assert.Equal(t, tc.wantKeys, got.PubKeyTypes)
			assert.Equal(t, tc.wantThreshold, got.VotingPowerThreshold)
		})
	}

	t.Run("copies threshold scalar and pubkey types", func(t *testing.T) {
		wrapper := &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 150}
		pb := &tmproto.ValidatorParams{
			PubKeyTypes:           []string{ABCIPubKeyTypeEd25519},
			XVotingPowerThreshold: wrapper,
		}
		got := ValidatorParamsFromProto(pb)
		wrapper.VotingPowerThreshold = 999
		pb.PubKeyTypes[0] = ABCIPubKeyTypeBLS12381

		require.NotNil(t, got.VotingPowerThreshold)
		assert.Equal(t, uint64(150), *got.VotingPowerThreshold)
		assert.Equal(t, []string{ABCIPubKeyTypeEd25519}, got.PubKeyTypes)
	})
}

func durationPtr(t time.Duration) *time.Duration {
	return &t
}

func TestProposerLivenessTimeouts(t *testing.T) {
	t.Run("should derive whichever of the pair a chain leaves unset", func(t *testing.T) {
		testCases := map[string]struct {
			heartbeat, silence         time.Duration
			wantHeartbeat, wantSilence time.Duration
		}{
			"neither set":            {0, 0, time.Second, 5 * time.Second},
			"only a long heartbeat":  {10 * time.Second, 0, 10 * time.Second, 50 * time.Second},
			"only a short heartbeat": {100 * time.Millisecond, 0, 100 * time.Millisecond, 5 * time.Second},
			"only a short silence":   {0, 2 * time.Second, 400 * time.Millisecond, 2 * time.Second},
			"only a long silence":    {0, 30 * time.Second, time.Second, 30 * time.Second},
			"both set":               {2 * time.Second, 3 * time.Second, 2 * time.Second, 3 * time.Second},
		}
		for name, tc := range testCases {
			t.Run(name, func(t *testing.T) {
				tp := TimeoutParams{ProposerHeartbeat: tc.heartbeat, ProposerSilence: tc.silence}.TimeoutParamsOrDefaults()
				assert.Equal(t, tc.wantHeartbeat, tp.ProposerHeartbeat)
				assert.Equal(t, tc.wantSilence, tp.ProposerSilence)
			})
		}
	})

	t.Run("should keep a valid pair when an update names only one of them", func(t *testing.T) {
		base := *DefaultConsensusParams()
		require.NoError(t, base.ValidateConsensusParams())

		heartbeat := 10 * time.Second
		updated := base.UpdateConsensusParams(&tmproto.ConsensusParams{
			Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: &heartbeat},
		})
		require.NoError(t, updated.ValidateConsensusParams())
		assert.Equal(t, heartbeat, updated.Timeout.ProposerHeartbeat)
		assert.Zero(t, updated.Timeout.ProposerSilence, "the other is derived from the one named")
		assert.Equal(t, 50*time.Second, updated.Timeout.TimeoutParamsOrDefaults().ProposerSilence)

		silence := 2 * time.Second
		updated = base.UpdateConsensusParams(&tmproto.ConsensusParams{
			Timeout: &tmproto.TimeoutParams{ProposerSilence: &silence},
		})
		require.NoError(t, updated.ValidateConsensusParams())
		assert.Equal(t, silence, updated.Timeout.ProposerSilence)
	})

	// A node that state-syncs over RPC takes the params /consensus_params
	// reports, with every timeout filled in, where the chain may hold the
	// liveness timeouts unset. Both hash alike, and must go on hashing alike
	// through later updates, or the synced node refuses the chain's blocks.
	t.Run("should update params taken from /consensus_params like the chain's own", func(t *testing.T) {
		chain := *DefaultConsensusParams()
		chain.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)
		synced := chain
		// What internal/rpc/core/consensus.go hands the syncing node.
		synced.Timeout = synced.Timeout.TimeoutParamsOrDefaults()
		require.NotEqual(t, chain.Timeout, synced.Timeout)
		require.Equal(t, chain.HashConsensusParams(), synced.HashConsensusParams())

		heartbeat, silence, propose := 2*time.Second, 7*time.Second, 4*time.Second
		for name, update := range map[string]*tmproto.TimeoutParams{
			"heartbeat only": {ProposerHeartbeat: &heartbeat},
			"silence only":   {ProposerSilence: &silence},
			"both":           {ProposerHeartbeat: &heartbeat, ProposerSilence: &silence},
			"neither":        {Propose: &propose},
		} {
			t.Run(name, func(t *testing.T) {
				fromChain := chain.UpdateConsensusParams(&tmproto.ConsensusParams{Timeout: update})
				fromSynced := synced.UpdateConsensusParams(&tmproto.ConsensusParams{Timeout: update})
				require.NoError(t, fromChain.ValidateConsensusParams())
				require.NoError(t, fromSynced.ValidateConsensusParams())
				assert.Equal(t, fromChain.HashConsensusParams(), fromSynced.HashConsensusParams())
				assert.Equal(t, fromChain.Timeout.TimeoutParamsOrDefaults(), fromSynced.Timeout.TimeoutParamsOrDefaults())
			})
		}
	})

	// Before consensus version 2 the hash does not cover the liveness timeouts,
	// so a node that state-synced holds whatever its provider gave it. The
	// update that turns version 2 on must start both nodes from the same pair.
	t.Run("should start the liveness timeouts from the update that turns version 2 on", func(t *testing.T) {
		chain := *DefaultConsensusParams()
		chain.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_1)
		synced := chain
		synced.Timeout.ProposerHeartbeat, synced.Timeout.ProposerSilence = 2*time.Second, 10*time.Second
		require.NoError(t, synced.ValidateConsensusParams())
		require.Equal(t, chain.HashConsensusParams(), synced.HashConsensusParams(),
			"version 1 authenticates neither timeout, so a provider may substitute them")

		version2 := tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_2}
		heartbeat := 3 * time.Second
		for name, update := range map[string]*tmproto.ConsensusParams{
			"version only":     {Version: &version2},
			"with a heartbeat": {Version: &version2, Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: &heartbeat}},
		} {
			t.Run(name, func(t *testing.T) {
				fromChain := chain.UpdateConsensusParams(update)
				fromSynced := synced.UpdateConsensusParams(update)
				require.True(t, fromChain.Version.ProposerLivenessEnabled())
				require.NoError(t, fromChain.ValidateConsensusParams())
				require.NoError(t, fromSynced.ValidateConsensusParams())
				assert.Equal(t, fromChain.HashConsensusParams(), fromSynced.HashConsensusParams())
				assert.Equal(t, fromChain.Timeout.TimeoutParamsOrDefaults(), fromSynced.Timeout.TimeoutParamsOrDefaults())
			})
		}

		kept := chain
		kept.Version.ConsensusVersion = int32(version2.ConsensusVersion)
		kept.Timeout.ProposerHeartbeat, kept.Timeout.ProposerSilence = 2*time.Second, 10*time.Second
		later := kept.UpdateConsensusParams(&tmproto.ConsensusParams{Version: &version2})
		assert.Equal(t, kept.Timeout, later.Timeout, "an update that leaves version 2 on keeps the pair")
	})

	t.Run("should refuse a pair that cannot work", func(t *testing.T) {
		testCases := map[string]TimeoutParams{
			"negative heartbeat":              {ProposerHeartbeat: -time.Second},
			"negative silence":                {ProposerSilence: -time.Second},
			"silence no longer than the beat": {ProposerHeartbeat: 2 * time.Second, ProposerSilence: 2 * time.Second},
			"silence too short to beat in":    {ProposerSilence: 3 * time.Nanosecond},
		}
		for name, timeouts := range testCases {
			t.Run(name, func(t *testing.T) {
				params := *DefaultConsensusParams()
				params.Timeout.ProposerHeartbeat = timeouts.ProposerHeartbeat
				params.Timeout.ProposerSilence = timeouts.ProposerSilence
				assert.Error(t, params.ValidateConsensusParams())
			})
		}
	})

	t.Run("should leave both out of the encoding while unset", func(t *testing.T) {
		params := *DefaultConsensusParams()
		pb := params.ToProto()
		assert.Nil(t, pb.Timeout.ProposerHeartbeat)
		assert.Nil(t, pb.Timeout.ProposerSilence)
		assert.Equal(t, params, ConsensusParamsFromProto(pb))
	})

	t.Run("should survive a proto round trip once set", func(t *testing.T) {
		params := *DefaultConsensusParams()
		params.Timeout.ProposerHeartbeat = 2 * time.Second
		params.Timeout.ProposerSilence = 9 * time.Second
		decoded := ConsensusParamsFromProto(params.ToProto())
		assert.Equal(t, 2*time.Second, decoded.Timeout.ProposerHeartbeat)
		assert.Equal(t, 9*time.Second, decoded.Timeout.ProposerSilence)
	})

	t.Run("should grow the silence by one heartbeat a round", func(t *testing.T) {
		tp := TimeoutParams{ProposerHeartbeat: time.Second, ProposerSilence: 5 * time.Second}
		assert.Equal(t, 5*time.Second, tp.ProposerSilenceTimeout(0))
		assert.Equal(t, 8*time.Second, tp.ProposerSilenceTimeout(3))
	})

	t.Run("should derive the longest silence rather than wrap from a very long heartbeat", func(t *testing.T) {
		params := *DefaultConsensusParams()
		params.Timeout.ProposerHeartbeat = 5_000_000_000_000_000_000
		require.NoError(t, params.ValidateConsensusParams())

		tp := params.Timeout.TimeoutParamsOrDefaults()
		assert.Equal(t, time.Duration(math.MaxInt64), tp.ProposerSilence)
		assert.Equal(t, time.Duration(math.MaxInt64), tp.ProposerSilenceTimeout(3))
	})

	t.Run("should stop growing the silence at the longest duration rather than wrap", func(t *testing.T) {
		params := *DefaultConsensusParams()
		params.Timeout.ProposerHeartbeat = 5_000_000_000_000_000_000
		params.Timeout.ProposerSilence = 6_000_000_000_000_000_000
		require.NoError(t, params.ValidateConsensusParams(), "validation bounds neither from above")

		tp := params.Timeout.TimeoutParamsOrDefaults()
		assert.Equal(t, params.Timeout.ProposerSilence, tp.ProposerSilenceTimeout(0))
		for _, round := range []int32{1, 2, math.MaxInt32} {
			assert.Equal(t, time.Duration(math.MaxInt64), tp.ProposerSilenceTimeout(round), "round %d", round)
		}
	})
}

func TestConsensusParamsHashProposerLivenessTimeouts(t *testing.T) {
	withVersion := func(version tmproto.VersionParams_ConsensusVersion, heartbeat, silence time.Duration) ConsensusParams {
		params := *DefaultConsensusParams()
		params.Version.ConsensusVersion = int32(version)
		params.Timeout.ProposerHeartbeat = heartbeat
		params.Timeout.ProposerSilence = silence
		return params
	}

	t.Run("should hash params before CONSENSUS_VERSION_2 exactly as before", func(t *testing.T) {
		for _, version := range []tmproto.VersionParams_ConsensusVersion{
			tmproto.VersionParams_CONSENSUS_VERSION_0, tmproto.VersionParams_CONSENSUS_VERSION_1,
		} {
			params := withVersion(version, 3*time.Second, 20*time.Second)
			legacy, err := (&tmproto.HashedParams{
				BlockMaxBytes:    params.Block.MaxBytes,
				BlockMaxGas:      params.Block.MaxGas,
				ConsensusVersion: params.Version.ConsensusVersion,
			}).Marshal()
			require.NoError(t, err)
			sum := sha256.Sum256(legacy)
			assert.Equal(t, sum[:], []byte(params.HashConsensusParams()), "version %v", version)
		}
	})

	t.Run("should cover the timeouts from CONSENSUS_VERSION_2", func(t *testing.T) {
		v2 := tmproto.VersionParams_CONSENSUS_VERSION_2
		base := withVersion(v2, 2*time.Second, 10*time.Second).HashConsensusParams()
		assert.NotEqual(t, base, withVersion(v2, 3*time.Second, 10*time.Second).HashConsensusParams())
		assert.NotEqual(t, base, withVersion(v2, 2*time.Second, 11*time.Second).HashConsensusParams())
	})

	t.Run("should hash unset timeouts as the defaults they stand for", func(t *testing.T) {
		v2 := tmproto.VersionParams_CONSENSUS_VERSION_2
		assert.Equal(t,
			withVersion(v2, 0, 0).HashConsensusParams(),
			withVersion(v2, time.Second, 5*time.Second).HashConsensusParams())
		assert.Equal(t,
			withVersion(v2, 10*time.Second, 0).HashConsensusParams(),
			withVersion(v2, 10*time.Second, 50*time.Second).HashConsensusParams())
	})
}

// Validation accepts only the consensus versions this binary implements, so an
// update to a later version is refused before any node switches to it.
func TestConsensusParamsValidationConsensusVersion(t *testing.T) {
	for _, tc := range []struct {
		version int32
		valid   bool
	}{
		{version: -1, valid: false},
		{version: int32(tmproto.VersionParams_CONSENSUS_VERSION_0), valid: true},
		{version: int32(tmproto.VersionParams_CONSENSUS_VERSION_1), valid: true},
		{version: int32(tmproto.VersionParams_CONSENSUS_VERSION_2), valid: true},
		{version: int32(tmproto.VersionParams_CONSENSUS_VERSION_3), valid: true},
		{version: int32(tmproto.VersionParams_CONSENSUS_VERSION_4), valid: true},
		{version: MaxConsensusVersion + 1, valid: false},
		{version: math.MaxInt32, valid: false},
	} {
		t.Run(strconv.Itoa(int(tc.version)), func(t *testing.T) {
			params := DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			if params.Version.FullCommitmentEnabled() {
				var zero uint64
				params.Validator.VotingPowerThreshold = &zero
				params.Timeout.ProposerHeartbeat = defaultProposerHeartbeat
				params.Timeout.ProposerSilence = defaultProposerSilence
			}
			err := params.ValidateConsensusParams()
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "consensus version")
			}
		})
	}
}

// A consensus version never decreases: a present version group with 0 is a
// decrease, because protobuf cannot tell it from an omitted value.
func TestConsensusParamsValidateUpdateConsensusVersion(t *testing.T) {
	thresholdZero := &tmproto.ValidatorParams{
		PubKeyTypes: valBLS12381,
		XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{
			VotingPowerThreshold: 0,
		},
	}
	for _, tc := range []struct {
		name      string
		current   int32
		update    *tmproto.VersionParams
		validator *tmproto.ValidatorParams
		valid     bool
	}{
		{"omitted group keeps 2", 2, nil, nil, true},
		{"present group with 0 lowers 1", 1, &tmproto.VersionParams{}, nil, false},
		{"present group with 0 keeps 0", 0, &tmproto.VersionParams{}, nil, true},
		{"1 to 0", 1, &tmproto.VersionParams{ConsensusVersion: 0}, nil, false},
		{"2 to 1", 2, &tmproto.VersionParams{ConsensusVersion: 1}, nil, false},
		{"3 to 2", 3, &tmproto.VersionParams{ConsensusVersion: 2}, nil, false},
		{"2 to 2", 2, &tmproto.VersionParams{ConsensusVersion: 2}, nil, true},
		{"0 to 2", 0, &tmproto.VersionParams{ConsensusVersion: 2}, nil, true},
		{"2 to 3", 2, &tmproto.VersionParams{ConsensusVersion: 3}, thresholdZero, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := *DefaultConsensusParams()
			current.Version.ConsensusVersion = tc.current
			if current.Version.FullCommitmentEnabled() {
				var zero uint64
				current.Validator.VotingPowerThreshold = &zero
			}
			next := current.UpdateConsensusParams(&tmproto.ConsensusParams{
				Version:   tc.update,
				Validator: tc.validator,
			})
			err := current.ValidateUpdate(next)
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "consensus version must not decrease")
			}
		})
	}
}

// completeVersion3Update returns an update that raises the consensus version to
// 3 and names every parameter group, duration, witness limit and an explicit
// zero voting threshold.
func completeVersion3Update() *tmproto.ConsensusParams {
	zero := uint64(0)
	params := *DefaultConsensusParams()
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	params.Validator.VotingPowerThreshold = &zero
	params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = time.Second, 5*time.Second
	params.Block.MaxWitnessBytes, params.Block.WitnessRetention = 1<<20, 100
	pb := params.ToProto()
	return &pb
}

// An update raising the consensus version from below 3 to 3 or later names every
// group, duration and validator.voting_power_threshold itself (0 for the quorum
// default or a positive override), and both witness limits with positive values.
// Later ordinary partial updates at 3 or later and non-activating updates are
// not checked for completeness.
func TestConsensusParamsValidateActivation(t *testing.T) {
	const missing = "must name every parameter group, duration and validator.voting_power_threshold"
	ptr := func(v uint64) *uint64 { return &v }
	v := func(n tmproto.VersionParams_ConsensusVersion) *tmproto.VersionParams {
		return &tmproto.VersionParams{ConsensusVersion: n}
	}
	for _, tc := range []struct {
		name          string
		current       int32
		prevThreshold *uint64
		mutate        func(*tmproto.ConsensusParams)
		wantErr       []string
	}{
		{"complete from 2 with explicit 0 threshold", 2, nil, func(*tmproto.ConsensusParams) {}, nil},
		{"complete from 0 with explicit 0 threshold", 0, nil, func(*tmproto.ConsensusParams) {}, nil},
		{"complete from 2 with explicit 0 threshold replacing positive previous", 2, ptr(7), func(*tmproto.ConsensusParams) {}, nil},
		{"complete with a positive threshold", 2, nil, func(u *tmproto.ConsensusParams) {
			u.Validator.XVotingPowerThreshold = &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: 7}
		}, nil},
		{"validator.voting_power_threshold omitted", 2, nil, func(u *tmproto.ConsensusParams) {
			u.Validator.XVotingPowerThreshold = nil
		}, []string{"validator.voting_power_threshold"}},
		{"validator.voting_power_threshold omitted with positive previous", 2, ptr(7), func(u *tmproto.ConsensusParams) {
			u.Validator.XVotingPowerThreshold = nil
		}, []string{"validator.voting_power_threshold"}},
		{"validator.voting_power_threshold typed nil", 2, ptr(7), func(u *tmproto.ConsensusParams) {
			u.Validator.XVotingPowerThreshold = (*tmproto.ValidatorParams_VotingPowerThreshold)(nil)
		}, []string{"validator.voting_power_threshold"}},
		{"timeout.proposer_heartbeat zero", 2, nil, func(u *tmproto.ConsensusParams) {
			zero := time.Duration(0)
			u.Timeout.ProposerHeartbeat = &zero
		}, []string{"timeout.proposer_heartbeat"}},
		{"timeout.proposer_silence zero", 2, nil, func(u *tmproto.ConsensusParams) {
			zero := time.Duration(0)
			u.Timeout.ProposerSilence = &zero
		}, []string{"timeout.proposer_silence"}},
		{"timeout.proposer_heartbeat negative", 2, nil, func(u *tmproto.ConsensusParams) {
			negative := -time.Second
			u.Timeout.ProposerHeartbeat = &negative
		}, []string{"timeout.proposer_heartbeat"}},
		{"not activating: already 3", 3, ptr(0), func(u *tmproto.ConsensusParams) {
			*u = tmproto.ConsensusParams{Block: u.Block}
		}, nil},
		{"not activating: already 3, partial validator without threshold", 3, ptr(7), func(u *tmproto.ConsensusParams) {
			*u = tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: u.Validator.PubKeyTypes}}
		}, nil},
		{"not activating: already 3, witnesses forbidden", 3, ptr(0), func(u *tmproto.ConsensusParams) {
			*u = tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxBytes: u.Block.MaxBytes, MaxGas: -1}}
		}, nil},
		{"not activating: raises below 3", 0, nil, func(u *tmproto.ConsensusParams) {
			*u = tmproto.ConsensusParams{Version: v(2)}
		}, nil},
		{"not activating: no version group", 2, nil, func(u *tmproto.ConsensusParams) { u.Version = nil }, nil},
		{"block", 2, nil, func(u *tmproto.ConsensusParams) { u.Block = nil }, []string{"block"}},
		{"evidence", 2, nil, func(u *tmproto.ConsensusParams) { u.Evidence = nil }, []string{"evidence"}},
		{"validator", 2, nil, func(u *tmproto.ConsensusParams) { u.Validator = nil }, []string{"validator"}},
		{"synchrony", 2, nil, func(u *tmproto.ConsensusParams) { u.Synchrony = nil }, []string{"synchrony"}},
		{"timeout", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout = nil }, []string{"timeout"}},
		{"abci", 2, nil, func(u *tmproto.ConsensusParams) { u.Abci = nil }, []string{"abci"}},
		{"block.max_witness_bytes zero", 2, nil, func(u *tmproto.ConsensusParams) { u.Block.MaxWitnessBytes = 0 },
			[]string{"block.max_witness_bytes"}},
		{"block.witness_retention zero", 2, nil, func(u *tmproto.ConsensusParams) { u.Block.WitnessRetention = 0 },
			[]string{"block.witness_retention"}},
		{"both witness limits zero", 0, nil, func(u *tmproto.ConsensusParams) {
			u.Block.MaxWitnessBytes, u.Block.WitnessRetention = 0, 0
		}, []string{"block.max_witness_bytes, block.witness_retention"}},
		{"evidence.max_age_duration zero", 2, nil, func(u *tmproto.ConsensusParams) { u.Evidence.MaxAgeDuration = 0 },
			[]string{"evidence.max_age_duration"}},
		{"evidence.max_age_duration negative", 2, nil, func(u *tmproto.ConsensusParams) { u.Evidence.MaxAgeDuration = -1 },
			[]string{"evidence.max_age_duration"}},
		{"synchrony.message_delay", 2, nil, func(u *tmproto.ConsensusParams) { u.Synchrony.MessageDelay = nil },
			[]string{"synchrony.message_delay"}},
		{"synchrony.precision", 2, nil, func(u *tmproto.ConsensusParams) { u.Synchrony.Precision = nil },
			[]string{"synchrony.precision"}},
		{"timeout.propose", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.Propose = nil },
			[]string{"timeout.propose"}},
		{"timeout.propose_delta", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.ProposeDelta = nil },
			[]string{"timeout.propose_delta"}},
		{"timeout.vote", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.Vote = nil },
			[]string{"timeout.vote"}},
		{"timeout.vote_delta", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.VoteDelta = nil },
			[]string{"timeout.vote_delta"}},
		{"timeout.proposer_heartbeat", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.ProposerHeartbeat = nil },
			[]string{"timeout.proposer_heartbeat"}},
		{"timeout.proposer_silence", 2, nil, func(u *tmproto.ConsensusParams) { u.Timeout.ProposerSilence = nil },
			[]string{"timeout.proposer_silence"}},
		{"every omission is listed", 0, nil, func(u *tmproto.ConsensusParams) {
			*u = tmproto.ConsensusParams{Version: v(3), Timeout: &tmproto.TimeoutParams{Vote: u.Timeout.Vote}}
		}, []string{"block, evidence, validator, synchrony, timeout.propose, timeout.propose_delta, " +
			"timeout.vote_delta, timeout.proposer_heartbeat, timeout.proposer_silence, abci"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := *DefaultConsensusParams()
			current.Version.ConsensusVersion = tc.current
			current.Validator.VotingPowerThreshold = tc.prevThreshold
			update := completeVersion3Update()
			tc.mutate(update)
			err := current.ValidateActivation(update)
			if tc.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, missing)
			for _, name := range tc.wantErr {
				assert.ErrorContains(t, err, "missing: "+name)
			}
		})
	}
	assert.NoError(t, DefaultConsensusParams().ValidateActivation(nil))
}

func TestConsensusParamsValidateInitialWitnessLimits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		version    int32
		maxWitness int64
		retention  int64
		wantErr    string
		forbidErr  string
	}{
		{"v0 allows zero limits", 0, 0, 0, "", ""},
		{"v2 allows zero limits", 2, 0, 0, "", ""},
		{"v3 positive limits", 3, 1 << 20, 100, "", ""},
		{"v3 both zero", 3, 0, 0, "missing: block.max_witness_bytes, block.witness_retention", ""},
		{"v3 zero max_witness_bytes", 3, 0, 100, "missing: block.max_witness_bytes", "block.witness_retention"},
		{"v3 zero witness_retention", 3, 1 << 20, 0, "missing: block.witness_retention", "block.max_witness_bytes"},
		{"v3 negative max_witness_bytes", 3, -1, 100, "missing: block.max_witness_bytes", "block.witness_retention"},
		{"v3 negative witness_retention", 3, 1 << 20, -1, "missing: block.witness_retention", "block.max_witness_bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := *DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			params.Block.MaxWitnessBytes = tc.maxWitness
			params.Block.WitnessRetention = tc.retention

			err := params.ValidateInitialWitnessLimits()
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "must set block witness limits above 0")
			assert.ErrorContains(t, err, tc.wantErr)
			if tc.forbidErr != "" {
				assert.NotContains(t, err.Error(), tc.forbidErr)
			}
		})
	}
}

// The witness parameters (BlockParams fields 4 and 5) survive every
// conversion, so no update, stored state or genesis silently drops them.
func TestBlockParamsWitnessFieldsConversions(t *testing.T) {
	params := *DefaultConsensusParams()
	assert.Zero(t, params.Block.MaxWitnessBytes)
	assert.Zero(t, params.Block.WitnessRetention)

	params.Block.MaxWitnessBytes = 1000
	params.Block.WitnessRetention = 20

	pb := params.ToProto()
	assert.EqualValues(t, 1000, pb.Block.MaxWitnessBytes)
	assert.EqualValues(t, 20, pb.Block.WitnessRetention)
	assert.Equal(t, params, ConsensusParamsFromProto(pb))

	bz, err := json.Marshal(params.Block)
	require.NoError(t, err)
	assert.Contains(t, string(bz), `"max_witness_bytes":"1000"`)
	assert.Contains(t, string(bz), `"witness_retention":"20"`)
	var decoded BlockParams
	require.NoError(t, json.Unmarshal(bz, &decoded))
	assert.Equal(t, params.Block, decoded)
}

// A present block group replaces all four of its fields: omitted witness
// fields become zero, resent ones keep their values.
func TestConsensusParamsUpdateBlockWitnessFields(t *testing.T) {
	current := *DefaultConsensusParams()
	current.Block.MaxWitnessBytes = 1000
	current.Block.WitnessRetention = 20

	omitted := current.UpdateConsensusParams(&tmproto.ConsensusParams{
		Block: &tmproto.BlockParams{MaxBytes: 2000, MaxGas: 30},
	})
	assert.Equal(t, BlockParams{MaxBytes: 2000, MaxGas: 30}, omitted.Block)

	resent := current.UpdateConsensusParams(&tmproto.ConsensusParams{
		Block: &tmproto.BlockParams{MaxBytes: 2000, MaxGas: 30, MaxWitnessBytes: 1000, WitnessRetention: 20},
	})
	assert.Equal(t, BlockParams{MaxBytes: 2000, MaxGas: 30, MaxWitnessBytes: 1000, WitnessRetention: 20}, resent.Block)

	untouched := current.UpdateConsensusParams(&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{}})
	assert.Equal(t, current.Block, untouched.Block)
}

// Witness parameters follow the CONSENSUS_VERSION_3 rules: non-negative,
// positive values require version 3, max_witness_bytes > 0 requires
// witness_retention > 0 and max_bytes + max_witness_bytes <= MaxBlockSizeBytes - 1 MiB.
func TestConsensusParamsValidationWitnessFields(t *testing.T) {
	const maxCombined = MaxBlockSizeBytes - (1 << 20)
	for _, tc := range []struct {
		name                            string
		version                         int32
		maxBytes, maxWitness, retention int64
		valid                           bool
	}{
		{"v0 zero", 0, 22020096, 0, 0, true},
		{"v0 max witness", 0, 22020096, 1000, 20, false},
		{"v0 retention only", 0, 22020096, 0, 20, false},
		{"v2 zero at max block size", 2, MaxBlockSizeBytes, 0, 0, true},
		{"v2 max witness", 2, 22020096, 1000, 20, false},
		{"v2 retention only", 2, 22020096, 0, 20, false},
		{"v3 zero at max block size", 3, MaxBlockSizeBytes, 0, 0, true},
		{"v3 retention only", 3, MaxBlockSizeBytes, 0, 20, true},
		{"v3 max witness without retention", 3, 22020096, 1000, 0, false},
		{"v3 valid witness params", 3, 22020096, 1000, 20, true},
		{"v3 exact combined limit", 3, maxCombined - 1024, 1024, 1, true},
		{"v3 over combined limit", 3, maxCombined - 1024, 1025, 1, false},
		{"v3 max witness overflow", 3, 1024, math.MaxInt64, 1, false},
		{"v3 negative max witness", 3, 22020096, -1, 0, false},
		{"v3 negative retention", 3, 22020096, 0, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			if params.Version.FullCommitmentEnabled() {
				var zero uint64
				params.Validator.VotingPowerThreshold = &zero
			}
			params.Timeout.ProposerHeartbeat = time.Second
			params.Timeout.ProposerSilence = 5 * time.Second
			params.Block.MaxBytes = tc.maxBytes
			params.Block.MaxWitnessBytes = tc.maxWitness
			params.Block.WitnessRetention = tc.retention
			err := params.ValidateConsensusParams()
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// Equals compares the voting threshold by presence and value, so a no-op
// shortcut cannot hide a threshold change.
func TestConsensusParamsEqualsVotingPowerThreshold(t *testing.T) {
	with := func(threshold *uint64) *ConsensusParams {
		params := DefaultConsensusParams()
		params.Validator.VotingPowerThreshold = threshold
		return params
	}
	ptr := func(v uint64) *uint64 { return &v }

	assert.True(t, with(nil).Equals(with(nil)))
	assert.True(t, with(ptr(150)).Equals(with(ptr(150))), "equal values behind different pointers")
	assert.False(t, with(nil).Equals(with(ptr(0))), "unset and explicit zero differ")
	assert.False(t, with(ptr(0)).Equals(with(nil)))
	assert.False(t, with(ptr(150)).Equals(with(ptr(200))))
	assert.False(t, (&ConsensusParams{Validator: ValidatorParams{VotingPowerThreshold: ptr(0)}}).IsZero())
}

// Consensus version 3 requires validator.threshold explicitly (0 for quorum
// default, positive for an override); lower versions still allow nil.
func TestConsensusParamsValidationVotingPowerThreshold(t *testing.T) {
	ptr := func(v uint64) *uint64 { return &v }

	for _, tc := range []struct {
		name      string
		version   int32
		threshold *uint64
		valid     bool
	}{
		{"v0 nil", 0, nil, true},
		{"v1 nil", 1, nil, true},
		{"v2 nil", 2, nil, true},
		{"v2 zero", 2, ptr(0), true},
		{"v2 positive", 2, ptr(150), true},
		{"v3 nil", 3, nil, false},
		{"v3 zero", 3, ptr(0), true},
		{"v3 positive", 3, ptr(150), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			params.Validator.VotingPowerThreshold = tc.threshold
			if params.Version.FullCommitmentEnabled() {
				params.Timeout.ProposerHeartbeat = defaultProposerHeartbeat
				params.Timeout.ProposerSilence = defaultProposerSilence
			}
			err := params.ValidateConsensusParams()
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "validator.threshold")
			}
		})
	}
}

// Consensus version 3 requires both proposer liveness durations explicitly;
// versions 0 through 2 keep allowing either or both to be omitted (derived).
func TestConsensusParamsValidationFullProposerLiveness(t *testing.T) {
	var zero uint64

	for _, tc := range []struct {
		name               string
		version            int32
		heartbeat, silence time.Duration
		wantErr            string
	}{
		{"v0 both unset", 0, 0, 0, ""},
		{"v1 heartbeat only", 1, time.Second, 0, ""},
		{"v2 both unset", 2, 0, 0, ""},
		{"v2 heartbeat only", 2, time.Second, 0, ""},
		{"v2 silence only", 2, 0, 5 * time.Second, ""},
		{"v3 both unset", 3, 0, 0, "must be greater than 0"},
		{"v3 heartbeat unset", 3, 0, 5 * time.Second, "must be greater than 0"},
		{"v3 silence unset", 3, time.Second, 0, "must be greater than 0"},
		{"v3 both positive", 3, time.Second, 5 * time.Second, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := DefaultConsensusParams()
			params.Version.ConsensusVersion = tc.version
			if params.Version.FullCommitmentEnabled() {
				params.Validator.VotingPowerThreshold = &zero
			}
			params.Timeout.ProposerHeartbeat = tc.heartbeat
			params.Timeout.ProposerSilence = tc.silence
			err := params.ValidateConsensusParams()
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

// An update activating consensus version 3 must set validator.threshold
// explicitly (0 for quorum default, positive for an override) and cannot
// inherit it from pre-v3 state when the validator group or field is omitted.
// Subsequent version 3 partial updates preserve the effective threshold when
// the group or field is omitted. Below version 3 a present validator group
// replaces the whole group, as it always has, so replaying history gives the
// same params.
func TestConsensusParamsUpdateVotingPowerThreshold(t *testing.T) {
	ptr := func(v uint64) *uint64 { return &v }
	threshold := func(v uint64) *tmproto.ValidatorParams_VotingPowerThreshold {
		return &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: v}
	}
	v2 := &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_2}
	v3 := &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_3}
	keys := []string{ABCIPubKeyTypeEd25519}

	for _, tc := range []struct {
		name             string
		version          int32
		currentThreshold *uint64
		update           *tmproto.ConsensusParams
		want             *uint64
		valid            bool
	}{
		{"below 3, absent clears", 2, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, nil, true},
		{"below 3, typed-nil clears", 2, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: (*tmproto.ValidatorParams_VotingPowerThreshold)(nil),
			}}, nil, true},
		{"below 3, 0 sets 0", 2, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}}, ptr(0), true},
		{"below 3, positive replaces", 2, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(150)}}, ptr(150), true},
		{"below 3, version group kept below 3, absent clears", 1, ptr(200),
			&tmproto.ConsensusParams{Version: v2, Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, nil, true},
		{"below 3, no validator group keeps", 2, ptr(200),
			&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{}}, ptr(200), true},
		{"activating, missing validator group cannot inherit", 2, ptr(200),
			&tmproto.ConsensusParams{Version: v3}, nil, false},
		{"activating, absent threshold cannot inherit", 2, ptr(200),
			&tmproto.ConsensusParams{Version: v3, Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, nil, false},
		{"activating, typed-nil threshold cannot inherit", 2, ptr(200),
			&tmproto.ConsensusParams{Version: v3, Validator: &tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: (*tmproto.ValidatorParams_VotingPowerThreshold)(nil),
			}}, nil, false},
		{"activating from nil, missing validator group rejected", 2, nil,
			&tmproto.ConsensusParams{Version: v3}, nil, false},
		{"activating, 0 sets quorum default", 2, ptr(200),
			&tmproto.ConsensusParams{Version: v3, Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}}, ptr(0), true},
		{"activating, positive sets override", 2, ptr(200),
			&tmproto.ConsensusParams{Version: v3, Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(150)}}, ptr(150), true},
		{"from 3, absent keeps override", 3, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, ptr(200), true},
		{"from 3, typed-nil keeps override", 3, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{
				PubKeyTypes:           keys,
				XVotingPowerThreshold: (*tmproto.ValidatorParams_VotingPowerThreshold)(nil),
			}}, ptr(200), true},
		{"from 3, absent keeps 0", 3, ptr(0),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys}}, ptr(0), true},
		{"from 3, 0 clears", 3, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(0)}}, ptr(0), true},
		{"from 3, positive replaces", 3, ptr(200),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(150)}}, ptr(150), true},
		{"from 3, positive replaces 0", 3, ptr(0),
			&tmproto.ConsensusParams{Validator: &tmproto.ValidatorParams{PubKeyTypes: keys, XVotingPowerThreshold: threshold(150)}}, ptr(150), true},
		{"from 3, no validator group keeps override", 3, ptr(200),
			&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{}}, ptr(200), true},
		{"from 3, no validator group keeps 0", 3, ptr(0),
			&tmproto.ConsensusParams{Abci: &tmproto.ABCIParams{}}, ptr(0), true},
		{"from 3, repeated v3 without validator group keeps", 3, ptr(200),
			&tmproto.ConsensusParams{Version: v3}, ptr(200), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := *DefaultConsensusParams()
			current.Version.ConsensusVersion = tc.version
			current.Validator.VotingPowerThreshold = tc.currentThreshold

			next := current.UpdateConsensusParams(tc.update)
			assert.Equal(t, tc.want, next.Validator.VotingPowerThreshold)
			if tc.update.Validator != nil {
				assert.Equal(t, keys, next.Validator.PubKeyTypes, "a present group replaces pub_key_types")
			}
			assert.Equal(t, tc.currentThreshold, current.Validator.VotingPowerThreshold, "the current params are not modified")
			if tc.valid {
				assert.NoError(t, next.ValidateConsensusParams())
				assert.NoError(t, current.ValidateUpdate(next))
			} else {
				assert.ErrorContains(t, next.ValidateConsensusParams(), "validator.threshold")
				assert.ErrorContains(t, current.ValidateUpdate(next), "validator.threshold")
			}
		})
	}
}

// From consensus version 3 each proposer liveness duration is merged on its
// own: an absent one keeps the value in force and a present 0 is set, which
// validation rejects. Below 3 an update naming either sets the pair from
// the update alone, so the other is derived again, as history was built.
func TestConsensusParamsUpdateProposerLivenessPair(t *testing.T) {
	dur := func(d time.Duration) *time.Duration { return &d }
	v3 := &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_3}
	v3Val := &tmproto.ValidatorParams{
		PubKeyTypes: valBLS12381,
		XVotingPowerThreshold: &tmproto.ValidatorParams_VotingPowerThreshold{
			VotingPowerThreshold: 0,
		},
	}
	const heartbeat, silence = 2 * time.Second, 10 * time.Second

	for _, tc := range []struct {
		name                       string
		version                    int32
		update                     *tmproto.ConsensusParams
		wantHeartbeat, wantSilence time.Duration
		valid                      bool
	}{
		{"from 3, heartbeat only keeps silence", 3,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: dur(3 * time.Second)}},
			3 * time.Second, silence, true},
		{"from 3, silence only keeps heartbeat", 3,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerSilence: dur(20 * time.Second)}},
			heartbeat, 20 * time.Second, true},
		{"from 3, both set", 3,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{
				ProposerHeartbeat: dur(3 * time.Second), ProposerSilence: dur(20 * time.Second)}},
			3 * time.Second, 20 * time.Second, true},
		{"from 3, neither keeps both", 3,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{Propose: dur(4 * time.Second)}},
			heartbeat, silence, true},
		{"from 3, present 0 heartbeat is rejected", 3,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: dur(0)}},
			0, silence, false},
		{"from 3, present 0 silence is rejected", 3,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerSilence: dur(0)}},
			heartbeat, 0, false},
		{"activating 3 from 2, absent keeps both", 2,
			&tmproto.ConsensusParams{Version: v3, Validator: v3Val},
			heartbeat, silence, true},
		{"activating 3 from 2, present 0 is rejected", 2,
			&tmproto.ConsensusParams{Version: v3, Validator: v3Val, Timeout: &tmproto.TimeoutParams{ProposerSilence: dur(0)}},
			heartbeat, 0, false},
		{"below 3, heartbeat only clears silence", 2,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: dur(3 * time.Second)}},
			3 * time.Second, 0, true},
		{"below 3, silence only clears heartbeat", 2,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerSilence: dur(20 * time.Second)}},
			0, 20 * time.Second, true},
		{"below 3, present 0 clears both", 2,
			&tmproto.ConsensusParams{Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: dur(0)}},
			0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := *DefaultConsensusParams()
			current.Version.ConsensusVersion = tc.version
			if current.Version.FullCommitmentEnabled() {
				var zero uint64
				current.Validator.VotingPowerThreshold = &zero
			}
			current.Timeout.ProposerHeartbeat, current.Timeout.ProposerSilence = heartbeat, silence

			next := current.UpdateConsensusParams(tc.update)
			assert.Equal(t, tc.wantHeartbeat, next.Timeout.ProposerHeartbeat)
			assert.Equal(t, tc.wantSilence, next.Timeout.ProposerSilence)
			if tc.valid {
				assert.NoError(t, next.ValidateConsensusParams())
				assert.NoError(t, current.ValidateUpdate(next))
			} else {
				assert.ErrorContains(t, next.ValidateConsensusParams(), "must be greater than 0")
				assert.ErrorContains(t, current.ValidateUpdate(next), "must be greater than 0")
			}
		})
	}

	// Even if a stored v3 state holds the pair unset, UpdateConsensusParams
	// fills in the values in force so the merged timeouts match an explicit
	// state, while raw v3 hashing itself rejects the unset pair.
	t.Run("from 3, an unset pair merges as the values in force", func(t *testing.T) {
		var zero uint64
		synced := *DefaultConsensusParams()
		synced.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
		synced.Validator.VotingPowerThreshold = &zero
		chain := synced
		inForce := chain.Timeout.TimeoutParamsOrDefaults()
		chain.Timeout.ProposerHeartbeat, chain.Timeout.ProposerSilence = inForce.ProposerHeartbeat, inForce.ProposerSilence
		require.ErrorContains(t, synced.ValidateConsensusParams(), "must be greater than 0")
		_, err := synced.Hash()
		require.Error(t, err, "v3 hashing rejects an unset proposer liveness pair")
		require.NoError(t, chain.ValidateConsensusParams())
		_, err = chain.Hash()
		require.NoError(t, err)

		for name, update := range map[string]*tmproto.ConsensusParams{
			"heartbeat only": {Timeout: &tmproto.TimeoutParams{ProposerHeartbeat: dur(500 * time.Millisecond)}},
			"other group":    {Abci: &tmproto.ABCIParams{RecheckTx: true}},
		} {
			t.Run(name, func(t *testing.T) {
				fromChain := chain.UpdateConsensusParams(update)
				fromSynced := synced.UpdateConsensusParams(update)
				require.NoError(t, fromSynced.ValidateConsensusParams())
				require.NoError(t, synced.ValidateUpdate(fromSynced))
				assert.Equal(t, fromChain.Timeout, fromSynced.Timeout)
				assert.Equal(t, fromChain.HashConsensusParams(), fromSynced.HashConsensusParams())
			})
		}
	})
}

// Different patches that reach the same state give equal params and hashes.
func TestConsensusParamsUpdateSameStateFromDifferentPatches(t *testing.T) {
	threshold := func(v uint64) *tmproto.ValidatorParams_VotingPowerThreshold {
		return &tmproto.ValidatorParams_VotingPowerThreshold{VotingPowerThreshold: v}
	}
	var zero uint64
	current := *DefaultConsensusParams()
	current.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	current.Validator.VotingPowerThreshold = &zero
	current.Timeout.ProposerHeartbeat = time.Second
	current.Timeout.ProposerSilence = 5 * time.Second

	direct := current.UpdateConsensusParams(&tmproto.ConsensusParams{
		Validator: &tmproto.ValidatorParams{PubKeyTypes: valBLS12381, XVotingPowerThreshold: threshold(150)},
		Block:     &tmproto.BlockParams{MaxBytes: 2_000_000, MaxGas: 30},
	})
	stepwise := current.UpdateConsensusParams(&tmproto.ConsensusParams{
		Validator: &tmproto.ValidatorParams{PubKeyTypes: valBLS12381, XVotingPowerThreshold: threshold(300)},
	}).UpdateConsensusParams(&tmproto.ConsensusParams{
		Block: &tmproto.BlockParams{MaxBytes: 2_000_000, MaxGas: 30},
	}).UpdateConsensusParams(&tmproto.ConsensusParams{
		Validator: &tmproto.ValidatorParams{PubKeyTypes: valBLS12381, XVotingPowerThreshold: threshold(150)},
		Version:   &tmproto.VersionParams{ConsensusVersion: tmproto.VersionParams_CONSENSUS_VERSION_3},
	})

	require.NoError(t, direct.ValidateConsensusParams())
	require.NoError(t, stepwise.ValidateConsensusParams())
	assert.True(t, direct.Equals(&stepwise))
	assert.Equal(t, direct.HashConsensusParams(), stepwise.HashConsensusParams())
	assert.Equal(t, direct.ToProto(), stepwise.ToProto())
}

// Legacy hashes are part of signed history: blocks at consensus versions 0 to 2
// must keep the ConsensusHash and NextConsensusHash they were signed with.
func TestConsensusParamsHashLegacyPinned(t *testing.T) {
	for _, tc := range []struct {
		version            int32
		maxGas             int64
		heartbeat, silence time.Duration
		want               string
	}{
		{0, -1, 0, 0, "048091BC7DDC283F77BFBF91D73C44DA58C3DF8A9CBC867405D8B7F3DAADA22F"},
		{0, 0, 0, 0, "C71A56D05AC1E2D0A0D213753AEB9E5A3BB0D26124536188A753823EDBD344FA"},
		{1, -1, 0, 0, "A76B047F0080C631C7411DB86BE5F7612704460CEDC4725103558A27DF947DF5"},
		{1, 1000, 3 * time.Second, 20 * time.Second, "8D0FD18357939EBB40307DAF725E8ED5450E1E5200405E0DC2BB9E01E9DBC06F"},
		{2, -1, 0, 0, "554DF4E132640EA49F8253F353621B335751AA480B463F04C2127CF742A9BCBC"},
		{2, -1, 2 * time.Second, 10 * time.Second, "9FE27F5C6602985239E97C9A2FC72D4E05CAC1E556E40666186C515822F1923E"},
		{2, 0, 10 * time.Second, 0, "659C2B98D9AA67FB5B8A182572A779DF3BD292DC71996693345A9EDF0F3127D2"},
	} {
		params := *DefaultConsensusParams()
		params.Version.ConsensusVersion = tc.version
		params.Block.MaxGas = tc.maxGas
		params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = tc.heartbeat, tc.silence
		assert.Equal(t, tc.want, params.HashConsensusParams().String(),
			"version %d, max gas %d, heartbeat %v, silence %v", tc.version, tc.maxGas, tc.heartbeat, tc.silence)
	}
}
