package selectproposer_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	selectproposer "github.com/dashpay/tenderdash/internal/consensus/versioned/selectproposer"
	"github.com/dashpay/tenderdash/types"
)

// Every consensus version that consensus params validation accepts has a
// proposer selector, and the first version past that range has none, so the
// validator and the selector cannot drift apart.
func TestNewProposerSelectorCoversValidatedVersions(t *testing.T) {
	vset, _ := types.RandValidatorSet(4)
	for v := int32(-1); v <= types.MaxConsensusVersion+1; v++ {
		t.Run(strconv.Itoa(int(v)), func(t *testing.T) {
			cp := *types.DefaultConsensusParams()
			cp.Version.ConsensusVersion = v
			validErr := cp.ValidateConsensusParams()
			_, selErr := selectproposer.NewProposerSelector(cp, vset.Copy(), 1, 0, nil, nil)
			if v < 0 || v > types.MaxConsensusVersion {
				assert.Error(t, validErr)
				assert.Error(t, selErr)
				return
			}
			require.NoError(t, validErr)
			assert.NoError(t, selErr)
		})
	}
}
