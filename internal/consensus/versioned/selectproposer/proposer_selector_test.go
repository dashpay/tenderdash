package selectproposer_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	selectproposer "github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

// Every consensus version that consensus params validation accepts has a
// proposer selector, and the first version past that range has none, so the
// validator and the selector cannot drift apart. Version 3 has a selector
// before its release, so the range is checked with it enabled.
func TestNewProposerSelectorCoversValidatedVersions(t *testing.T) {
	maxVersion := int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	types.SetMaxConsensusVersionForTesting(t, maxVersion)
	vset, _ := types.RandValidatorSet(4)
	for v := int32(-1); v <= maxVersion+1; v++ {
		t.Run(strconv.Itoa(int(v)), func(t *testing.T) {
			cp := *types.DefaultConsensusParams()
			cp.Version.ConsensusVersion = v
			if cp.Version.FullCommitmentEnabled() {
				var zero uint64
				cp.Validator.VotingPowerThreshold = &zero
				cp.Timeout.ProposerHeartbeat = time.Second
				cp.Timeout.ProposerSilence = 5 * time.Second
			}
			validErr := cp.ValidateConsensusParams()
			_, selErr := selectproposer.NewProposerSelector(cp, vset.Copy(), 1, 0, nil, nil)
			if v < 0 || v > maxVersion {
				assert.Error(t, validErr)
				assert.Error(t, selErr)
				return
			}
			require.NoError(t, validErr)
			assert.NoError(t, selErr)
		})
	}
}

// Version 3 keeps the proposer selection of versions 1 and 2.
func TestNewProposerSelectorVersion3SelectsLikeVersion2(t *testing.T) {
	vset, _ := types.RandValidatorSet(4)
	selector := func(v tmproto.VersionParams_ConsensusVersion) selectproposer.ProposerSelector {
		cp := *types.DefaultConsensusParams()
		cp.Version.ConsensusVersion = int32(v)
		sel, err := selectproposer.NewProposerSelector(cp, vset.Copy(), 1, 0, nil, nil)
		require.NoError(t, err)
		return sel
	}
	v2 := selector(tmproto.VersionParams_CONSENSUS_VERSION_2)
	v3 := selector(tmproto.VersionParams_CONSENSUS_VERSION_3)
	assert.IsType(t, v2, v3)
	for round := int32(0); round < 8; round++ {
		assert.Equal(t, v2.MustGetProposer(1, round).ProTxHash, v3.MustGetProposer(1, round).ProTxHash, "round %d", round)
	}
}
