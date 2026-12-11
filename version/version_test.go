package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProtocolVersions(t *testing.T) {
	// ABCISemVer is raised for CONSENSUS_VERSION_3 (1.6.0 proposed);
	// P2PProtocol and BlockProtocol stay unchanged.
	assert.Equal(t, "1.6.0", ABCISemVer)
	assert.Equal(t, ABCISemVer, ABCIVersion)
	assert.Equal(t, uint64(11), P2PProtocol)
	assert.Equal(t, uint64(14), BlockProtocol)
}
