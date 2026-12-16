package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/internal/state/mocks"
	"github.com/dashpay/tenderdash/types"
)

// fakeStateSyncMetricer is a statesync.Metricer stub with fixed values.
type fakeStateSyncMetricer struct{}

func (fakeStateSyncMetricer) TotalSnapshots() int64              { return 2 }
func (fakeStateSyncMetricer) ChunkProcessAvgTime() time.Duration { return 5 * time.Second }
func (fakeStateSyncMetricer) SnapshotHeight() int64              { return 7 }
func (fakeStateSyncMetricer) SnapshotChunksCount() int64         { return 3 }
func (fakeStateSyncMetricer) BackFilledBlocks() int64            { return 5 }
func (fakeStateSyncMetricer) BackFillBlocksTotal() int64         { return 6 }

// TestStatusStateSyncMetrics verifies that /status copies the state-sync
// metrics from the wired Metricer into sync_info.
func TestStatusStateSyncMetrics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	blockStore := mocks.NewBlockStore(t)
	blockStore.On("LoadBaseMeta").Return(nil)
	blockStore.On("Height").Return(int64(0))

	proxyApp := clientmocks.NewClient(t)
	proxyApp.On("Info", mock.Anything, mock.Anything).Return(nil, errors.New("no app"))

	env := &Environment{
		BlockStore:        blockStore,
		ProxyApp:          proxyApp,
		StateSyncMetricer: fakeStateSyncMetricer{},
	}

	status, err := env.Status(ctx)
	require.NoError(t, err)

	require.Equal(t, int64(2), status.SyncInfo.TotalSnapshots)
	require.Equal(t, 5*time.Second, status.SyncInfo.ChunkProcessAvgTime)
	require.Equal(t, int64(7), status.SyncInfo.SnapshotHeight)
	require.Equal(t, int64(3), status.SyncInfo.SnapshotChunksCount)
	require.Equal(t, int64(5), status.SyncInfo.BackFilledBlocks)
	require.Equal(t, int64(6), status.SyncInfo.BackFillBlocksTotal)
}

// TestStatusLatestAppVersion verifies that /status reports the application
// version of the latest stored block header, and 0 before the first block.
func TestStatusLatestAppVersion(t *testing.T) {
	testCases := []struct {
		name   string
		height int64
		want   uint64
	}{
		{name: "latest block", height: 5, want: 7},
		{name: "no blocks", height: 0, want: 0},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			blockStore := mocks.NewBlockStore(t)
			blockStore.On("LoadBaseMeta").Return(nil)
			blockStore.On("Height").Return(tc.height)
			if tc.height > 0 {
				meta := &types.BlockMeta{Header: types.Header{Height: tc.height}}
				meta.Header.Version.App = tc.want
				blockStore.On("LoadBlockMeta", tc.height).Return(meta)
			}

			proxyApp := clientmocks.NewClient(t)
			proxyApp.On("Info", mock.Anything, mock.Anything).Return(&abci.ResponseInfo{AppVersion: 9}, nil)

			env := &Environment{BlockStore: blockStore, ProxyApp: proxyApp}

			status, err := env.Status(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, status.SyncInfo.LatestAppVersion)
			encoded, err := json.Marshal(status.SyncInfo)
			require.NoError(t, err)
			require.Contains(t, string(encoded), fmt.Sprintf(`"latest_app_version":"%d"`, tc.want))
			require.Equal(t, "9", status.ApplicationInfo.Version)
		})
	}
}
