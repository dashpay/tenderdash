package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

// The override is process-wide, so a parallel test cannot raise it: the call
// panics before the limit changes.
func TestSetMaxConsensusVersionForTestingRefusesParallelTests(t *testing.T) {
	t.Parallel()
	v3 := int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	assert.Panics(t, func() { SetMaxConsensusVersionForTesting(t, v3) })
	require.Equal(t, MaxConsensusVersion, maxConsensusVersion(), "a refused call leaves the production limit")
}
