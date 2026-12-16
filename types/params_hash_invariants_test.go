package types

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

// HashConsensusParams panics on an error, so every consensus version that
// validation can accept must have a hash rule. Defining a new version without
// one fails here, whatever MaxConsensusVersion is.
func TestConsensusParamsValidatedVersionsHaveHashRule(t *testing.T) {
	maxDefined := int32(math.MinInt32)
	for v := range tmproto.VersionParams_ConsensusVersion_name {
		maxDefined = max(maxDefined, v)
	}
	require.Equal(t, maxDefined, MaxConsensusVersion, "MaxConsensusVersion should match highest defined version")

	accepted := 0
	for v := int32(-1); v <= maxDefined+1; v++ {
		params := *DefaultConsensusParams()
		params.Version.ConsensusVersion = v
		if params.Version.FullCommitmentEnabled() {
			zero := uint64(0)
			params.Validator.VotingPowerThreshold = &zero
			params.Timeout.ProposerHeartbeat = defaultProposerHeartbeat
			params.Timeout.ProposerSilence = defaultProposerSilence
		}
		if params.ValidateConsensusParams() != nil {
			continue
		}
		accepted++
		_, err := params.Hash()
		assert.NoError(t, err, "validated consensus version %d has no hash rule", v)
		assert.NotPanics(t, func() { params.HashConsensusParams() }, "version %d", v)
	}
	assert.EqualValues(t, maxDefined+1, accepted, "validation accepts exactly the defined versions 0..%d", maxDefined)
}

// The params of each vector use only the JSON field names of ConsensusParams,
// so another implementation reading the same names hashes the same values: a
// misspelled name would be dropped silently by the Go decoder alone.
func TestHashedParamsV2VectorsUseKnownFieldNames(t *testing.T) {
	bz, err := os.ReadFile(consensusParamsVectorsFile)
	require.NoError(t, err)
	var vectors consensusParamsVectors
	require.NoError(t, json.Unmarshal(bz, &vectors))
	require.NotEmpty(t, vectors.Valid)
	require.NotEmpty(t, vectors.InvalidParams)

	rawTimeoutFields := func(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
		t.Helper()
		var doc struct {
			Timeout map[string]json.RawMessage `json:"timeout"`
		}
		require.NoError(t, json.Unmarshal(raw, &doc))
		return doc.Timeout
	}

	for _, v := range vectors.Valid {
		dec := json.NewDecoder(bytes.NewReader(v.Params))
		dec.DisallowUnknownFields()
		var params ConsensusParams
		assert.NoError(t, dec.Decode(&params), v.Name)
		assert.EqualValues(t, tmproto.VersionParams_CONSENSUS_VERSION_3, params.Version.ConsensusVersion, v.Name)
		assert.NotNil(t, params.Validator.VotingPowerThreshold, "%s must explicitly state validator.threshold", v.Name)
		assert.Positive(t, params.Timeout.ProposerHeartbeat, "%s must explicitly state positive timeout.proposer_heartbeat", v.Name)
		assert.Positive(t, params.Timeout.ProposerSilence, "%s must explicitly state positive timeout.proposer_silence", v.Name)
		timeoutFields := rawTimeoutFields(t, v.Params)
		assert.Contains(t, timeoutFields, "proposer_heartbeat", "%s must include timeout.proposer_heartbeat in JSON", v.Name)
		assert.Contains(t, timeoutFields, "proposer_silence", "%s must include timeout.proposer_silence in JSON", v.Name)
	}

	var sawOmittedHeartbeat, sawOmittedSilence, sawZeroHeartbeat, sawZeroSilence bool
	for _, v := range vectors.InvalidParams {
		dec := json.NewDecoder(bytes.NewReader(v.Params))
		dec.DisallowUnknownFields()
		var params ConsensusParams
		assert.NoError(t, dec.Decode(&params), v.Name)
		assert.EqualValues(t, tmproto.VersionParams_CONSENSUS_VERSION_3, params.Version.ConsensusVersion, v.Name)
		assert.NotNil(t, params.Validator.VotingPowerThreshold, "%s must explicitly state validator.threshold", v.Name)
		assert.NotEmpty(t, v.Reason, "%s must explain why the raw params are invalid", v.Name)

		timeoutFields := rawTimeoutFields(t, v.Params)
		if _, ok := timeoutFields["proposer_heartbeat"]; !ok {
			sawOmittedHeartbeat = true
		} else if params.Timeout.ProposerHeartbeat == 0 {
			sawZeroHeartbeat = true
		}
		if _, ok := timeoutFields["proposer_silence"]; !ok {
			sawOmittedSilence = true
		} else if params.Timeout.ProposerSilence == 0 {
			sawZeroSilence = true
		}
	}
	assert.True(t, sawOmittedHeartbeat, "invalid_params must cover actual omission of timeout.proposer_heartbeat")
	assert.True(t, sawOmittedSilence, "invalid_params must cover actual omission of timeout.proposer_silence")
	assert.True(t, sawZeroHeartbeat, "invalid_params must cover explicit zero timeout.proposer_heartbeat")
	assert.True(t, sawZeroSilence, "invalid_params must cover explicit zero timeout.proposer_silence")
}
