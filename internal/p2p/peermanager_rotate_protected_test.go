package p2p

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
)

// A peer rotated out while it had no reserved slot, and that gains one later
// (it joins the active validator quorum), is dialed and accepted at once:
// rotation never keeps a peer with a reserved slot out.
func TestPeerManagerRotatedPeerGainingReservedSlot(t *testing.T) {
	ctx := t.Context()
	a := rotationAddress("a")
	m, err := NewPeerManager(ctx, rotationAddress("f").NodeID, dbm.NewMemDB(), PeerManagerOptions{
		MinRetryTime: time.Second,
		MaxRetryTime: time.Hour,
	})
	require.NoError(t, err)
	_, err = m.Add(a)
	require.NoError(t, err)
	connect(ctx, t, m, a)
	require.True(t, m.RotatePeer(a.NodeID))
	evicted, err := m.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evicted)
	m.Disconnected(ctx, a.NodeID)

	require.NoError(t, m.SetProtectedPeers([]types.NodeID{a.NodeID}))
	assert.NoError(t, m.Accepted(a.NodeID), "a quorum member is accepted")
}
