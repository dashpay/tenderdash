package proxy

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dashpay/tenderdash/version"
)

func TestRequestInfoVersions(t *testing.T) {
	assert.Equal(t, "2.0.0", RequestInfo.AbciVersion)
	assert.Equal(t, version.ABCIVersion, RequestInfo.AbciVersion)
	assert.Equal(t, uint64(12), RequestInfo.P2PVersion)
	assert.Equal(t, uint64(14), RequestInfo.BlockVersion)
}
