package node

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/libs/log"
)

// TestBlockExecutorOptionsSidecarPruning checks that the block executor of a
// node prunes sidecars only when sidecar-pruning is set, with its
// sidecar-retention.
func TestBlockExecutorOptionsSidecarPruning(t *testing.T) {
	newExecutor := func(cfg *config.Config) *sm.BlockExecutor {
		opts := blockExecutorOptions(cfg, log.NewNopLogger(), sm.NopMetrics())
		return sm.NewBlockExecutor(nil, nil, nil, nil, nil, nil, opts...)
	}

	cfg := config.DefaultConfig()
	cfg.SidecarRetention = 7
	enabled, _ := newExecutor(cfg).SidecarPruning()
	require.False(t, enabled, "sidecar-retention alone does not turn pruning on")

	enabled, _ = newExecutor(config.DefaultConfig()).SidecarPruning()
	require.False(t, enabled, "sidecar pruning is off by default")

	cfg.SidecarPruning = true
	enabled, retention := newExecutor(cfg).SidecarPruning()
	require.True(t, enabled)
	require.EqualValues(t, 7, retention)
}
