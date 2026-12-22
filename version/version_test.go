package version

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The release process bumps TMVersionDefault; the RPC OpenAPI document must
// advertise the same version.
func TestOpenAPIVersionMatchesTMVersionDefault(t *testing.T) {
	spec, err := os.ReadFile(filepath.Join("..", "rpc", "openapi", "openapi.yaml"))
	require.NoError(t, err)

	want := "\n  version: " + strconv.Quote(TMVersionDefault) + "\n"
	require.Contains(t, string(spec), want,
		"rpc/openapi/openapi.yaml info.version must be %q", TMVersionDefault)
}

func TestProtocolVersions(t *testing.T) {
	// Removing VersionParams.app_version and redefining RequestPrepareProposal.version.app
	// raise ABCISemVer. The v2.1 networking changes raise P2PProtocol.
	assert.Equal(t, "2.0.0", ABCISemVer)
	assert.Equal(t, ABCISemVer, ABCIVersion)
	assert.Equal(t, uint64(12), P2PProtocol)
	assert.Equal(t, uint64(14), BlockProtocol)
}
