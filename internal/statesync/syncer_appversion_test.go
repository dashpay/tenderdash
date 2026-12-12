package statesync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "github.com/dashpay/tenderdash/abci/client/mocks"
	abci "github.com/dashpay/tenderdash/abci/types"
	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/internal/statesync/mocks"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/light"
	"github.com/dashpay/tenderdash/types"
)

// A failure to fetch the light-block application version is handled like a State
// or Commit failure, before any chunk is applied: the snapshot is rejected, sync
// aborts when no witnesses remain, and a canceled context wins.
func TestSyncAppVersionErrors(t *testing.T) {
	const height = 3

	testCases := map[string]struct {
		err          error
		cancelCtx    bool
		expectReject bool
		expectErr    string
		expectIs     error
	}{
		"verification error rejects the snapshot": {
			err:          errors.New("boom"),
			expectReject: true,
		},
		"no witnesses aborts the sync": {
			err:       light.ErrNoWitnesses,
			expectErr: "failed to get app version at height 4. No witnesses remaining",
		},
		"canceled context is returned": {
			err:       errors.New("boom"),
			cancelCtx: true,
			expectIs:  context.Canceled,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			provider := mocks.NewStateProvider(t)
			// No ApplySnapshotChunk or Info expectation: the strict mock fails the
			// test if restoration starts after the AppVersion failure.
			conn := clientmocks.NewClient(t)
			snapshotCh, _, _, _ := makeChannel(SnapshotChannel, "snapshot")
			chunkCh, _, _, _ := makeChannel(ChunkChannel, "chunk")
			s := &syncer{
				logger:                log.NewNopLogger(),
				stateProvider:         provider,
				conn:                  conn,
				snapshots:             newSnapshotPool(),
				tempDir:               t.TempDir(),
				fetchers:              1,
				snapshotCh:            snapshotCh,
				chunkCh:               chunkCh,
				retryTimeout:          100 * time.Millisecond,
				dequeueChunkIDTimeout: 50 * time.Millisecond,
				metrics:               NopMetrics(),
			}

			snap := &snapshot{Height: height, Version: 1, Hash: []byte{1}}
			queue, err := newChunkQueue(snap, t.TempDir(), 1)
			require.NoError(t, err)
			t.Cleanup(func() { _ = queue.Close() })

			provider.On("AppHash", mock.Anything, uint64(height)).Return(tmbytes.HexBytes("app_hash"), nil)
			conn.On("OfferSnapshot", mock.Anything, mock.Anything).
				Return(&abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_ACCEPT}, nil)
			provider.On("State", mock.Anything, uint64(height)).Return(sm.State{}, nil)
			provider.On("Commit", mock.Anything, uint64(height)).Return(&types.Commit{}, nil)
			call := provider.On("AppVersion", mock.Anything, uint64(height)).Return(uint64(0), tc.err)
			if tc.cancelCtx {
				call.Run(func(mock.Arguments) { cancel() })
			}

			_, _, err = s.Sync(ctx, snap, queue)
			require.Error(t, err)
			switch {
			case tc.expectReject:
				require.ErrorIs(t, err, errRejectSnapshot)
			case tc.expectIs != nil:
				require.ErrorIs(t, err, tc.expectIs)
			default:
				require.NotErrorIs(t, err, errRejectSnapshot)
				require.EqualError(t, err, tc.expectErr)
			}
		})
	}
}
