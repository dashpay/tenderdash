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
	if maxDefined > MaxConsensusVersion {
		SetMaxConsensusVersionForTesting(t, maxDefined)
	}

	accepted := 0
	for v := int32(-1); v <= maxDefined+1; v++ {
		params := *DefaultConsensusParams()
		params.Version.ConsensusVersion = v
		if params.Version.FullCommitmentEnabled() {
			zero := uint64(0)
			params.Validator.VotingPowerThreshold = &zero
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

	for _, v := range vectors.Valid {
		dec := json.NewDecoder(bytes.NewReader(v.Params))
		dec.DisallowUnknownFields()
		var params ConsensusParams
		assert.NoError(t, dec.Decode(&params), v.Name)
		assert.EqualValues(t, tmproto.VersionParams_CONSENSUS_VERSION_3, params.Version.ConsensusVersion, v.Name)
		assert.NotNil(t, params.Validator.VotingPowerThreshold, "%s must explicitly state validator.threshold", v.Name)
	}
}
