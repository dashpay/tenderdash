package p2p

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/types"
)

func rotationAddress(c string) NodeAddress {
	return NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat(c, 40))}
}

func connect(ctx context.Context, t *testing.T, m *PeerManager, address NodeAddress) {
	t.Helper()
	require.NoError(t, m.Accepted(address.NodeID))
	m.Ready(ctx, address.NodeID, nil)
}

// A rotated peer is disconnected without a score penalty, and is neither dialed
// nor accepted while its delay runs, so that untried peers take its slot. Peers
// with a reserved slot are never rotated.
func TestPeerManagerRotatePeer(t *testing.T) {
	ctx := t.Context()
	a, b, persistent, protected := rotationAddress("a"), rotationAddress("b"), rotationAddress("c"),
		rotationAddress("d")
	m, err := NewPeerManager(ctx, rotationAddress("f").NodeID, dbm.NewMemDB(), PeerManagerOptions{
		PersistentPeers: []types.NodeID{persistent.NodeID},
		MinRetryTime:    time.Second,
		MaxRetryTime:    time.Hour,
	})
	require.NoError(t, err)
	for _, address := range []NodeAddress{a, b, persistent, protected} {
		_, err := m.Add(address)
		require.NoError(t, err)
	}
	require.NoError(t, m.SetProtectedPeers([]types.NodeID{protected.NodeID}))
	for _, address := range []NodeAddress{a, persistent, protected} {
		connect(ctx, t, m, address)
	}

	require.False(t, m.RotatePeer(b.NodeID), "not connected")
	require.False(t, m.RotatePeer(persistent.NodeID), "persistent")
	require.False(t, m.RotatePeer(protected.NodeID), "protected")
	score := m.Scores()[a.NodeID]

	require.True(t, m.RotatePeer(a.NodeID))
	require.False(t, m.RotatePeer(a.NodeID), "already rotated out")
	evicted, err := m.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evicted)
	m.Disconnected(ctx, a.NodeID)

	require.Equal(t, score, m.Scores()[a.NodeID], "rotation does not lower the score")
	require.Equal(t, b, m.TryDialNext(), "an untried peer is dialed first")
	require.Equal(t, NodeAddress{}, m.TryDialNext(), "the rotated peer waits for its delay")
	require.Error(t, m.Accepted(a.NodeID), "the rotated peer is not accepted while its delay runs")
}

// Each rotation of the same peer doubles its delay, up to MaxRetryTime.
func TestPeerManagerRotationDelayDoubles(t *testing.T) {
	ctx := t.Context()
	a := rotationAddress("a")
	m, err := NewPeerManager(ctx, rotationAddress("f").NodeID, dbm.NewMemDB(), PeerManagerOptions{
		MinRetryTime: time.Second,
		MaxRetryTime: 3 * time.Minute,
	})
	require.NoError(t, err)
	_, err = m.Add(a)
	require.NoError(t, err)

	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 3 * time.Minute, 3 * time.Minute} {
		connect(ctx, t, m, a)
		start := time.Now()
		require.True(t, m.RotatePeer(a.NodeID))
		m.mtx.Lock()
		delay := m.rotated[a.NodeID].until.Sub(start)
		rotation := m.rotated[a.NodeID]
		rotation.until = time.Now()
		m.rotated[a.NodeID] = rotation
		m.mtx.Unlock()
		require.InDelta(t, want.Seconds(), delay.Seconds(), 1, "delay")

		_, err := m.TryEvictNext()
		require.NoError(t, err)
		m.Disconnected(ctx, a.NodeID)
	}
}

func TestPeerManagerArchiveRotationDelayDoubles(t *testing.T) {
	ctx := t.Context()
	archive := rotationAddress("a")
	m, err := NewPeerManager(ctx, rotationAddress("f").NodeID, dbm.NewMemDB(), PeerManagerOptions{
		OnDemandPeers: []NodeAddress{archive},
	})
	require.NoError(t, err)
	m.RequestOnDemandPeer()
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute} {
		require.Equal(t, archive, m.TryDialNext())
		require.NoError(t, m.Dialed(archive))
		m.Ready(ctx, archive.NodeID, nil)
		m.RequestOnDemandPeer()
		start := time.Now()
		m.RequestOnDemandPeer()
		id, err := m.TryEvictNext()
		require.NoError(t, err)
		require.Equal(t, archive.NodeID, id)
		m.Disconnected(ctx, id)
		rotation := m.rotated[id]
		require.InDelta(t, want.Seconds(), rotation.until.Sub(start).Seconds(), 1)
		rotation.until = time.Now()
		m.rotated[id] = rotation
		if want == time.Minute {
			// Another rotation prunes history while the archive has no store entry.
			other := rotationAddress("b")
			connect(ctx, t, m, other)
			require.True(t, m.RotatePeer(other.NodeID))
			m.Disconnected(ctx, other.NodeID)
		}
	}
}

func TestPeerManagerRotationForgetsOnlyExpiredPrunedPeers(t *testing.T) {
	ctx := t.Context()
	m, err := NewPeerManager(ctx, rotationAddress("f").NodeID, dbm.NewMemDB(), PeerManagerOptions{})
	require.NoError(t, err)
	known, next := rotationAddress("a"), rotationAddress("b")
	expired, waiting := rotationAddress("c").NodeID, rotationAddress("d").NodeID
	_, err = m.Add(known)
	require.NoError(t, err)
	connect(ctx, t, m, next)

	m.mtx.Lock()
	past := peerRotation{count: 1, until: time.Now().Add(-time.Minute)}
	m.rotated[known.NodeID] = past
	m.rotated[expired] = past
	m.rotated[waiting] = peerRotation{count: 1, until: time.Now().Add(time.Minute)}
	m.mtx.Unlock()

	require.True(t, m.RotatePeer(next.NodeID))
	require.Error(t, m.Accepted(waiting), "pruning a peer must not shorten its delay")
	m.mtx.Lock()
	defer m.mtx.Unlock()
	require.Equal(t, past, m.rotated[known.NodeID], "keep the history for the next doubling")
	require.NotContains(t, m.rotated, expired)
}
