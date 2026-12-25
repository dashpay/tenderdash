package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

// consensusParamsVectorsFile holds the cross-language HashedParamsV2 vectors.
const consensusParamsVectorsFile = "../spec/consensus/consensus-params-commitment-vectors.json"

const consensusVersion3 = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)

// fullParams returns valid FULL params with every snapshot field set to a
// non-zero value, so a mutation of any of them is visible.
func fullParams() ConsensusParams {
	threshold := uint64(150)
	return ConsensusParams{
		Block:     BlockParams{MaxBytes: 2_000_000, MaxGas: 30, MaxWitnessBytes: 500_000, WitnessRetention: 1000},
		Evidence:  EvidenceParams{MaxAgeNumBlocks: 100, MaxAgeDuration: time.Hour, MaxBytes: 1000},
		Validator: ValidatorParams{PubKeyTypes: []string{ABCIPubKeyTypeBLS12381, ABCIPubKeyTypeEd25519}, VotingPowerThreshold: &threshold},
		Version:   VersionParams{ConsensusVersion: consensusVersion3},
		Synchrony: SynchronyParams{Precision: time.Second, MessageDelay: 2 * time.Second},
		Timeout: TimeoutParams{
			Propose: 3 * time.Second, ProposeDelta: 4 * time.Second, Vote: 5 * time.Second, VoteDelta: 6 * time.Second,
			ProposerHeartbeat: 7 * time.Second, ProposerSilence: 40 * time.Second,
		},
		ABCI: ABCIParams{RecheckTx: true},
	}
}

func fullHashOf(t *testing.T, params ConsensusParams) []byte {
	t.Helper()
	hash, err := params.fullHash()
	require.NoError(t, err)
	return hash
}

// The consensus version of the params selects the hash rule: legacy below 3,
// the domain-separated hash of the canonical snapshot at 3, none otherwise.
func TestConsensusParamsHashSelectsRuleByVersion(t *testing.T) {
	params := fullParams()
	for _, version := range []int32{0, 1, 2} {
		params.Version.ConsensusVersion = version
		hash, err := params.Hash()
		require.NoError(t, err)
		legacy, err := params.legacyHash()
		require.NoError(t, err)
		assert.Equal(t, legacy, hash, "version %d", version)
	}

	params.Version.ConsensusVersion = consensusVersion3
	encoding, err := params.encodeHashedParamsV2()
	require.NoError(t, err)
	want := sha256.Sum256(append([]byte("tenderdash/consensus-params/v2\x00"), encoding...))
	hash, err := params.Hash()
	require.NoError(t, err)
	assert.Equal(t, want[:], []byte(hash))
	assert.Equal(t, hash, params.HashConsensusParams())
	legacy, err := params.legacyHash()
	require.NoError(t, err)
	assert.NotEqual(t, legacy, hash)

	for _, version := range []int32{-1, MaxConsensusVersion + 1, math.MaxInt32} {
		params.Version.ConsensusVersion = version
		_, err := params.Hash()
		assert.ErrorContains(t, err, "no consensus params hash rule", "version %d", version)
		assert.Panics(t, func() { params.HashConsensusParams() }, "version %d", version)
	}
}

// The snapshot of FULL params only; the domain never applies to legacy params.
func TestHashedParamsV2RejectsLegacyParams(t *testing.T) {
	params := fullParams()
	for _, version := range []int32{-1, 0, 1, 2} {
		params.Version.ConsensusVersion = version
		_, err := params.encodeHashedParamsV2()
		assert.Error(t, err, "version %d", version)
	}
}

// Expected bytes are derived by hand from the wire format, not from the
// generated marshaler.
func TestHashedParamsV2CanonicalBytes(t *testing.T) {
	threshold := uint64(150)
	params := ConsensusParams{
		Block:     BlockParams{MaxBytes: 1, MaxGas: -1, WitnessRetention: 1},
		Evidence:  EvidenceParams{MaxAgeNumBlocks: 2, MaxAgeDuration: 3},
		Validator: ValidatorParams{PubKeyTypes: []string{ABCIPubKeyTypeBLS12381, ABCIPubKeyTypeEd25519}, VotingPowerThreshold: &threshold},
		Version:   VersionParams{ConsensusVersion: consensusVersion3},
		Synchrony: SynchronyParams{MessageDelay: 4, Precision: 5},
		Timeout:   TimeoutParams{Propose: 6, ProposeDelta: 7, Vote: 8, VoteDelta: 9, ProposerHeartbeat: 10, ProposerSilence: 300},
		ABCI:      ABCIParams{RecheckTx: true},
	}
	want := "0803" + // consensus_version 3
		"1001" + // block_max_bytes 1
		"18ffffffffffffffffff01" + // block_max_gas -1: two's complement, ten bytes, no zigzag
		"2002" + "2803" + // evidence age; evidence_max_bytes 0 omitted
		"3a08" + hex.EncodeToString([]byte("bls12381")) + "3a07" + hex.EncodeToString([]byte("ed25519")) +
		"409601" + // positive threshold 150
		"4804" + "5005" + "5806" + "6007" + "6808" + "7009" +
		"7801" + // recheck_tx true
		"80010a" + "8801ac02" + // proposer heartbeat 10 ns, silence 300 ns
		"980101" // block_max_witness_bytes 0 omitted; retention 1

	got, err := params.encodeHashedParamsV2()
	require.NoError(t, err)
	assert.Equal(t, want, hex.EncodeToString(got))

	t.Run("zero values, false and zero or nil threshold are omitted", func(t *testing.T) {
		zero := uint64(0)
		want := "0803" + "1001" + "2002" + "2803" +
			"3a08" + hex.EncodeToString([]byte("bls12381")) + "3a07" + hex.EncodeToString([]byte("ed25519")) +
			"4804" + "5005" + "5806" + "6007" + "6808" + "7009" + "80010a" + "8801ac02"

		paramsZero := params
		paramsZero.Block = BlockParams{MaxBytes: 1}
		paramsZero.Validator.VotingPowerThreshold = &zero
		paramsZero.ABCI.RecheckTx = false
		gotZero, err := paramsZero.encodeHashedParamsV2()
		require.NoError(t, err)
		assert.Equal(t, want, hex.EncodeToString(gotZero))

		paramsNil := paramsZero
		paramsNil.Validator.VotingPowerThreshold = nil
		gotNil, err := paramsNil.encodeHashedParamsV2()
		require.NoError(t, err)
		assert.Equal(t, gotZero, gotNil)
		assert.Equal(t, fullHashOf(t, paramsZero), fullHashOf(t, paramsNil))
	})

	t.Run("duration boundaries", func(t *testing.T) {
		params := params
		params.Evidence.MaxAgeDuration = time.Duration(math.MaxInt64)
		params.Synchrony.MessageDelay = time.Nanosecond
		snapshot, err := params.hashedParamsV2()
		require.NoError(t, err)
		assert.EqualValues(t, math.MaxInt64, snapshot.EvidenceMaxAgeDurationNs)
		assert.EqualValues(t, 1, snapshot.SynchronyMessageDelayNs)
		got, err := params.encodeHashedParamsV2()
		require.NoError(t, err)
		assert.Contains(t, hex.EncodeToString(got), "28ffffffffffffffff7f")
		assert.Contains(t, hex.EncodeToString(got), "4801")
	})
}

// Every parameter of ConsensusParams is in the snapshot: changing any effective
// value changes the full hash.
func TestHashedParamsV2CoversEveryParameter(t *testing.T) {
	type mutation struct {
		name   string
		mutate func(*ConsensusParams)
	}
	ptr := func(v uint64) *uint64 { return &v }
	mutations := map[string][]mutation{
		"Block.MaxBytes":           {{"", func(p *ConsensusParams) { p.Block.MaxBytes++ }}},
		"Block.MaxGas":             {{"", func(p *ConsensusParams) { p.Block.MaxGas = -1 }}},
		"Block.MaxWitnessBytes":    {{"", func(p *ConsensusParams) { p.Block.MaxWitnessBytes = 0 }}},
		"Block.WitnessRetention":   {{"", func(p *ConsensusParams) { p.Block.WitnessRetention++ }}},
		"Evidence.MaxAgeNumBlocks": {{"", func(p *ConsensusParams) { p.Evidence.MaxAgeNumBlocks++ }}},
		"Evidence.MaxAgeDuration":  {{"", func(p *ConsensusParams) { p.Evidence.MaxAgeDuration++ }}},
		"Evidence.MaxBytes":        {{"", func(p *ConsensusParams) { p.Evidence.MaxBytes = 0 }}},
		"Validator.PubKeyTypes": {
			{"element", func(p *ConsensusParams) {
				p.Validator.PubKeyTypes = []string{ABCIPubKeyTypeBLS12381, ABCIPubKeyTypeSecp256k1}
			}},
			{"order", func(p *ConsensusParams) {
				p.Validator.PubKeyTypes = []string{ABCIPubKeyTypeEd25519, ABCIPubKeyTypeBLS12381}
			}},
			{"removed", func(p *ConsensusParams) { p.Validator.PubKeyTypes = []string{ABCIPubKeyTypeBLS12381} }},
			{"duplicated", func(p *ConsensusParams) {
				p.Validator.PubKeyTypes = []string{ABCIPubKeyTypeBLS12381, ABCIPubKeyTypeEd25519, ABCIPubKeyTypeEd25519}
			}},
		},
		"Validator.VotingPowerThreshold": {
			{"zero", func(p *ConsensusParams) { p.Validator.VotingPowerThreshold = ptr(0) }},
			{"other positive", func(p *ConsensusParams) { p.Validator.VotingPowerThreshold = ptr(151) }},
		},
		"Version.ConsensusVersion":  {{"", func(p *ConsensusParams) { p.Version.ConsensusVersion = 4 }}},
		"Synchrony.Precision":       {{"", func(p *ConsensusParams) { p.Synchrony.Precision++ }}},
		"Synchrony.MessageDelay":    {{"", func(p *ConsensusParams) { p.Synchrony.MessageDelay++ }}},
		"Timeout.Propose":           {{"", func(p *ConsensusParams) { p.Timeout.Propose++ }}},
		"Timeout.ProposeDelta":      {{"", func(p *ConsensusParams) { p.Timeout.ProposeDelta++ }}},
		"Timeout.Vote":              {{"", func(p *ConsensusParams) { p.Timeout.Vote++ }}},
		"Timeout.VoteDelta":         {{"", func(p *ConsensusParams) { p.Timeout.VoteDelta++ }}},
		"Timeout.ProposerHeartbeat": {{"", func(p *ConsensusParams) { p.Timeout.ProposerHeartbeat++ }}},
		"Timeout.ProposerSilence":   {{"", func(p *ConsensusParams) { p.Timeout.ProposerSilence++ }}},
		"ABCI.RecheckTx":            {{"", func(p *ConsensusParams) { p.ABCI.RecheckTx = false }}},
	}

	// A parameter added to ConsensusParams must be added to the snapshot.
	groups := reflect.TypeOf(ConsensusParams{})
	fields := 0
	for i := 0; i < groups.NumField(); i++ {
		group := groups.Field(i)
		for j := 0; j < group.Type.NumField(); j++ {
			name := group.Name + "." + group.Type.Field(j).Name
			assert.Contains(t, mutations, name, "parameter %s is not covered by the snapshot", name)
			fields++
		}
	}
	assert.Len(t, mutations, fields)

	base := fullParams()
	baseHash := fullHashOf(t, base)
	seen := map[string]string{hex.EncodeToString(baseHash): "base"}
	for field, cases := range mutations {
		for _, m := range cases {
			name := field + " " + m.name
			params := fullParams()
			m.mutate(&params)
			hash := hex.EncodeToString(fullHashOf(t, params))
			if prev, ok := seen[hash]; ok {
				t.Errorf("%s hashes like %s", name, prev)
			}
			seen[hash] = name
			assert.Equal(t, baseHash, fullHashOf(t, base), "hashing must not modify the params")
		}
	}
}

// Value 0 for validator_voting_power_threshold uses the quorum default and
// omits tag 8; nil and explicit 0 hash identically, while positive values are
// encoded normally and an explicit zero varint is non-canonical.
func TestHashedParamsV2ThresholdZeroAndNil(t *testing.T) {
	ptr := func(v uint64) *uint64 { return &v }
	withThreshold := func(threshold *uint64) ([]byte, []byte) {
		params := fullParams()
		params.Validator.VotingPowerThreshold = threshold
		encoding, err := params.encodeHashedParamsV2()
		require.NoError(t, err)
		hash, err := params.Hash()
		require.NoError(t, err)
		return encoding, hash
	}

	encNil, hashNil := withThreshold(nil)
	encZero, hashZero := withThreshold(ptr(0))
	assert.Equal(t, encNil, encZero, "nil and explicit 0 must encode identically")
	assert.Equal(t, hashNil, hashZero, "nil and explicit 0 must hash identically")

	encOne, hashOne := withThreshold(ptr(1))
	assert.NotEqual(t, hashZero, hashOne)
	assert.Contains(t, hex.EncodeToString(encOne), "4001")

	encMax, hashMax := withThreshold(ptr(math.MaxUint64))
	assert.NotEqual(t, hashOne, hashMax)
	assert.Contains(t, hex.EncodeToString(encMax), "40ffffffffffffffffff01")

	_, err := decodeCanonicalHashedParamsV2([]byte{0x08, 0x03, 0x40, 0x00})
	assert.Error(t, err, "explicit zero threshold varint must be rejected as non-canonical")
}

// FULL params must explicitly supply positive proposer liveness timeouts:
// v3 hashing rejects zero or negative values instead of applying v2 derivation,
// and encodes positive raw values directly.
func TestHashedParamsV2ProposerLivenessPair(t *testing.T) {
	for _, tc := range []struct {
		name               string
		heartbeat, silence time.Duration
	}{
		{"both zero", 0, 0},
		{"silence zero", 10 * time.Second, 0},
		{"heartbeat zero", 0, time.Second},
		{"heartbeat negative", -time.Second, 5 * time.Second},
		{"silence negative", time.Second, -5 * time.Second},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			params := fullParams()
			params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = tc.heartbeat, tc.silence
			_, err := params.encodeHashedParamsV2()
			assert.ErrorContains(t, err, "must be greater than 0")
			_, err = params.Hash()
			assert.ErrorContains(t, err, "must be greater than 0")
			assert.Panics(t, func() { params.HashConsensusParams() })
		})
	}

	t.Run("encodes positive raw values directly", func(t *testing.T) {
		params := fullParams()
		params.Timeout.ProposerHeartbeat, params.Timeout.ProposerSilence = 2*time.Second, 9*time.Second
		snapshot, err := params.hashedParamsV2()
		require.NoError(t, err)
		assert.Equal(t, (2 * time.Second).Nanoseconds(), snapshot.TimeoutProposerHeartbeatNs)
		assert.Equal(t, (9 * time.Second).Nanoseconds(), snapshot.TimeoutProposerSilenceNs)

		other := params
		other.Timeout.ProposerSilence = 10 * time.Second
		assert.NotEqual(t, fullHashOf(t, params), fullHashOf(t, other))
	})
}

// Strings are committed as their exact UTF-8 bytes; anything else is refused.
func TestHashedParamsV2Strings(t *testing.T) {
	params := fullParams()
	params.Validator.PubKeyTypes = []string{"é"} // precomposed
	nfc := fullHashOf(t, params)
	params.Validator.PubKeyTypes = []string{"é"} // decomposed
	assert.NotEqual(t, nfc, fullHashOf(t, params), "no Unicode normalization")

	params.Validator.PubKeyTypes = []string{ABCIPubKeyTypeBLS12381, ""}
	encoding, err := params.encodeHashedParamsV2()
	require.NoError(t, err)
	assert.Contains(t, hex.EncodeToString(encoding), "3a00", "an empty entry is retained")

	params.Validator.PubKeyTypes = []string{ABCIPubKeyTypeBLS12381, "bls\xff"}
	_, err = params.Hash()
	assert.ErrorContains(t, err, "UTF-8")
}

// decodeCanonicalHashedParamsV2 is the wire-level reference decoder for the
// vectors: it checks canonical protobuf encoding, consensus version 3, and
// UTF-8 validity, independently of raw ConsensusParams validation.
func decodeCanonicalHashedParamsV2(bz []byte) (*tmproto.HashedParamsV2, error) {
	var snapshot tmproto.HashedParamsV2
	if err := snapshot.Unmarshal(bz); err != nil {
		return nil, err
	}
	if snapshot.ConsensusVersion != consensusVersion3 {
		return nil, fmt.Errorf("unsupported consensus version %d", snapshot.ConsensusVersion)
	}
	for _, s := range snapshot.ValidatorPubKeyTypes {
		if !utf8.ValidString(s) {
			return nil, errors.New("invalid UTF-8")
		}
	}
	canonical, err := snapshot.Marshal()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, bz) {
		return nil, errors.New("not the canonical encoding")
	}
	return &snapshot, nil
}

type consensusParamsVectors struct {
	Valid []struct {
		Name     string          `json:"name"`
		Params   json.RawMessage `json:"params"`
		Encoding string          `json:"encoding"`
		Hash     string          `json:"hash"`
	} `json:"valid"`
	InvalidParams []struct {
		Name   string          `json:"name"`
		Params json.RawMessage `json:"params"`
		Reason string          `json:"reason"`
	} `json:"invalid_params"`
	Invalid []struct {
		Name     string `json:"name"`
		Encoding string `json:"encoding"`
	} `json:"invalid"`
}

func TestHashedParamsV2Vectors(t *testing.T) {
	bz, err := os.ReadFile(consensusParamsVectorsFile)
	require.NoError(t, err)
	var vectors consensusParamsVectors
	require.NoError(t, json.Unmarshal(bz, &vectors))
	require.NotEmpty(t, vectors.Valid)
	require.NotEmpty(t, vectors.InvalidParams)
	require.NotEmpty(t, vectors.Invalid)

	for _, v := range vectors.Valid {
		t.Run(v.Name, func(t *testing.T) {
			var params ConsensusParams
			require.NoError(t, json.Unmarshal(v.Params, &params))
			encoding, err := params.encodeHashedParamsV2()
			require.NoError(t, err)
			assert.Equal(t, v.Encoding, hex.EncodeToString(encoding))
			hash, err := params.Hash()
			require.NoError(t, err)
			assert.Equal(t, v.Hash, hex.EncodeToString(hash))

			_, err = decodeCanonicalHashedParamsV2(encoding)
			assert.NoError(t, err)
		})
	}
	for _, v := range vectors.InvalidParams {
		t.Run("invalid_params/"+v.Name, func(t *testing.T) {
			var params ConsensusParams
			require.NoError(t, json.Unmarshal(v.Params, &params))
			_, err := params.encodeHashedParamsV2()
			assert.Error(t, err)
			_, err = params.Hash()
			assert.Error(t, err)
		})
	}
	for _, v := range vectors.Invalid {
		t.Run("invalid/"+v.Name, func(t *testing.T) {
			encoding, err := hex.DecodeString(v.Encoding)
			require.NoError(t, err)
			_, err = decodeCanonicalHashedParamsV2(encoding)
			assert.Error(t, err)
		})
	}
}
